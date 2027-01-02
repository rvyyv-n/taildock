package manager

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"

	"github.com/rvyyv-n/taildock/internal/config"
)

type fakeBackend struct {
	mu           sync.Mutex
	status       *ipnstate.Status
	prefs        *ipn.Prefs
	dialFn       func(ctx context.Context, network, address string) (net.Conn, error)
	listenFn     func(network, addr string, useTLS bool) (net.Listener, error)
	pingFn       func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error)
	editPrefsErr error
	listenCalls  []string
}

func newFakeBackend() *fakeBackend {
	kExit := key.NewNode().Public()
	kPeer := key.NewNode().Public()
	return &fakeBackend{
		status: &ipnstate.Status{
			BackendState: "Running",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.100")},
			CurrentTailnet: &ipnstate.TailnetStatus{
				Name:           "example.com",
				MagicDNSSuffix: "tail1234.ts.net",
			},
			Self: &ipnstate.PeerStatus{
				ID:           tailcfg.StableNodeID("nSelf"),
				HostName:     "bridge",
				DNSName:      "bridge.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.100")},
				Online:       true,
				OS:           "linux",
			},
			Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				kExit: {
					ID:             tailcfg.StableNodeID("nExit"),
					HostName:       "home-exit",
					DNSName:        "home-exit.tail1234.ts.net.",
					TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.1")},
					OS:             "linux",
					Online:         true,
					Active:         true,
					CurAddr:        "203.0.113.5:41641",
					Relay:          "nyc",
					ExitNodeOption: true,
				},
				kPeer: {
					ID:             tailcfg.StableNodeID("nPeer"),
					HostName:       "workstation",
					DNSName:        "workstation.tail1234.ts.net.",
					TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.2")},
					OS:             "windows",
					Online:         true,
					Active:         false,
					Relay:          "sfo",
					ExitNodeOption: false,
				},
			},
		},
		prefs: &ipn.Prefs{},
	}
}

func (f *fakeBackend) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	f.mu.Lock()
	fn := f.dialFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, network, address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

