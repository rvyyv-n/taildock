package manager

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"

	"github.com/rvyyv-n/taildock/internal/config"
)

func TestManagerStatusSignInAndReconnectionStates(t *testing.T) {
	backend := newFakeBackend()
	var statusErr atomic.Pointer[error]
	wrapped := &statusOverrideBackend{
		fakeBackend: backend,
		statusFn: func() (*ipnstate.Status, error) {
			if p := statusErr.Load(); p != nil {
				return nil, *p
			}
			backend.mu.Lock()
			defer backend.mu.Unlock()
			cp := *backend.status
			if backend.status.Self != nil {
				selfCp := *backend.status.Self
				cp.Self = &selfCp
			}
			return &cp, nil
		},
	}

	mgr := New(Options{Hostname: "desktop-node"})
	defer mgr.Shutdown()

	if err := mgr.AttachNodeAndStartInitial(context.Background(), wrapped, nil, backend.status, &config.Config{}, nil); err != nil {
		t.Fatalf("AttachNodeAndStartInitial: %v", err)
	}

	// Connected baseline.
	st := mgr.Status(context.Background())
	if !st.Ready || st.State != "running" || st.BackendState != "Running" || st.Self == nil || !st.Self.Online {
		t.Fatalf("expected running connected status, got %+v", st)
	}

	// Network drop: BackendState stays Running, Self.Online flips false -> reconnecting.
	backend.mu.Lock()
	backend.status.Self.Online = false
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if !st.Ready || st.State != "reconnecting" || st.BackendState != "Running" || st.Self == nil || st.Self.Online {
		t.Fatalf("expected reconnecting when Self.Online=false, got %+v", st)
	}

	// Backend transitions to Starting -> reconnecting.
	backend.mu.Lock()
	backend.status.BackendState = "Starting"
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if !st.Ready || st.State != "reconnecting" || st.BackendState != "Starting" {
		t.Fatalf("expected reconnecting when BackendState=Starting, got %+v", st)
	}

	// Transient Status() query error -> reconnecting with warning.
	queryErr := errors.New("localapi timeout")
	statusErr.Store(&queryErr)
	st = mgr.Status(context.Background())
	if !st.Ready || st.State != "reconnecting" || st.Warning == "" {
		t.Fatalf("expected reconnecting with warning on status error, got %+v", st)
	}
	statusErr.Store(nil)

	// Mid-session NeedsLogin without AuthURL yet -> still reports needs_login (not "needslogin").
	backend.mu.Lock()
	backend.status.BackendState = "NeedsLogin"
	backend.status.AuthURL = ""
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if st.State != "needs_login" || st.BackendState != "NeedsLogin" || st.AuthURL != "" {
		t.Fatalf("expected needs_login without url, got %+v", st)
	}

	// Mid-session SetAuthURL supplies the login link when backend status has not populated AuthURL yet.
	mgr.SetAuthURL("https://login.tailscale.com/a/reauth-1")
	st = mgr.Status(context.Background())
	if st.State != "needs_login" || st.AuthURL != "https://login.tailscale.com/a/reauth-1" {
		t.Fatalf("expected recorded mid-session AuthURL, got %+v", st)
	}

	// Backend AuthURL overrides cached AuthURL when present.
	backend.mu.Lock()
	backend.status.AuthURL = "https://login.tailscale.com/a/reauth-2"
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if st.State != "needs_login" || st.AuthURL != "https://login.tailscale.com/a/reauth-2" {
		t.Fatalf("expected live AuthURL, got %+v", st)
	}

	// NeedsMachineAuth maps cleanly.
	backend.mu.Lock()
	backend.status.BackendState = "NeedsMachineAuth"
	backend.status.AuthURL = ""
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if st.State != "needs_machine_auth" || st.BackendState != "NeedsMachineAuth" {
		t.Fatalf("expected needs_machine_auth, got %+v", st)
	}

	// Recovery back to Running + Online clears stale AuthURL.
	backend.mu.Lock()
	backend.status.BackendState = "Running"
	backend.status.Self.Online = true
	backend.mu.Unlock()
	st = mgr.Status(context.Background())
	if !st.Ready || st.State != "running" || st.AuthURL != "" {
		t.Fatalf("expected clean running recovery, got %+v", st)
	}
}

