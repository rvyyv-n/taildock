package forward

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

// TCPOptions configures a raw TCP port forwarder.
type TCPOptions struct {
	ListenAddr       string
	TargetAddr       string
	Dialer           node.Dialer
	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	BackoffInitial   time.Duration
	BackoffMax       time.Duration
	Logf             func(format string, args ...any)
	Metrics          *Metrics
	OnEvent          EventHook
	EventLabel       string
}

// ServeTCP serves a raw TCP forwarder on an already-bound listener, tracking all
// active connections in wg and closing them cleanly when ctx is canceled.
func ServeTCP(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts TCPOptions) {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	handshakeTimeout := opts.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = DefaultDialTimeout
	}
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = ln.Addr().String()
	}
	eventLabel := opts.EventLabel
	if eventLabel == "" {
		eventLabel = "tcp"
	}

	tracker := NewConnTracker()
	backoff := AcceptBackoff{
		Initial: opts.BackoffInitial,
		Max:     opts.BackoffMax,
	}

	acceptDone := make(chan struct{})
	wg.Add(2)

	// Shutdown watcher closes the listener and any active connections when ctx cancels,
	// then waits for all connection handlers to exit.
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = ln.Close()
			tracker.CloseAndWait()
			<-acceptDone
		case <-acceptDone:
			tracker.CloseAndWait()
		}
	}()

	// Accept loop with capped exponential backoff on transient Accept errors.
	go func() {
		defer wg.Done()
		defer close(acceptDone)
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				logf("tcp accept error (%s): %v", listenAddr, err)
				if opts.OnEvent != nil {
					opts.OnEvent("error", "error", fmt.Sprintf("%s accept error (%s): %v", eventLabel, listenAddr, err))
				}
				if !backoff.Sleep(ctx) {
					return
				}
				continue
			}
			backoff.Reset()

			if opts.Metrics != nil {
				clientConn = WrapCountingConn(clientConn, opts.Metrics)
			}

			if !tracker.BeginHandler() {
				_ = clientConn.Close()
				continue
			}
			if !tracker.Add(clientConn) {
				tracker.EndHandler()
				continue
			}

			go func(c net.Conn) {
				defer tracker.EndHandler()
				defer func() {
					tracker.Remove(c)
					_ = c.Close()
				}()
				if opts.Metrics != nil {
					opts.Metrics.ActiveConns.Add(1)
					opts.Metrics.TotalConns.Add(1)
					defer opts.Metrics.ActiveConns.Add(-1)
				}

				// Finish the TLS handshake before connecting to the local service.
				if hc, ok := c.(interface{ HandshakeContext(context.Context) error }); ok {
					hsCtx, hsCancel := context.WithTimeout(ctx, handshakeTimeout)
					err := hc.HandshakeContext(hsCtx)
					hsCancel()
					if err != nil {
						if ctx.Err() == nil {
							if opts.Metrics != nil {
								opts.Metrics.ErrorCount.Add(1)
							}
							logf("expose TLS handshake (%s -> %s) failed: %v", listenAddr, opts.TargetAddr, err)
							if opts.OnEvent != nil {
								opts.OnEvent("error", "error", fmt.Sprintf("%s TLS handshake (%s -> %s) failed: %v", eventLabel, listenAddr, opts.TargetAddr, err))
							}
						}
						return
					}
				}

				dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
				defer cancel()
				remoteConn, err := opts.Dialer.Dial(dialCtx, "tcp", opts.TargetAddr)
				if err != nil {
					if ctx.Err() == nil {
						if opts.Metrics != nil {
							opts.Metrics.ErrorCount.Add(1)
						}
						logf("tcp dial %s failed: %v", opts.TargetAddr, err)
						if opts.OnEvent != nil {
							opts.OnEvent("error", "error", fmt.Sprintf("%s dial %s failed: %v", eventLabel, opts.TargetAddr, err))
						}
					}
					return
				}
				if !tracker.Add(remoteConn) {
					return
				}
				defer func() {
					tracker.Remove(remoteConn)
					_ = remoteConn.Close()
				}()
				if opts.OnEvent != nil {
					opts.OnEvent("info", "traffic", fmt.Sprintf("%s connect -> %s", eventLabel, opts.TargetAddr))
				}

				PipeConns(c, remoteConn)
			}(clientConn)
		}
	}()
}