func (f *fakeBackend) Listen(network, addr string) (net.Listener, error) {
	f.mu.Lock()
	f.listenCalls = append(f.listenCalls, "tcp:"+addr)
	fn := f.listenFn
	f.mu.Unlock()
	if fn != nil {
		return fn(network, addr, false)
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func (f *fakeBackend) ListenTLS(network, addr string) (net.Listener, error) {
	f.mu.Lock()
	f.listenCalls = append(f.listenCalls, "tls:"+addr)
	fn := f.listenFn
	f.mu.Unlock()
	if fn != nil {
		return fn(network, addr, true)
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func (f *fakeBackend) Status(context.Context) (*ipnstate.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeBackend) GetPrefs(context.Context) (*ipn.Prefs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.prefs
	return &cp, nil
}

func (f *fakeBackend) EditPrefs(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.editPrefsErr != nil {
		return nil, f.editPrefsErr
	}
	if mp.ExitNodeIDSet {
		f.prefs.ExitNodeID = mp.ExitNodeID
	}
	if mp.ExitNodeIPSet {
		f.prefs.ExitNodeIP = mp.ExitNodeIP
	}
	if mp.AutoExitNodeSet {
		f.prefs.AutoExitNode = mp.AutoExitNode
	}
	// Reflect active exit node on peer status snapshot for Status/Peers checks.
	if f.status != nil {
		f.status.ExitNodeStatus = nil
		for _, p := range f.status.Peer {
			if p == nil {
				continue
			}
			p.ExitNode = !f.prefs.ExitNodeID.IsZero() && p.ID == f.prefs.ExitNodeID
			if p.ExitNode {
				f.status.ExitNodeStatus = &ipnstate.ExitNodeStatus{
					ID:     p.ID,
					Online: p.Online,
				}
			}
		}
	}
	cp := *f.prefs
	return &cp, nil
}

func (f *fakeBackend) Ping(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
	f.mu.Lock()
	fn := f.pingFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, ip, pingType)
	}
	return &ipnstate.PingResult{
		IP:             ip.String(),
		NodeIP:         ip.String(),
		NodeName:       "home-exit.tail1234.ts.net.",
		LatencySeconds: 0.012,
		Endpoint:       "203.0.113.5:41641",
	}, nil
}

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func TestManagerLoginTransitionAndReadinessGate(t *testing.T) {
	mgr := New(Options{
		Hostname: "my-bridge",
		Private:  true,
	})
	defer mgr.Shutdown()

	// Before OnAuthURL: starting, not ready.
	st := mgr.Status(context.Background())
	if st.State != "starting" || st.Ready || st.AuthURL != "" {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	// Mutations and peers must be rejected before ready.
	if _, err := mgr.Peers(context.Background()); !errors.Is(err, ErrNotReady) {
		t.Fatalf("expected ErrNotReady for Peers before attach, got %v", err)
	}
	if _, err := mgr.AddRule(RuleSpec{Type: "tcp", ListenAddr: "127.0.0.1:0", Target: "100.64.0.1:22"}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("expected ErrNotReady for AddRule before attach, got %v", err)
	}

	// OnAuthURL fires during srv.Up.
	loginURL := "https://login.tailscale.com/a/secret-login-id"
	mgr.SetAuthURL(loginURL)

	st = mgr.Status(context.Background())
	if st.State != "needs_login" || st.Ready || st.AuthURL != loginURL {
		t.Fatalf("unexpected login status: %+v", st)
	}

	// Login URL must never appear in the event ring!
	evs := mgr.Events(EventFilter{})
	for _, ev := range evs.Events {
		if strings.Contains(ev.Message, loginURL) || strings.Contains(ev.Message, "secret-login-id") {
			t.Fatalf("login URL leaked into event ring: %+v", ev)
		}
	}

	// Attach live backend -> transitions to running, clears auth_url, exposes live self & peers.
	backend := newFakeBackend()
	if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
		t.Fatalf("AttachNodeAndStartInitial failed: %v", err)
	}

	st = mgr.Status(context.Background())
	if st.State != "running" || !st.Ready || st.AuthURL != "" {
		t.Fatalf("unexpected connected status: %+v", st)
	}
	if st.Self == nil || st.Self.DNSName != "bridge.tail1234.ts.net" || len(st.Self.TailscaleIPs) != 1 {
		t.Fatalf("unexpected self info: %+v", st.Self)
	}
	if st.Tailnet == nil || st.Tailnet.MagicDNSSuffix != "tail1234.ts.net" {
		t.Fatalf("unexpected tailnet info: %+v", st.Tailnet)
	}
}

func TestManagerLiveCRUDCountersAndEventsForAllRuleTypes(t *testing.T) {
	// Upstream HTTP server (simulated tailnet web service).
	upstreamHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "ok host=%s path=%s", r.Host, r.URL.Path)
	}))
	defer upstreamHTTP.Close()

	// Upstream TCP echo server.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Track tailnet expose listeners so we can dial them directly in this test.
	var exposeMu sync.Mutex
	exposeAddrs := make(map[string]string)

	backend := newFakeBackend()
	backend.listenFn = func(network, addr string, useTLS bool) (net.Listener, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		exposeMu.Lock()
		exposeAddrs[addr] = ln.Addr().String()
		exposeMu.Unlock()
		return ln, nil
	}

	mgr := New(Options{
		Hostname:                  "bridge",
		DefaultRewriteOrigin:      true,
		ShutdownTimeout:           500 * time.Millisecond,
		AllowLoopbackProxyTargets: true,
	})
	defer mgr.Shutdown()

	if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// 1. HTTP forward rule + traffic + counter verification.
	httpRule, err := mgr.AddRule(RuleSpec{
		Type:         "http",
		ListenAddr:   "127.0.0.1:0",
		Target:       upstreamHTTP.URL,
		PreserveHost: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("AddRule http: %v", err)
	}
	if httpRule.State != StateRunning || httpRule.BoundAddr == "" || !httpRule.PreserveHost {
		t.Fatalf("unexpected http rule: %+v", httpRule)
	}

	resp, err := http.Get("http://" + httpRule.BoundAddr + "/hello?secret=do-not-log")
	if err != nil {
		t.Fatalf("GET http forward: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "host="+httpRule.BoundAddr) {
		t.Fatalf("unexpected http forward response: %d %q", resp.StatusCode, string(body))
	}

	gotHTTP, err := mgr.GetRule(httpRule.ID)
	if err != nil {
		t.Fatalf("GetRule http: %v", err)
	}
	if gotHTTP.Stats.TotalConns < 1 || gotHTTP.Stats.BytesIn == 0 || gotHTTP.Stats.BytesOut == 0 {
		t.Fatalf("expected non-zero HTTP stats, got %+v", gotHTTP.Stats)
	}

	// Verify query string was NOT logged into events.
	evs := mgr.Events(EventFilter{TunnelID: httpRule.ID})
	for _, ev := range evs.Events {
		if strings.Contains(ev.Message, "do-not-log") {
			t.Fatalf("query string leaked into event: %+v", ev)
		}
	}

	// 2. TCP forward rule + traffic + stop/start toggle.
	tcpRule, err := mgr.AddRule(RuleSpec{
		Type:       "tcp",
		ListenAddr: "127.0.0.1:0",
		Target:     echoLn.Addr().String(),
	})
	if err != nil {
		t.Fatalf("AddRule tcp: %v", err)
	}
	c, err := net.Dial("tcp", tcpRule.BoundAddr)
	if err != nil {
		t.Fatalf("dial tcp forward: %v", err)
	}
	_, _ = c.Write([]byte("ping-tcp"))
	buf := make([]byte, 8)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping-tcp" {
		t.Fatalf("tcp echo failed: %q %v", string(buf), err)
	}
	_ = c.Close()

	// Stop and verify port is closed, then restart.
	stoppedTCP, err := mgr.StopRule(tcpRule.ID)
	if err != nil || stoppedTCP.State != StateStopped {
		t.Fatalf("StopRule tcp: %+v %v", stoppedTCP, err)
	}
	if conn, err := net.DialTimeout("tcp", tcpRule.BoundAddr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("expected stopped TCP forward listener to be closed")
	}
	startedTCP, err := mgr.StartRule(tcpRule.ID)
	if err != nil || startedTCP.State != StateRunning {
		t.Fatalf("StartRule tcp: %+v %v", startedTCP, err)
	}

	// 3. Expose rule (plain TCP) + live toggle to TLS on same port.
	expRule, err := mgr.AddRule(RuleSpec{
		Type:       "expose",
		RemotePort: "8443",
		Target:     echoLn.Addr().String(),
		TLS:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("AddRule expose: %v", err)
	}
	if expRule.TLS || expRule.RemotePort != "8443" {
		t.Fatalf("unexpected expose rule: %+v", expRule)
	}
	exposeMu.Lock()
	expDialAddr := exposeAddrs[":8443"]
	exposeMu.Unlock()
	ec, err := net.Dial("tcp", expDialAddr)
	if err != nil {
		t.Fatalf("dial expose listener: %v", err)
	}
	_, _ = ec.Write([]byte("exp!"))
	ebuf := make([]byte, 4)
	if _, err := io.ReadFull(ec, ebuf); err != nil || string(ebuf) != "exp!" {
		t.Fatalf("expose echo failed: %q %v", string(ebuf), err)
	}
	_ = ec.Close()

	// Toggle same-port expose rule to TLS=true.
	expTLS, err := mgr.UpdateRule(expRule.ID, RuleSpec{
		Type:       "expose",
		RemotePort: "8443",
		Target:     echoLn.Addr().String(),
		TLS:        boolPtr(true),
	})
	if err != nil {
		t.Fatalf("UpdateRule expose -> tls failed: %v", err)
	}
	if !expTLS.TLS || expTLS.State != StateRunning {
		t.Fatalf("expected running TLS expose rule, got %+v", expTLS)
	}

	// 4. Proxy rule with auth: password never returned and NEVER lost on edit!
	proxyRule, err := mgr.AddRule(RuleSpec{
		Type:       "proxy",
		ListenAddr: "127.0.0.1:0",
		ProxyUser:  strPtr("alice"),
		ProxyPass:  strPtr("super-secret-pw"),
	})
	if err != nil {
		t.Fatalf("AddRule proxy: %v", err)
	}
	if !proxyRule.ProxyAuthEnabled || proxyRule.ProxyUser != "alice" {
		t.Fatalf("unexpected proxy rule: %+v", proxyRule)
	}

	// Duplicate second proxy rule must be rejected.
	if _, err := mgr.AddRule(RuleSpec{Type: "proxy", ListenAddr: "127.0.0.1:0"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate proxy rule, got %v", err)
	}

	checkProxyAuth := func(proxyAddr, user, pass string, wantStatus int) {
		t.Helper()
		proxyURL := &url.URL{Scheme: "http", Host: proxyAddr}
		client := &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyURL(proxyURL),
				ProxyConnectHeader: func() http.Header {
					return nil
				}(),
			},
			Timeout: 3 * time.Second,
		}
		defer client.CloseIdleConnections()
		req, _ := http.NewRequest(http.MethodGet, upstreamHTTP.URL+"/proxied", nil)
		if user != "" || pass != "" {
			cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
			req.Header.Set("Proxy-Authorization", "Basic "+cred)
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxy request failed: %v", err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != wantStatus {
			t.Fatalf("proxy request status = %d, want %d", r.StatusCode, wantStatus)
		}
	}

	checkProxyAuth(proxyRule.BoundAddr, "", "", http.StatusProxyAuthRequired)
	checkProxyAuth(proxyRule.BoundAddr, "alice", "super-secret-pw", http.StatusOK)

	// Edit proxy (omitting password / sending empty password string) -> MUST preserve existing password!
	editedProxy, err := mgr.UpdateRule(proxyRule.ID, RuleSpec{
		Type:       "proxy",
		ListenAddr: "127.0.0.1:0",
		ProxyUser:  strPtr("alice"),
		ProxyPass:  strPtr(""), // blank password input in UI form
	})
	if err != nil {
		t.Fatalf("UpdateRule proxy preserving password failed: %v", err)
	}
	if !editedProxy.ProxyAuthEnabled || editedProxy.ProxyUser != "alice" {
		t.Fatalf("expected auth preserved after edit, got %+v", editedProxy)
	}
	checkProxyAuth(editedProxy.BoundAddr, "", "", http.StatusProxyAuthRequired)
	checkProxyAuth(editedProxy.BoundAddr, "alice", "super-secret-pw", http.StatusOK)

	// Clear auth explicitly -> unauthenticated request now succeeds.
	clearedProxy, err := mgr.UpdateRule(proxyRule.ID, RuleSpec{
		Type:           "proxy",
		ListenAddr:     "127.0.0.1:0",
		ClearProxyAuth: true,
	})
	if err != nil {
		t.Fatalf("UpdateRule proxy clear auth failed: %v", err)
	}
	if clearedProxy.ProxyAuthEnabled || clearedProxy.ProxyUser != "" {
		t.Fatalf("expected auth cleared, got %+v", clearedProxy)
	}
	checkProxyAuth(clearedProxy.BoundAddr, "", "", http.StatusOK)

	// Ensure proxy password never leaked into any event.
	allEvents := mgr.Events(EventFilter{})
	for _, ev := range allEvents.Events {
		if strings.Contains(ev.Message, "super-secret-pw") {
			t.Fatalf("proxy password leaked into event: %+v", ev)
		}
	}

	// Delete rule cleanly.
	if err := mgr.DeleteRule(tcpRule.ID); err != nil {
		t.Fatalf("DeleteRule tcp: %v", err)
	}
	if _, err := mgr.GetRule(tcpRule.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestManagerUpdateRollbackSemantics(t *testing.T) {
	t.Run("different-port bind failure keeps original listener running uninterrupted", func(t *testing.T) {
		// Occupy a local port to force a bind failure.
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen occupied: %v", err)
		}
		defer occupied.Close()

		backend := newFakeBackend()
		mgr := New(Options{Hostname: "bridge", ShutdownTimeout: 300 * time.Millisecond})
		defer mgr.Shutdown()
		if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
			t.Fatalf("attach: %v", err)
		}

		// Pick a free concrete port for the initial rule.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		origAddr := probe.Addr().String()
		_ = probe.Close()

		rule, err := mgr.AddRule(RuleSpec{
			Type:       "tcp",
			ListenAddr: origAddr,
			Target:     "100.64.0.1:22",
		})
		if err != nil {
			t.Fatalf("AddRule: %v", err)
		}

		// Attempt to move rule onto occupied port -> must fail and keep origAddr running.
		if _, err := mgr.UpdateRule(rule.ID, RuleSpec{
			Type:       "tcp",
			ListenAddr: occupied.Addr().String(),
			Target:     "100.64.0.1:22",
		}); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict on occupied port, got %v", err)
		}

		got, err := mgr.GetRule(rule.ID)
		if err != nil || got.State != StateRunning || got.BoundAddr != origAddr {
			t.Fatalf("expected original rule still running on %s, got %+v (%v)", origAddr, got, err)
		}
	})

	t.Run("same-port failure restores original listener when possible", func(t *testing.T) {
		backend := newFakeBackend()
		var listenAttempt atomic.Int32
		mgr := New(Options{
			Hostname:        "bridge",
			ShutdownTimeout: 300 * time.Millisecond,
			ListenFn: func(network, address string) (net.Listener, error) {
				n := listenAttempt.Add(1)
				if n == 2 {
					return nil, errors.New("simulated transient bind failure")
				}
				return net.Listen(network, address)
			},
		})
		defer mgr.Shutdown()
		if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
			t.Fatalf("attach: %v", err)
		}

		probe, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := probe.Addr().String()
		_ = probe.Close()

		rule, err := mgr.AddRule(RuleSpec{
			Type:       "tcp",
			ListenAddr: addr,
			Target:     "100.64.0.1:22",
		})
		if err != nil {
			t.Fatalf("AddRule: %v", err)
		}

		// Same-port update triggers attempt #2 (fails) -> restores via attempt #3!
		_, err = mgr.UpdateRule(rule.ID, RuleSpec{
			Type:       "tcp",
			ListenAddr: addr,
			Target:     "100.64.0.2:2222",
		})
		if err == nil || errors.Is(err, ErrRestoreFailed) {
			t.Fatalf("expected bind error with successful restore, got %v", err)
		}

		got, err := mgr.GetRule(rule.ID)
		if err != nil || got.State != StateRunning || got.Target != "100.64.0.1:22" {
			t.Fatalf("expected restored original rule running with old target, got %+v (%v)", got, err)
		}
	})

	t.Run("same-port failure reports stopped when restore also fails", func(t *testing.T) {
		backend := newFakeBackend()
		var listenAttempt atomic.Int32
		mgr := New(Options{
			Hostname:        "bridge",
			ShutdownTimeout: 300 * time.Millisecond,
			ListenFn: func(network, address string) (net.Listener, error) {
				n := listenAttempt.Add(1)
				if n >= 2 {
					return nil, errors.New("port permanently stolen")
				}
				return net.Listen(network, address)
			},
		})
		defer mgr.Shutdown()
		if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
			t.Fatalf("attach: %v", err)
		}

		probe, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := probe.Addr().String()
		_ = probe.Close()

		rule, err := mgr.AddRule(RuleSpec{
			Type:       "tcp",
			ListenAddr: addr,
			Target:     "100.64.0.1:22",
		})
		if err != nil {
			t.Fatalf("AddRule: %v", err)
		}

		snap, err := mgr.UpdateRule(rule.ID, RuleSpec{
			Type:       "tcp",
			ListenAddr: addr,
			Target:     "100.64.0.2:2222",
		})
		if !errors.Is(err, ErrRestoreFailed) {
			t.Fatalf("expected ErrRestoreFailed, got %v", err)
		}
		if snap.State != StateStopped || snap.LastError == "" {
			t.Fatalf("expected failed restore reported as stopped with last_error, got %+v", snap)
		}
	})

	t.Run("rejects conflict with UI listener address", func(t *testing.T) {
		backend := newFakeBackend()
		mgr := New(Options{
			Hostname:     "bridge",
			UIListenAddr: "127.0.0.1:8282",
		})
		defer mgr.Shutdown()
		if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
			t.Fatalf("attach: %v", err)
		}

		if _, err := mgr.AddRule(RuleSpec{
			Type:       "tcp",
			ListenAddr: "127.0.0.1:8282",
			Target:     "100.64.0.1:22",
		}); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict with UI listener, got %v", err)
		}
	})
}

