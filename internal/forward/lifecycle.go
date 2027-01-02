package forward

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics tracks live atomic traffic and error counters for a running rule
// instance without ever acquiring a manager or mutation lock.
type Metrics struct {
	ActiveConns atomic.Int64
	TotalConns  atomic.Int64
	BytesIn     atomic.Int64
	BytesOut    atomic.Int64
	ErrorCount  atomic.Int64
}

// EventHook receives sanitized, non-sensitive traffic or error events from
// data-plane workers. Implementations must be concurrency-safe and lock-independent
// of rule lifecycle mutations.
type EventHook func(level, category, message string)

// WrapCountingConn wraps c to count bytes read (BytesIn) and written (BytesOut)
// while preserving TCP half-close (CloseRead/CloseWrite) and forwarding TLS
// HandshakeContext only when the underlying connection supports it.
func WrapCountingConn(c net.Conn, metrics *Metrics) net.Conn {
	if c == nil || metrics == nil {
		return c
	}
	base := countingConn{Conn: c, metrics: metrics}
	if hc, ok := c.(interface{ HandshakeContext(context.Context) error }); ok {
		return &countingHandshakeConn{countingConn: base, handshaker: hc}
	}
	return &base
}

type countingConn struct {
	net.Conn
	metrics *Metrics
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.metrics.BytesIn.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.metrics.BytesOut.Add(int64(n))
	}
	return n, err
}

// CloseRead forwards half-close when supported by the underlying connection.
func (c *countingConn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return errors.ErrUnsupported
}

// CloseWrite forwards half-close when supported by the underlying connection.
func (c *countingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

type countingHandshakeConn struct {
	countingConn
	handshaker interface{ HandshakeContext(context.Context) error }
}

// HandshakeContext delegates TLS handshake execution to the underlying conn.
func (c *countingHandshakeConn) HandshakeContext(ctx context.Context) error {
	return c.handshaker.HandshakeContext(ctx)
}

// DefaultDialTimeout bounds outbound dials for TCP forwards.
const DefaultDialTimeout = 15 * time.Second

// DefaultShutdownTimeout bounds graceful HTTP server drain on shutdown.
const DefaultShutdownTimeout = 3 * time.Second

// ConnTracker tracks active connections and handler goroutines so graceful
// shutdown can force-close lingering tunnels (TCP forwards, CONNECT tunnels,
// hijacked upgrades/WebSockets) and wait for all handlers to exit without
// risking WaitGroup Add/Wait races.
type ConnTracker struct {
	mu        sync.Mutex
	closed    bool
	conns     map[io.Closer]struct{}
	handlerWG sync.WaitGroup
}

// NewConnTracker creates an empty ConnTracker.
func NewConnTracker() *ConnTracker {
	return &ConnTracker{
		conns: make(map[io.Closer]struct{}),
	}
}

// BeginHandler registers a running connection handler goroutine. It returns
// false if shutdown has already started; otherwise the caller must call
// EndHandler when the goroutine finishes.
func (t *ConnTracker) BeginHandler() bool {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	t.handlerWG.Add(1)
	t.mu.Unlock()
	return true
}

// EndHandler marks a tracked handler goroutine complete.
func (t *ConnTracker) EndHandler() {
	t.handlerWG.Done()
}

// CloseAndWait closes all tracked connections, prevents new connections or
// handlers from starting, and waits until all tracked handler goroutines exit.
func (t *ConnTracker) CloseAndWait() {
	t.CloseAll()
	t.handlerWG.Wait()
}

// Add registers c with the tracker. If CloseAll has already been called, Add
// closes c immediately and returns false.
func (t *ConnTracker) Add(c io.Closer) bool {
	if c == nil {
		return false
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = c.Close()
		return false
	}
	t.conns[c] = struct{}{}
	t.mu.Unlock()
	return true
}

// Remove unregisters c without closing it.
func (t *ConnTracker) Remove(c io.Closer) {
	if c == nil {
		return
	}
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// ActiveCount returns the number of currently tracked connections.
func (t *ConnTracker) ActiveCount() int {
	t.mu.Lock()
	n := len(t.conns)
	t.mu.Unlock()
	return n
}

// CloseAll marks the tracker closed and closes every currently tracked connection.
func (t *ConnTracker) CloseAll() {
	t.mu.Lock()
	t.closed = true
	toClose := make([]io.Closer, 0, len(t.conns))
	for c := range t.conns {
		toClose = append(toClose, c)
	}
	clear(t.conns)
	t.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
}

// TrackedListener wraps a net.Listener so every accepted net.Conn is registered
// in a ConnTracker and automatically removed when closed.
type TrackedListener struct {
	net.Listener
	tracker *ConnTracker
	metrics *Metrics
}

// NewTrackedListener wraps ln with connection tracking via tracker.
func NewTrackedListener(ln net.Listener, tracker *ConnTracker) *TrackedListener {
	return NewTrackedListenerWithMetrics(ln, tracker, nil)
}

// NewTrackedListenerWithMetrics wraps ln with connection tracking and optional
// atomic byte counters on every accepted connection.
func NewTrackedListenerWithMetrics(ln net.Listener, tracker *ConnTracker, metrics *Metrics) *TrackedListener {
	return &TrackedListener{
		Listener: ln,
		tracker:  tracker,
		metrics:  metrics,
	}
}

// Accept accepts a connection and registers it in the listener's ConnTracker.
func (l *TrackedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.metrics != nil {
		c = WrapCountingConn(c, l.metrics)
	}
	return l.tracker.Track(c)
}

// Track unregisters the connection on close and preserves TCP half-close.
func (t *ConnTracker) Track(c net.Conn) (net.Conn, error) {
	tc := &trackedConn{Conn: c, tracker: t}
	if !t.Add(tc) {
		return nil, net.ErrClosed
	}
	return tc, nil
}

type trackedConn struct {
	net.Conn
	tracker   *ConnTracker
	closeOnce sync.Once
}

func (c *trackedConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.tracker.Remove(c)
		err = c.Conn.Close()
	})
	return err
}

