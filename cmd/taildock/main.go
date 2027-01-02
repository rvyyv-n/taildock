package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/forward"
	"github.com/rvyyv-n/taildock/internal/lock"
	"github.com/rvyyv-n/taildock/internal/node"
	"github.com/rvyyv-n/taildock/internal/proxy"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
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

func run(args []string) error {
	cfg, err := config.ParseFlags(args, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &flagError{err: err}
	}

	for _, w := range cfg.Warnings {
		fmt.Fprintln(os.Stderr, w)
	}

	restoreLogFilter := node.InstallStdLogFilter(cfg.Verbose)
	defer restoreLogFilter()

	stateLock, err := lock.Acquire(cfg.StateDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := stateLock.Release(); err != nil {
			log.Printf("release state lock: %v", err)
		}
	}()

	// Pre-bind all local listeners before starting tsnet so port conflicts or
	// invalid bind addresses fail fast without waiting for Tailscale startup.
	bound, err := config.PreBind(cfg, nil)
	if err != nil {
		return err
	}
	defer bound.CloseAll()

	// Suppress background logtail uploads in non-slim dev builds by default and
	// configure optional privacy / relay-only mode before tsnet initializes.
	node.ApplyTelemetryDefaults()
	node.ApplyPrivacyMode(cfg.Private, cfg.Hostname)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var onAuthURL func(string)
	if cfg.OpenBrowser {
		onAuthURL = func(authURL string) {
			if err := node.OpenBrowser(authURL); err != nil {
				fmt.Fprintf(os.Stderr, "Could not open browser automatically: %v\n", err)
			}
		}
	}
	userLogf := node.NewUserLogf(node.UserLogOptions{
		Verbose:   cfg.Verbose,
		Output:    func(line string) { fmt.Println(line) },
		OnAuthURL: onAuthURL,
	})

	srv := node.NewServer(node.Options{
		Hostname: cfg.Hostname,
		StateDir: cfg.StateDir,
		Private:  cfg.Private,
		Verbose:  cfg.Verbose,
		UserLogf: userLogf,
	})
	defer func() {
		if err := srv.Close(); err != nil && ctx.Err() == nil {
			log.Printf("close tsnet server: %v", err)
		}
	}()

	var notes []string
	if cfg.ProfileName != "" {
		notes = append(notes, "profile: "+cfg.ProfileName)
	}
	if cfg.Private {
		notes = append(notes, "private relay-only mode")
	}
	modeNote := ""
	if len(notes) > 0 {
		modeNote = " [" + strings.Join(notes, ", ") + "]"
	}
	fmt.Printf("Starting userspace Tailscale node %q%s (state: %s)...\n", cfg.Hostname, modeNote, cfg.StateDir)

	status, err := srv.Up(ctx)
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
		if _, err := node.PingPeer(ctx, client, status, cfg.PingTarget, pingOpts); err != nil {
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