func TestManagerPeersPingExitAndProfileSave(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"default":"home","profiles":{"home":{"proxy":"1055"},"work":{"hostname":"work-node","private":true}}}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	backend := newFakeBackend()
	mgr := New(Options{
		Hostname:        "work-node",
		ActiveProfile:   "work",
		SaveConfigPath:  cfgPath,
		ShutdownTimeout: 300 * time.Millisecond,
	})
	defer mgr.Shutdown()
	if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// Peers report exit capability.
	peers, err := mgr.Peers(context.Background())
	if err != nil || len(peers) != 2 {
		t.Fatalf("Peers: %+v (%v)", peers, err)
	}
	if !peers[0].ExitNodeOption || peers[1].ExitNodeOption {
		t.Fatalf("unexpected ExitNodeOption flags: %+v", peers)
	}

	// Ping peer.
	pingRes, err := mgr.Ping(context.Background(), PingRequest{Target: "home-exit"})
	if err != nil || !pingRes.Direct || pingRes.SuccessCount != 1 {
		t.Fatalf("Ping failed: %+v (%v)", pingRes, err)
	}

	// Select exit node, reject non-exit peer, then clear.
	if _, err := mgr.SetExitNode(context.Background(), "workstation"); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for non-exit peer, got %v", err)
	}
	exitRes, err := mgr.SetExitNode(context.Background(), "home-exit")
	if err != nil || exitRes.PeerIP != "100.64.0.1" {
		t.Fatalf("SetExitNode failed: %+v (%v)", exitRes, err)
	}

	// Add one running rule and one stopped rule.
	runningRule, err := mgr.AddRule(RuleSpec{
		Type:       "tcp",
		ListenAddr: "127.0.0.1:0",
		Target:     "100.64.0.2:22",
	})
	if err != nil {
		t.Fatalf("AddRule running: %v", err)
	}
	if _, err := mgr.AddRule(RuleSpec{
		Type:       "http",
		ListenAddr: "127.0.0.1:0",
		Target:     "http://workstation:8080",
		Enabled:    boolPtr(false),
	}); err != nil {
		t.Fatalf("AddRule stopped: %v", err)
	}

	// Refuses to overwrite non-active profile "home".
	if _, err := mgr.SaveProfile("home"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict overwriting other profile, got %v", err)
	}

	// Save active profile "work": only running rules + exit node saved, stopped rule stays session-only.
	saved, err := mgr.SaveProfile("")
	if err != nil {
		t.Fatalf("SaveProfile active failed: %v", err)
	}
	if saved.Profile != "work" || saved.Created || saved.RulesSaved.TCP != 1 || saved.RulesSaved.HTTP != 0 || saved.RulesSaved.Proxy {
		t.Fatalf("unexpected SaveProfile result: %+v", saved)
	}

	cf, err := config.LoadConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if cf.Default != "home" {
		t.Fatalf("Default changed unexpectedly: %q", cf.Default)
	}
	work := cf.Profiles["work"]
	if work.Hostname == nil || *work.Hostname != "work-node" || work.Private == nil || !*work.Private {
		t.Fatalf("unrelated settings lost: %+v", work)
	}
	if work.HTTP != nil || work.TCP == nil || len(*work.TCP) != 1 || work.Proxy == nil || *work.Proxy != "" || work.ExitNode == nil || *work.ExitNode != "home-exit" {
		t.Fatalf("unexpected saved work profile: %+v", work)
	}

	// Stopped rule is STILL in memory for this session.
	if len(mgr.ListRules()) != 2 {
		t.Fatalf("expected stopped rule retained in session, got %d rules", len(mgr.ListRules()))
	}
	_ = runningRule
}

