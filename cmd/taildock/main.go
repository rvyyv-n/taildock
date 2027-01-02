package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"

	"github.com/rvyyv-n/taildock/internal/api"
	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/forward"
	"github.com/rvyyv-n/taildock/internal/lifecycle"
	"github.com/rvyyv-n/taildock/internal/lock"
	"github.com/rvyyv-n/taildock/internal/manager"
	"github.com/rvyyv-n/taildock/internal/node"
	"github.com/rvyyv-n/taildock/internal/pac"
	"github.com/rvyyv-n/taildock/internal/proxy"
	"github.com/rvyyv-n/taildock/internal/tray"
	"github.com/rvyyv-n/taildock/internal/ui"
)

var (
	version  = "dev"
	revision = "unknown"
)

func main() {
	args := os.Args[1:]
	// Inspecting a binary must not run PAC recovery or open a profile.
	if len(args) == 1 && (args[0] == "-version" || args[0] == "--version") {
		fmt.Printf("taildock %s (%s, %s/%s, %s)\n", version, revision, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	}
	explorer := len(args) == 0 && explorerLaunch()
	if explorer {
		args = []string{"-desktop"}
	}
	// Generated launchers always put these switches before config or profile values.
	silent := explorer || (len(args) >= 2 && args[0] == "-desktop" && args[1] == "-at-sign-in")
	if silent {
		hideOwnConsole()
	}
	var routing manager.PACRegistration
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		controller := pac.New()
		if err := controller.Recover(); err != nil {
			log.Printf("Could not restore previous proxy settings: %v", err)
			if silent {
				desktopError("Could not restore proxy settings. Restart taildock to retry.", err)
			}
		} else {
			routing = controller
		}
	}
	if err := run(args, routing); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		if silent {
			desktopError("The desktop session encountered an error.", err)
		}
		var usageErr *flagError
		if errors.As(err, &usageErr) {
			fmt.Fprintf(os.Stderr, "error: %v\n", usageErr.err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

type flagError struct {
	err error
}

func (e *flagError) Error() string { return e.err.Error() }
func (e *flagError) Unwrap() error { return e.err }

type tsnetBackend struct {
	*tsnet.Server
	*local.Client
}

func (b *tsnetBackend) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return b.Server.Dial(ctx, network, address)
}

func run(args []string, routing manager.PACRegistration) (result error) {
	cfg, err := config.ParseFlags(args, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &flagError{err: err}
	}

	if cfg.ProxyEnv {
		return printProxyEnv(os.Stdout, cfg)
	}
	if (cfg.AtSignIn || cfg.Autostart == "enable" || cfg.Autostart == "systemd") && !filepath.IsAbs(cfg.StateDir) {
		return &flagError{err: errors.New("sign-in requires an absolute state directory because the working directory may change")}
	}
	if cfg.Autostart != "" {
		if err := lifecycle.ConfigureAutostart(cfg); err != nil {
			return err
		}
		fmt.Println("Updated sign-in settings.")
		return nil
	}
	for _, w := range cfg.Warnings {
		fmt.Fprintln(os.Stderr, w)
	}

	if cfg.AtSignIn {
		// The service journal must not capture login links or debug traffic.
		cfg.Verbose = false
	}
	restoreLogFilter := node.InstallStdLogFilter(cfg.Verbose)
	defer restoreLogFilter()

	stateLock, err := lock.Acquire(cfg.StateDir)
	if errors.Is(err, lock.ErrAlreadyLocked) && cfg.UI && !cfg.AtSignIn && !cfg.ListPeers && cfg.PingTarget == "" {
		handoffCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if e := lifecycle.RequestHandoff(handoffCtx, cfg.StateDir); e != nil {
			return fmt.Errorf("%w (could not open dashboard: %v)", err, e)
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if err := stateLock.Release(); err != nil {
			log.Printf("release state lock: %v", err)
		}
	}()

	// Pre-bind all local listeners (including -ui on 127.0.0.1) before starting
	// tsnet so port conflicts or invalid bind addresses fail fast.
	bound, err := config.PreBind(cfg, nil)
	if err != nil {
		return err
	}
	defer bound.CloseAll()

	// Suppress background logtail uploads in non-slim dev builds by default and
	// configure optional privacy / relay-only mode before tsnet initializes.
	node.ApplyTelemetryDefaults()
	node.ApplyPrivacyMode(cfg.Private, cfg.Hostname)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	var (
		mgr       *manager.Manager
		apiSrv    *api.Server
		transport *http.Transport
	)

	var onAuthURL func(string)
	if cfg.UI || cfg.OpenBrowser {
		onAuthURL = func(authURL string) {
			if cfg.AtSignIn {
				log.Print("Sign in required. Open the dashboard from the tray or launch the desktop profile again.")
			}
			if mgr != nil {
				mgr.SetAuthURL(authURL)
			}
			if cfg.OpenBrowser && !cfg.AtSignIn {
				if err := node.OpenBrowser(authURL); err != nil {
					fmt.Fprintf(os.Stderr, "Could not open browser automatically: %v\n", err)
				}
			}
		}
	}
	userLogf := node.NewUserLogf(node.UserLogOptions{
		Verbose: cfg.Verbose,
		Output: func(line string) {
			if !cfg.AtSignIn {
				fmt.Println(line)
			}
		},
		OnAuthURL: onAuthURL,
	})

	srv := node.NewServer(node.Options{
		Hostname: cfg.Hostname,
		StateDir: cfg.StateDir,
		Private:  cfg.Private,
		Verbose:  cfg.Verbose,
		UserLogf: userLogf,
	})
	// Reverse ownership teardown order (LIFO defers):
	// API server -> manager/rules -> shared HTTP transport -> tsnet server -> bound listeners -> state lock.
	defer func() {
		if err := srv.Close(); err != nil && ctx.Err() == nil {
			log.Printf("close tsnet server: %v", err)
		}
	}()
	defer func() {
		if transport != nil {
			transport.CloseIdleConnections()
		}
	}()

	if cfg.UI {
		uiLn := bound.UI
		bound.UI = nil
		uiAddr := uiLn.Addr().String()

		var mgrLogf func(string, ...any)
		if cfg.Verbose {
			mgrLogf = log.Printf
		}
		mgr = manager.New(manager.Options{
			PAC:                  routing,
			Hostname:             cfg.Hostname,
			Private:              cfg.Private,
			DefaultRewriteOrigin: cfg.RewriteOrigin,
			DefaultPreserveHost:  cfg.PreserveHost,
			ActiveProfile:        cfg.ProfileName,
			SaveConfigPath:       cfg.SaveConfigPath,
			UIListenAddr:         uiAddr,
			Logf:                 mgrLogf,
		})
		defer mgr.Shutdown()
		if routing != nil {
			// Install shutdown handling before any API client can register a PAC.
			closeWatch, watchErr := tray.WatchSession(func() {
				if err := mgr.EndPAC(); err != nil {
					log.Printf("restore proxy at logoff: %v", err)
				}
				stop()
			})
			if watchErr != nil {
				log.Printf("Automatic routing unavailable: %v", watchErr)
				_ = mgr.EndPAC()
			} else {
				defer closeWatch()
			}
		}

		apiSrv, err = api.NewServer(api.Options{
			Manager:    mgr,
			ListenAddr: uiAddr,
			StaticFS:   ui.Assets,
		})
		if err != nil {
			_ = uiLn.Close()
			return fmt.Errorf("init control API: %w", err)
		}

		var apiErr error
		apiDone := make(chan struct{})
		go func() {
			defer close(apiDone)
			if serveErr := apiSrv.Serve(uiLn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				apiErr = fmt.Errorf("control API server error: %w", serveErr)
				stop()
			}
		}()
		defer func() {
			_ = apiSrv.Shutdown(nil)
			<-apiDone
			result = errors.Join(result, apiErr)
		}()

		defer func() {
			if err := mgr.EndPAC(); err != nil {
				result = errors.Join(result, fmt.Errorf("restore proxy settings: %w", err))
			}
		}()
		open := func() error { return node.OpenBrowser(apiSrv.DashboardURL()) }
		handoff, err := lifecycle.ServeHandoff(cfg.StateDir, open)
		if err != nil {
			return fmt.Errorf("listen for dashboard requests: %w", err)
		}
		defer handoff.Close()
		if !cfg.AtSignIn {
			fmt.Printf("Local dashboard:        %s\n", apiSrv.DashboardURL())
		}
		if cfg.Desktop && !cfg.NoTray {
			closeTray, trayErr := tray.Start(ctx, tray.Options{Manager: mgr, Open: open, Quit: stop})
			if trayErr == nil {
				defer closeTray()
			} else {
				log.Printf("Tray unavailable: %v", trayErr)
				if !cfg.AtSignIn {
					if err := open(); err != nil {
						if explorerLaunch() {
							return fmt.Errorf("tray and browser unavailable: %w", err)
						}
						log.Printf("Open the printed dashboard link manually: %v", err)
					}
				}
			}
		}
	}

	var notes []string
	if cfg.ProfileName != "" {
		notes = append(notes, "profile: "+cfg.ProfileName)
	}
	if cfg.Private {
		notes = append(notes, "private relay-only mode")
	}
	if cfg.UI {
		notes = append(notes, "dashboard")
	}
	modeNote := ""
	if len(notes) > 0 {
		modeNote = " [" + strings.Join(notes, ", ") + "]"
	}
	fmt.Printf("Starting userspace Tailscale node %q%s (state: %s)...\n", cfg.Hostname, modeNote, cfg.StateDir)

	var status *ipnstate.Status
	if cfg.Desktop {
		status, err = lifecycle.Up(ctx, srv)
	} else {
		status, err = srv.Up(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			fmt.Println("\nStartup canceled.")
			return nil
		}
		return fmt.Errorf("tailscale startup failed: %w", err)
	}

	if warn := node.DataPlaneLogWarning(status); warn != "" {
		fmt.Fprintln(os.Stderr, warn)
	}

	var selfIPs []string
	for _, ip := range status.TailscaleIPs {
		selfIPs = append(selfIPs, ip.String())
	}
	selfDNS := ""
	if status.Self != nil {
		selfDNS = strings.TrimSuffix(status.Self.DNSName, ".")
	}
	fmt.Printf("Connected to tailnet! Node: %s (%s)\n", selfDNS, strings.Join(selfIPs, ", "))

	client, err := srv.LocalClient()
	if err != nil {
		return fmt.Errorf("tailscale local client: %w", err)
	}

	if !cfg.UI {
		return runHeadless(ctx, stop, cfg, srv, client, status, bound, selfDNS, selfIPs)
	}

	if cfg.ListPeers {
		fmt.Println("\nTailnet peers:")
		fmt.Print(node.FormatPeers(node.ExtractPeers(status)))
	}

	if cfg.PingTarget != "" {
		if err := runPing(ctx, client, status, cfg); err != nil {
			if ctx.Err() != nil {
				fmt.Println("\nPing canceled.")
				return nil
			}
			return err
		}
	}

	transport = node.NewHTTPTransport(srv)
	backend := &tsnetBackend{Server: srv, Client: client}
	if err := mgr.AttachNodeAndStartInitial(ctx, backend, transport, status, cfg, bound); err != nil {
		if ctx.Err() != nil {
			fmt.Println("\nStartup canceled.")
			return nil
		}
		return err
	}

	if !cfg.AtSignIn {
		printInitialManagedSummary(mgr, selfDNS, selfIPs)
		fmt.Println("Press Ctrl+C to stop.")
	}

	<-ctx.Done()
	stop()
	fmt.Println("\nShutting down...")
	return nil
}

func runHeadless(
	ctx context.Context,
	stop context.CancelFunc,
	cfg *config.Config,
	srv *tsnet.Server,
	client *local.Client,
	status *ipnstate.Status,
	bound *config.BoundListeners,
	selfDNS string,
	selfIPs []string,
) error {
	if cfg.ExitNodeExplicit || cfg.HasListeners() {
		exitRes, err := node.ConfigureExitNode(ctx, client, status, node.ExitNodeConfig{
			Target:   cfg.ExitNode,
			Explicit: cfg.ExitNodeExplicit,
		})
		if err != nil {
			if ctx.Err() != nil {
				fmt.Println("\nStartup canceled.")
				return nil
			}
			return fmt.Errorf("configure exit node: %w", err)
		}
		if exitRes.Warning != "" {
			fmt.Fprintln(os.Stderr, exitRes.Warning)
		}
		switch {
		case exitRes.Auto != "":
			fmt.Printf("Exit node selected:       %s\n", exitRes.Auto)
		case exitRes.PeerIP != "" || exitRes.PeerDNS != "" || exitRes.PeerName != "":
			label := exitRes.PeerDNS
			if label == "" {
				label = exitRes.PeerName
			}
			fmt.Printf("Exit node selected:       %s (%s)\n", label, exitRes.PeerIP)
		case exitRes.Cleared:
			if cfg.ExitNodeExplicit {
				fmt.Println("Exit node cleared.")
			} else {
				fmt.Println("Cleared previously persisted exit node.")
			}
		}
	}

	if cfg.ListPeers {
		fmt.Println("\nTailnet peers:")
		fmt.Print(node.FormatPeers(node.ExtractPeers(status)))
	}

	if cfg.PingTarget != "" {
		if err := runPing(ctx, client, status, cfg); err != nil {
			if ctx.Err() != nil {
				fmt.Println("\nPing canceled.")
				return nil
			}
			return err
		}
	}

	if !cfg.HasListeners() {
		return nil
	}
	if cfg.ListPeers || cfg.PingTarget != "" {
		fmt.Println()
	}

	// Open all tailnet-only -expose / -expose-tls listeners before launching
	// any server goroutines so partial startup failures clean up cleanly.
	var exposeListeners []net.Listener
	if len(cfg.ExposeForwards) > 0 {
		specs := make([]node.ExposeListenSpec, len(cfg.ExposeForwards))
		for i, exp := range cfg.ExposeForwards {
			specs[i] = node.ExposeListenSpec{
				ListenAddr: exp.ListenAddr,
				TLS:        exp.TLS,
			}
		}
		var err error
		exposeListeners, err = node.BindExposeListeners(specs, srv)
		if err != nil {
			return err
		}
	}

	transport := node.NewHTTPTransport(srv)
	var wg sync.WaitGroup

	for i, fwd := range cfg.HTTPForwards {
		ln := bound.HTTP[i]
		bound.HTTP[i] = nil
		forward.ServeHTTP(ctx, &wg, ln, forward.HTTPOptions{
			ListenAddr:    fwd.ListenAddr,
			TargetURL:     fwd.TargetURL,
			Transport:     transport,
			RewriteOrigin: cfg.RewriteOrigin,
			PreserveHost:  cfg.PreserveHost,
			NonLoopback:   fwd.NonLoopback,
		})
		note := ""
		if cfg.PreserveHost {
			note = " [preserve-host]"
		}
		fmt.Printf("HTTP/WS forward active: http://%s -> %s%s\n", fwd.ListenAddr, fwd.RawTarget, note)
	}

	for i, fwd := range cfg.TCPForwards {
		ln := bound.TCP[i]
		bound.TCP[i] = nil
		forward.ServeTCP(ctx, &wg, ln, forward.TCPOptions{
			ListenAddr: fwd.ListenAddr,
			TargetAddr: fwd.TargetAddr,
			Dialer:     srv,
		})
		fmt.Printf("TCP forward active:     %s -> %s\n", fwd.ListenAddr, fwd.TargetAddr)
	}

	selfHost := selfDNS
	if selfHost == "" && len(selfIPs) > 0 {
		selfHost = selfIPs[0]
	}
	for i, exp := range cfg.ExposeForwards {
		ln := exposeListeners[i]
		forward.ServeExpose(ctx, &wg, ln, forward.ExposeOptions{
			ListenAddr: exp.ListenAddr,
			TargetAddr: exp.TargetAddr,
			TLS:        exp.TLS,
		})
		if exp.TLS {
			endpoint := exp.ListenAddr
			if selfHost != "" {
				if exp.RemotePort == "443" {
					endpoint = "https://" + selfHost
				} else {
					endpoint = "https://" + net.JoinHostPort(selfHost, exp.RemotePort)
				}
			}
			fmt.Printf("Tailnet TLS expose:     %s -> %s\n", endpoint, exp.TargetAddr)
		} else {
			endpoint := exp.ListenAddr
			if selfHost != "" {
				endpoint = net.JoinHostPort(selfHost, exp.RemotePort)
			}
			fmt.Printf("Tailnet expose active:  %s -> %s\n", endpoint, exp.TargetAddr)
		}
	}

	if cfg.ProxyAddr != "" {
		ln := bound.Proxy
		bound.Proxy = nil
		proxy.Serve(ctx, &wg, ln, proxy.Options{
			ListenAddr: cfg.ProxyAddr,
			Dialer:     srv,
			Transport:  transport,
			Username:   cfg.ProxyUser,
			Password:   cfg.ProxyPass,
		})
		authNote := ""
		if cfg.ProxyUser != "" || cfg.ProxyPass != "" {
			authNote = ", auth enabled"
		}
		fmt.Printf("SOCKS5+HTTP proxy:      http://%s (also socks5h://%s%s)\n", cfg.ProxyAddr, cfg.ProxyAddr, authNote)
	}

	fmt.Println("Press Ctrl+C to stop.")
	<-ctx.Done()
	// Restore default signal behavior immediately so a second Ctrl+C can force
	// exit if graceful drain or tsnet teardown stalls.
	stop()
	fmt.Println("\nShutting down...")
	wg.Wait()
	transport.CloseIdleConnections()
	return nil
}

func runPing(ctx context.Context, client *local.Client, status *ipnstate.Status, cfg *config.Config) error {
	pingOpts := node.PingOptions{
		Count:       node.DefaultPingCount,
		UntilDirect: true,
		OnStart: func(label string, ip netip.Addr) {
			if label != "" && label != ip.String() {
				fmt.Printf("\nPinging %s (%s)...\n", label, ip)
			} else {
				fmt.Printf("\nPinging %s...\n", ip)
			}
		},
		OnResult: func(reply node.PingReply) {
			fmt.Printf("  %s\n", node.FormatPingReply(reply))
		},
	}
	if cfg.Private {
		pingOpts.Count = 1
		pingOpts.UntilDirect = false
	}
	_, err := node.PingPeer(ctx, client, status, cfg.PingTarget, pingOpts)
	return err
}

func printInitialManagedSummary(mgr *manager.Manager, selfDNS string, selfIPs []string) {
	selfHost := selfDNS
	if selfHost == "" && len(selfIPs) > 0 {
		selfHost = selfIPs[0]
	}
	for _, r := range mgr.ListRules() {
		if r.State != manager.StateRunning {
			continue
		}
		switch r.Type {
		case manager.RuleHTTP:
			note := ""
			if r.PreserveHost {
				note = " [preserve-host]"
			}
			fmt.Printf("HTTP/WS forward active: http://%s -> %s%s\n", r.BoundAddr, r.Target, note)
		case manager.RuleTCP:
			fmt.Printf("TCP forward active:     %s -> %s\n", r.BoundAddr, r.Target)
		case manager.RuleExpose:
			if r.TLS {
				endpoint := r.ListenAddr
				if selfHost != "" {
					if r.RemotePort == "443" {
						endpoint = "https://" + selfHost
					} else {
						endpoint = "https://" + net.JoinHostPort(selfHost, r.RemotePort)
					}
				}
				fmt.Printf("Tailnet TLS expose:     %s -> %s\n", endpoint, r.Target)
			} else {
				endpoint := r.ListenAddr
				if selfHost != "" {
					endpoint = net.JoinHostPort(selfHost, r.RemotePort)
				}
				fmt.Printf("Tailnet expose active:  %s -> %s\n", endpoint, r.Target)
			}
		case manager.RuleProxy:
			authNote := ""
			if r.ProxyAuthEnabled {
				authNote = ", auth enabled"
			}
			fmt.Printf("SOCKS5+HTTP proxy:      http://%s (also socks5h://%s%s)\n", r.BoundAddr, r.BoundAddr, authNote)
		}
	}
}
