package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/net/socks5"

	"github.com/rvyyv-n/taildock/internal/forward"
)

const (
	socks5VersionByte   byte = 5
	socks5NoAuthByte    byte = 0
	socks5PassAuthByte  byte = 2
	socks5AuthVersion   byte = 1
	socks5CmdUDPAssoc   byte = 3
	socks5CmdRejectByte byte = 0xff
)

// proxymux stops on any Accept error. Retry transient failures before
// they reach it, and track clients even while waiting for the first byte.
type muxAcceptListener struct {
	net.Listener
	ctx     context.Context
	backoff forward.AcceptBackoff
	logf    func(string, ...any)
	metrics *forward.Metrics
	onEvent forward.EventHook
}

func (l *muxAcceptListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err == nil {
			l.backoff.Reset()
			return c, nil
		}
		if l.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			return nil, err
		}
		if l.metrics != nil {
			l.metrics.ErrorCount.Add(1)
		}
		l.logf("proxy accept error (%s): %v", l.Addr(), err)
		if l.onEvent != nil {
			l.onEvent("error", "error", fmt.Sprintf("proxy accept error (%s): %v", l.Addr(), err))
		}
		if !l.backoff.Sleep(l.ctx) {
			return nil, net.ErrClosed
		}
	}
}

// socksTrackedListener wraps proxymux's SOCKS5 listener so every connection
// handled by socks5.Server.Serve is accounted for in tracker's handler WaitGroup
// and wrapped in tcpOnlySocksConn to prevent UDP ASSOCIATE from opening host UDP
// sockets.
type socksTrackedListener struct {
	net.Listener
	tracker  *forward.ConnTracker
	metrics  *forward.Metrics
	needAuth bool
}

func (l *socksTrackedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if !l.tracker.BeginHandler() {
		_ = c.Close()
		return nil, net.ErrClosed
	}
	if l.metrics != nil {
		l.metrics.ActiveConns.Add(1)
		l.metrics.TotalConns.Add(1)
	}
	return &tcpOnlySocksConn{
		Conn:     c,
		tracker:  l.tracker,
		metrics:  l.metrics,
		needAuth: l.needAuth,
	}, nil
}

type socksHandshakePhase uint8

const (
	socksPhaseGreeting socksHandshakePhase = iota
	socksPhaseAuth
	socksPhaseRequestHeader
)

// tcpOnlySocksConn wraps a SOCKS5 client connection so that:
//  1. UDP ASSOCIATE (CMD=3) is rewritten to an unsupported command byte before
//     tailscale.com/net/socks5 dispatches handleUDP, causing socks5.Conn to send
//     an RFC 1928 "command not supported" (0x07) reply without ever calling
//     net.ListenPacket("udp", ...) on the host.
//  2. Closing the connection (deferred by socks5.Server.Serve) calls EndHandler
//     once so shutdown waits for every SOCKS5 goroutine to exit.
type tcpOnlySocksConn struct {
	net.Conn
	tracker     *forward.ConnTracker
	metrics     *forward.Metrics
	needAuth    bool
	passthrough atomic.Bool
	phase       socksHandshakePhase
	reqHdrRead  int
	closeOnce   sync.Once
}

func (c *tcpOnlySocksConn) Read(p []byte) (int, error) {
	if c.passthrough.Load() {
		return c.Conn.Read(p)
	}
	n, err := c.Conn.Read(p)
	if c.phase == socksPhaseRequestHeader && n > 0 {
		for i := 0; i < n && c.reqHdrRead < 3; i++ {
			if c.reqHdrRead == 1 && p[i] == socks5CmdUDPAssoc {
				p[i] = socks5CmdRejectByte
			}
			c.reqHdrRead++
		}
		if c.reqHdrRead >= 3 {
			c.passthrough.Store(true)
		}
	}
	return n, err
}

func (c *tcpOnlySocksConn) Write(p []byte) (int, error) {
	if !c.passthrough.Load() {
		switch c.phase {
		case socksPhaseGreeting:
			if len(p) >= 2 && p[0] == socks5VersionByte {
				if !c.needAuth && p[1] == socks5NoAuthByte {
					c.phase = socksPhaseRequestHeader
				} else if c.needAuth && p[1] == socks5PassAuthByte {
					c.phase = socksPhaseAuth
				}
			}
		case socksPhaseAuth:
			if len(p) >= 2 && p[0] == socks5AuthVersion && p[1] == 0 {
				c.phase = socksPhaseRequestHeader
			}
		}
	}
	return c.Conn.Write(p)
}

func (c *tcpOnlySocksConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.Conn.Close()
		if c.metrics != nil {
			c.metrics.ActiveConns.Add(-1)
		}
		c.tracker.EndHandler()
	})
	return err
}

func (c *tcpOnlySocksConn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return nil
}

func (c *tcpOnlySocksConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func newSOCKS5Server(
	ctx context.Context,
	opts Options,
	dialTimeout time.Duration,
	tracker *forward.ConnTracker,
	logf func(format string, args ...any),
) *socks5.Server {
	return &socks5.Server{
		Username: opts.Username,
		Password: opts.Password,
		Logf: func(format string, args ...any) {
			if ctx.Err() != nil {
				return
			}
			logf("socks5 proxy (%s): "+format, append([]any{opts.ListenAddr}, args...)...)
		},
		Dialer: func(_ context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" && network != "tcp4" && network != "tcp6" {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				if opts.OnEvent != nil {
					opts.OnEvent("warn", "error", "SOCKS5 UDP relay rejected")
				}
				return nil, errors.New("SOCKS5 UDP relay is not supported")
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil || host == "" || port == "" {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				return nil, fmt.Errorf("invalid SOCKS5 target %q", addr)
			}
			if err := validateTargetHostPort(host, port, opts); err != nil {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				if opts.OnEvent != nil {
					opts.OnEvent("warn", "error", fmt.Sprintf("SOCKS5 %s blocked: %v", addr, err))
				}
				return nil, err
			}
			if opts.Dialer == nil {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				return nil, errors.New("proxy dialer is not configured")
			}
			dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel()
			remoteConn, err := opts.Dialer.Dial(dialCtx, "tcp", addr)
			if err != nil {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				if opts.OnEvent != nil {
					opts.OnEvent("error", "error", fmt.Sprintf("SOCKS5 dial %s failed: %v", addr, err))
				}
				return nil, err
			}
			if opts.OnEvent != nil {
				opts.OnEvent("info", "traffic", fmt.Sprintf("SOCKS5 connect -> %s", addr))
			}
			return tracker.Track(remoteConn)
		},
	}
}