func TestEventRingOverflowAndSanitization(t *testing.T) {
	ring := NewEventRing(4)
	for i := 1; i <= 10; i++ {
		ring.Record("info", "traffic", "t1", fmt.Sprintf("event-%d\r\ninjected", i))
	}
	snap := ring.Snapshot(EventFilter{})
	if snap.Capacity != 4 || snap.Dropped != 6 || len(snap.Events) != 4 {
		t.Fatalf("unexpected ring snapshot: cap=%d dropped=%d len=%d", snap.Capacity, snap.Dropped, len(snap.Events))
	}
	if snap.Events[0].Seq != 7 || snap.Events[3].Seq != 10 {
		t.Fatalf("unexpected seq range: %d..%d", snap.Events[0].Seq, snap.Events[3].Seq)
	}
	if strings.ContainsAny(snap.Events[0].Message, "\r\n") {
		t.Fatalf("control chars not stripped: %q", snap.Events[0].Message)
	}

	// Long message is truncated to MaxEventMessageBytes.
	ring.Record("error", "error", "t2", strings.Repeat("x", MaxEventMessageBytes*2))
	latest := ring.Snapshot(EventFilter{After: 10})
	if len(latest.Events) != 1 || len(latest.Events[0].Message) > MaxEventMessageBytes {
		t.Fatalf("expected bounded message <= %d bytes, got %+v", MaxEventMessageBytes, latest.Events)
	}

	// Modifying returned slice does not mutate internal ring buffer.
	latest.Events[0].Message = "mutated"
	again := ring.Snapshot(EventFilter{After: 10})
	if again.Events[0].Message == "mutated" {
		t.Fatalf("Snapshot did not return an isolated copy")
	}
}

