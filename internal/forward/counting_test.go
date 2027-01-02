package forward

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

type fakeHandshakeConn struct {
	net.Conn
	onHandshake func(ctx context.Context) error
}

func (c *fakeHandshakeConn) HandshakeContext(ctx context.Context) error {
	return c.onHandshake(ctx)
}

type oneShotListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newOneShotListener() *oneShotListener {
	return &oneShotListener{
		ch:     make(chan net.Conn, 4),
		closed: make(chan struct{}),
	}
}

func (l *oneShotListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneShotListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *oneShotListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}

func TestWrapCountingConnPreservesHandshakeContextInServeTCP(t *testing.T) {
	t.Run("runs HandshakeContext before dialing target and counts bytes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var wg sync.WaitGroup
		ln := newOneShotListener()
		metrics := &Metrics{}

		var handshakeCalled atomic.Bool
		var dialSawHandshake atomic.Bool

		clientEnd, serverEnd := net.Pipe()
		defer clientEnd.Close()

		// Wrap serverEnd with HandshakeContext.
		hsConn := &fakeHandshakeConn{
			Conn: serverEnd,
			onHandshake: func(context.Context) error {
				handshakeCalled.Store(true)
				return nil
			},
		}

		// Local backend echo server over net.Pipe.
		dialer := node.DialFunc(func(context.Context, string, string) (net.Conn, error) {
			dialSawHandshake.Store(handshakeCalled.Load())
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				_, _ = io.Copy(b, b)
			}()
			return a, nil
		})

		ServeTCP(ctx, &wg, ln, TCPOptions{
			ListenAddr: ":443",
			TargetAddr: "127.0.0.1:3000",
			Dialer:     dialer,
			Metrics:    metrics,
			EventLabel: "expose-tls",
			Logf:       func(string, ...any) {},
		})

		ln.ch <- hsConn

		payload := []byte("hello-tls-counting")
		if _, err := clientEnd.Write(payload); err != nil {
			t.Fatalf("client write: %v", err)
		}
		reply := make([]byte, len(payload))
		if _, err := io.ReadFull(clientEnd, reply); err != nil {
			t.Fatalf("client read: %v", err)
		}
		if string(reply) != string(payload) {
			t.Fatalf("echo mismatch: got %q, want %q", reply, payload)
		}
		_ = clientEnd.Close()

		cancel()
		wg.Wait()

		if !handshakeCalled.Load() {
			t.Fatalf("HandshakeContext was never called through WrapCountingConn")
		}
		if !dialSawHandshake.Load() {
			t.Fatalf("Dialer was called BEFORE HandshakeContext completed")
		}
		if metrics.TotalConns.Load() != 1 || metrics.ActiveConns.Load() != 0 {
			t.Fatalf("unexpected conn counts: total=%d active=%d", metrics.TotalConns.Load(), metrics.ActiveConns.Load())
		}
		if metrics.BytesIn.Load() != int64(len(payload)) || metrics.BytesOut.Load() != int64(len(payload)) {
			t.Fatalf("unexpected byte counts: in=%d out=%d want %d", metrics.BytesIn.Load(), metrics.BytesOut.Load(), len(payload))
		}
	})

	t.Run("handshake failure aborts before dialing target and increments ErrorCount", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var wg sync.WaitGroup
		ln := newOneShotListener()
		metrics := &Metrics{}
		var dialed atomic.Bool

		clientEnd, serverEnd := net.Pipe()
		defer clientEnd.Close()

		hsDone := make(chan struct{})
		hsConn := &fakeHandshakeConn{
			Conn: serverEnd,
			onHandshake: func(context.Context) error {
				defer close(hsDone)
				return errors.New("bad tls cert")
			},
		}

		ServeTCP(ctx, &wg, ln, TCPOptions{
			ListenAddr: ":443",
			TargetAddr: "127.0.0.1:3000",
			Dialer: node.DialFunc(func(context.Context, string, string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("should not dial")
			}),
			Metrics:    metrics,
			EventLabel: "expose-tls",
			Logf:       func(string, ...any) {},
		})

		ln.ch <- hsConn
		select {
		case <-hsDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for HandshakeContext")
		}

		cancel()
		wg.Wait()

		if dialed.Load() {
			t.Fatalf("local target was dialed despite TLS handshake failure")
		}
		if metrics.ErrorCount.Load() == 0 {
			t.Fatalf("expected ErrorCount > 0 after handshake failure")
		}
	})
}

func TestWrapCountingConnPreservesHalfCloseAndPipeCleanup(t *testing.T) {
	t.Run("TCP CloseWrite half-close propagates through counting wrapper", func(t *testing.T) {
		// Start a real TCP echo-after-EOF server: reads until client CloseWrite,
		// then writes response and closes. This strictly fails if CloseWrite is lost!
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		serverDone := make(chan error, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				serverDone <- err
				return
			}
			defer c.Close()
			data, err := io.ReadAll(c)
			if err != nil {
				serverDone <- err
				return
			}
			_, err = c.Write(append([]byte("ack:"), data...))
			serverDone <- err
		}()

		// ServeTCP forwarding to that server with Metrics enabled (uses WrapCountingConn).
		fwdLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("fwd listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		metrics := &Metrics{}
		ServeTCP(ctx, &wg, fwdLn, TCPOptions{
			ListenAddr: fwdLn.Addr().String(),
			TargetAddr: ln.Addr().String(),
			Dialer:     node.DialFunc((&net.Dialer{}).DialContext),
			Metrics:    metrics,
			Logf:       func(string, ...any) {},
		})

		conn, err := net.Dial("tcp", fwdLn.Addr().String())
		if err != nil {
			t.Fatalf("dial forwarder: %v", err)
		}
		tcpConn := conn.(*net.TCPConn)
		if _, err := tcpConn.Write([]byte("halfclose")); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := tcpConn.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
		_ = tcpConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		got, err := io.ReadAll(tcpConn)
		_ = tcpConn.Close()
		if err != nil {
			t.Fatalf("read after half-close failed: %v", err)
		}
		if string(got) != "ack:halfclose" {
			t.Fatalf("got %q, want %q", string(got), "ack:halfclose")
		}
		if err := <-serverDone; err != nil {
			t.Fatalf("server error: %v", err)
		}

		cancel()
		wg.Wait()

		if metrics.BytesIn.Load() != int64(len("halfclose")) || metrics.BytesOut.Load() != int64(len("ack:halfclose")) {
			t.Fatalf("unexpected byte counts: in=%d out=%d", metrics.BytesIn.Load(), metrics.BytesOut.Load())
		}
	})

	t.Run("non-CloseWrite conn wrapped in countingConn does not leak in PipeConns", func(t *testing.T) {
		a1, a2 := net.Pipe()
		b1, b2 := net.Pipe()
		defer a1.Close()
		defer b1.Close()

		metrics := &Metrics{}
		wa2 := WrapCountingConn(a2, metrics)
		if _, hasHS := wa2.(interface{ HandshakeContext(context.Context) error }); hasHS {
			t.Fatalf("plain net.Pipe should not advertise HandshakeContext")
		}

		done := make(chan struct{})
		go func() {
			PipeConns(wa2, b2)
			close(done)
		}()

		_ = a1.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("PipeConns leaked when wrapped non-CloseWrite peer closed")
		}
	})
}