// CloseRead forwards half-close when supported by the underlying connection.
func (c *trackedConn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return nil
}

// CloseWrite forwards half-close when supported by the underlying connection.
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// AcceptBackoff computes capped exponential backoff delays for transient Accept errors.
type AcceptBackoff struct {
	Initial time.Duration
	Max     time.Duration
	cur     time.Duration
}

// Next advances and returns the next backoff duration.
func (b *AcceptBackoff) Next() time.Duration {
	initial := b.Initial
	if initial <= 0 {
		initial = 5 * time.Millisecond
	}
	maxDelay := b.Max
	if maxDelay <= 0 {
		maxDelay = time.Second
	}
	if maxDelay < initial {
		maxDelay = initial
	}
	if b.cur <= 0 {
		b.cur = initial
	} else {
		b.cur *= 2
		if b.cur > maxDelay {
			b.cur = maxDelay
		}
	}
	return b.cur
}

// Reset clears the backoff delay after a successful Accept.
func (b *AcceptBackoff) Reset() {
	b.cur = 0
}

// Sleep waits for the next backoff interval or returns false if ctx is canceled first.
func (b *AcceptBackoff) Sleep(ctx context.Context) bool {
	d := b.Next()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// PipeConns copies data bidirectionally between a and b until both directions
// complete. On clean EOF, if the destination supports half-close (CloseWrite),
// it propagates half-close so the peer can finish sending. When half-close is
// unsupported (such as HTTP 101 upgrade bodies) or a non-EOF error occurs, both
// ends are closed immediately so the peer does not leak goroutines or sockets.
func PipeConns(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src io.ReadWriteCloser) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err == nil {
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				if cw.CloseWrite() == nil {
					return
				}
			}
		}
		_ = a.Close()
		_ = b.Close()
	}
	go copySide(a, b)
	go copySide(b, a)
	wg.Wait()
}