func TestManagerConcurrentMutationsLiveTrafficAndShutdown(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	defer upstream.Close()

	backend := newFakeBackend()
	mgr := New(Options{
		Hostname:        "race-bridge",
		SaveConfigPath:  cfgPath,
		EventCapacity:   32,
		ShutdownTimeout: 300 * time.Millisecond,
	})
	if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
		t.Fatalf("attach: %v", err)
	}

	baseRule, err := mgr.AddRule(RuleSpec{
		Type:       "http",
		ListenAddr: "127.0.0.1:0",
		Target:     upstream.URL,
	})
	if err != nil {
		t.Fatalf("AddRule base: %v", err)
	}

	var wg sync.WaitGroup
	stopTraffic := make(chan struct{})

	// Background traffic generator against baseRule.
	wg.Add(1)
	go func() {
		defer wg.Done()
		client := &http.Client{Timeout: 500 * time.Millisecond}
		for {
			select {
			case <-stopTraffic:
				return
			default:
				if r, err := mgr.GetRule(baseRule.ID); err == nil && r.BoundAddr != "" {
					if resp, err := client.Get("http://" + r.BoundAddr + "/"); err == nil {
						_, _ = io.ReadAll(resp.Body)
						_ = resp.Body.Close()
					}
				}
			}
		}
	}()

	// Competing concurrent mutations and readers.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				r, err := mgr.AddRule(RuleSpec{
					Type:       "tcp",
					ListenAddr: "127.0.0.1:0",
					Target:     "100.64.0.1:22",
				})
				if err == nil {
					_, _ = mgr.StopRule(r.ID)
					_, _ = mgr.StartRule(r.ID)
					_ = mgr.DeleteRule(r.ID)
				}
				_ = mgr.ListRules()
				_ = mgr.Events(EventFilter{Limit: 10})
				_ = mgr.Status(context.Background())
				if idx == 0 && j == 1 {
					_, _ = mgr.SaveProfile("concurrent-snap")
				}
			}
		}(i)
	}

	// Wait a beat, stop traffic, wait for workers, then shut down cleanly.
	time.Sleep(100 * time.Millisecond)
	close(stopTraffic)
	wg.Wait()

	mgr.Shutdown()

	// Post-shutdown mutations must be rejected cleanly with ErrShuttingDown.
	if _, err := mgr.AddRule(RuleSpec{Type: "tcp", ListenAddr: "127.0.0.1:0", Target: "100.64.0.1:22"}); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("expected ErrShuttingDown after Shutdown, got %v", err)
	}
}

func TestHTTPProfileRoundTripAndEventPrivacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	m := New(Options{SaveConfigPath: path})
	defer m.Shutdown()
	b := newFakeBackend()
	if err := m.AttachNodeAndStartInitial(t.Context(), b, nil, b.status, nil, nil); err != nil {
		t.Fatal(err)
	}
	s := RuleSpec{Type: "http", ListenAddr: "0", Target: "http://peer/private-path?token=secret", PreserveHost: boolPtr(true), RewriteOrigin: boolPtr(false)}
	first, err := m.AddRule(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveProfile("work"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseFlags([]string{"-config", path, "-profile", "work"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.PreserveHost || cfg.RewriteOrigin {
		t.Error("lost HTTP settings on reload")
	}
	s.PreserveHost = boolPtr(false)
	if _, err := m.AddRule(s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveProfile(""); !errors.Is(err, ErrValidation) {
		t.Errorf("inconsistent settings should not overwrite profile: %v", err)
	}
	if _, err := m.StopRule(first.ID); err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Events(EventFilter{}).Events {
		if strings.Contains(e.Message, "private-path") || strings.Contains(e.Message, "secret") {
			t.Error("sensitive URL in lifecycle events")
		}
	}
}
