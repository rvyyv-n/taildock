package forward

import (
	"context"
	"errors"
	"log"
	"net"
	"sync"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

// TCPOptions configures a raw TCP port forwarder.
type TCPOptions struct {
	ListenAddr     string
	TargetAddr     string
	Dialer         node.Dialer
	DialTimeout    time.Duration
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	Logf           func(format string, args ...any)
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
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = ln.Addr().String()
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
				logf("tcp accept error (%s): %v", listenAddr, err)
				if !backoff.Sleep(ctx) {
					return
				}
				continue
			}
			backoff.Reset()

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

				dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
				defer cancel()
				remoteConn, err := opts.Dialer.Dial(dialCtx, "tcp", opts.TargetAddr)
				if err != nil {
					if ctx.Err() == nil {
						logf("tcp dial %s failed: %v", opts.TargetAddr, err)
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

				PipeConns(c, remoteConn)
			}(clientConn)
		}
	}()
}
