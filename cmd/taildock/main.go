package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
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

	srv := node.NewServer(node.Options{
		Hostname: cfg.Hostname,
		StateDir: cfg.StateDir,
		Private:  cfg.Private,
		Verbose:  cfg.Verbose,
		UserLogf: func(format string, args ...any) {
			fmt.Printf(format+"\n", args...)
		},
	})
	defer func() {
		if err := srv.Close(); err != nil && ctx.Err() == nil {
			log.Printf("close tsnet server: %v", err)
		}
	}()

	modeNote := ""
	if cfg.Private {
		modeNote = " [private relay-only mode]"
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

	if cfg.ListPeers {
		fmt.Println("\nReachable peers:")
		for _, r := range node.ExtractPeers(status) {
			state := "offline"
			if r.Online {
				state = "online "
			}
			fmt.Printf("  [%s] %-16s  %s (%s)\n", state, r.IP, r.DNS, r.Name)
		}
		if !cfg.HasListeners() {
			return nil
		}
		fmt.Println()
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
			NonLoopback:   fwd.NonLoopback,
		})
		fmt.Printf("HTTP/WS forward active: http://%s -> %s\n", fwd.ListenAddr, fwd.RawTarget)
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

	if cfg.ProxyAddr != "" {
		ln := bound.Proxy
		bound.Proxy = nil
		proxy.Serve(ctx, &wg, ln, proxy.Options{
			ListenAddr: cfg.ProxyAddr,
			Dialer:     srv,
			Transport:  transport,
		})
		fmt.Printf("HTTP/CONNECT proxy:     http://%s\n", cfg.ProxyAddr)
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