func TestManagerTCPListenersSurviveNetworkDropAndPreserveManualStop(t *testing.T) {
	// Start two real local echo servers simulating tailnet targets.
	echoA := startTCPEchoServer(t, "A:")
	defer echoA.Close()
	echoB := startTCPEchoServer(t, "B:")
	defer echoB.Close()

	var online atomic.Bool
	online.Store(true)

	backend := newFakeBackend()
	backend.dialFn = func(ctx context.Context, network, address string) (net.Conn, error) {
		if !online.Load() {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("network is unreachable")}
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	wrapped := &statusOverrideBackend{
		fakeBackend: backend,
		statusFn: func() (*ipnstate.Status, error) {
			backend.mu.Lock()
			defer backend.mu.Unlock()
			cp := *backend.status
			selfCp := *backend.status.Self
			selfCp.Online = online.Load()
			cp.Self = &selfCp
			return &cp, nil
		},
	}

	cfg := &config.Config{
		TCPForwards: []config.TCPForward{
			{ListenAddr: "127.0.0.1:0", TargetAddr: echoA.Addr().String()},
			{ListenAddr: "127.0.0.1:0", TargetAddr: echoB.Addr().String()},
		},
	}

	mgr := New(Options{Hostname: "desktop-recovery"})
	defer mgr.Shutdown()

	if err := mgr.AttachNodeAndStartInitial(context.Background(), wrapped, nil, backend.status, cfg, nil); err != nil {
		t.Fatalf("AttachNodeAndStartInitial: %v", err)
	}

	rules := mgr.ListRules()
	if len(rules) != 2 {
		t.Fatalf("got %d rules, want 2", len(rules))
	}
	ruleA, ruleB := rules[0], rules[1]
	addrA, addrB := ruleA.BoundAddr, ruleB.BoundAddr

	// Both tunnels pass traffic initially.
	if got := tcpRoundTrip(t, addrA, "ping1"); got != "A:ping1" {
		t.Fatalf("tunnel A initial echo = %q, want A:ping1", got)
	}
	if got := tcpRoundTrip(t, addrB, "ping1"); got != "B:ping1" {
		t.Fatalf("tunnel B initial echo = %q, want B:ping1", got)
	}

	// Manually stop tunnel B.
	stoppedB, err := mgr.StopRule(ruleB.ID)
	if err != nil {
		t.Fatalf("StopRule(%s): %v", ruleB.ID, err)
	}
	if stoppedB.State != StateStopped {
		t.Fatalf("tunnel B state = %q, want stopped", stoppedB.State)
	}

	// Simulate network loss.
	online.Store(false)
	if st := mgr.Status(context.Background()); st.State != "reconnecting" {
		t.Fatalf("status while offline = %q, want reconnecting", st.State)
	}

	// Connections to tunnel A fail gracefully while offline, while listener remains bound.
	conn, err := net.DialTimeout("tcp", addrA, time.Second)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(conn, "offline")
		buf := make([]byte, 32)
		n, readErr := conn.Read(buf)
		_ = conn.Close()
		if readErr == nil && n > 0 {
			t.Fatalf("expected offline tunnel A read failure, got %q", string(buf[:n]))
		}
	}

	// Restore network without re-attaching or creating duplicate listeners.
	online.Store(true)
	if st := mgr.Status(context.Background()); st.State != "running" {
		t.Fatalf("status after reconnect = %q, want running", st.State)
	}

	// Tunnel A still uses the exact same bound listener and passes new connections.
	afterRules := mgr.ListRules()
	if len(afterRules) != 2 {
		t.Fatalf("rule count changed after recovery: %d", len(afterRules))
	}
	if afterRules[0].State != StateRunning || afterRules[0].BoundAddr != addrA {
		t.Fatalf("tunnel A changed across recovery: %+v (want running on %s)", afterRules[0], addrA)
	}
	if got := tcpRoundTrip(t, addrA, "ping2"); got != "A:ping2" {
		t.Fatalf("tunnel A post-recovery echo = %q, want A:ping2", got)
	}

	// Manually stopped tunnel B stays stopped and does not accept connections.
	if afterRules[1].State != StateStopped || afterRules[1].BoundAddr != "" {
		t.Fatalf("manually stopped tunnel B restarted across recovery: %+v", afterRules[1])
	}
	if c, err := net.DialTimeout("tcp", addrB, 250*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("manually stopped tunnel B still accepted connections on %s", addrB)
	}
}

type statusOverrideBackend struct {
	*fakeBackend
	statusFn func() (*ipnstate.Status, error)
}

func (b *statusOverrideBackend) Status(context.Context) (*ipnstate.Status, error) {
	return b.statusFn()
}

func startTCPEchoServer(t *testing.T, prefix string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 256)
				n, err := conn.Read(buf)
				if err != nil || n == 0 {
					return
				}
				_, _ = conn.Write(append([]byte(prefix), buf[:n]...))
			}(c)
		}
	}()
	return ln
}

func tcpRoundTrip(t *testing.T, addr, payload string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatalf("write %s: %v", addr, err)
	}
	buf, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read %s: %v", addr, err)
	}
	return string(buf)
}
