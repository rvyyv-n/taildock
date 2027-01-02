package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"

	"github.com/rvyyv-n/taildock/internal/manager"
)

type stubBackend struct {
	status *ipnstate.Status
	prefs  *ipn.Prefs
}

func newStubBackend() *stubBackend {
	kExit := key.NewNode().Public()
	return &stubBackend{
		status: &ipnstate.Status{
			BackendState: "Running",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.50")},
			CurrentTailnet: &ipnstate.TailnetStatus{
				Name:           "example.org",
				MagicDNSSuffix: "tail5555.ts.net",
			},
			Self: &ipnstate.PeerStatus{
				ID:           tailcfg.StableNodeID("nSelf"),
				HostName:     "ui-bridge",
				DNSName:      "ui-bridge.tail5555.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.50")},
				Online:       true,
				OS:           "linux",
			},
			Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				kExit: {
					ID:             tailcfg.StableNodeID("nExit1"),
					HostName:       "exit-peer",
					DNSName:        "exit-peer.tail5555.ts.net.",
					TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.1")},
					OS:             "linux",
					Online:         true,
					Active:         true,
					CurAddr:        "203.0.113.9:41641",
					ExitNodeOption: true,
				},
			},
		},
		prefs: &ipn.Prefs{},
	}
}

func (b *stubBackend) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}
func (b *stubBackend) Listen(network, addr string) (net.Listener, error) {
	return net.Listen("tcp", "127.0.0.1:0")
}
func (b *stubBackend) ListenTLS(network, addr string) (net.Listener, error) {
	return net.Listen("tcp", "127.0.0.1:0")
}
func (b *stubBackend) Status(context.Context) (*ipnstate.Status, error) { return b.status, nil }
func (b *stubBackend) GetPrefs(context.Context) (*ipn.Prefs, error) {
	cp := *b.prefs
	return &cp, nil
}
func (b *stubBackend) EditPrefs(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
	if mp.ExitNodeIDSet {
		b.prefs.ExitNodeID = mp.ExitNodeID
	}
	if mp.ExitNodeIPSet {
		b.prefs.ExitNodeIP = mp.ExitNodeIP
	}
	if mp.AutoExitNodeSet {
		b.prefs.AutoExitNode = mp.AutoExitNode
	}
	return b.GetPrefs(context.Background())
}
func (b *stubBackend) Ping(_ context.Context, ip netip.Addr, _ tailcfg.PingType) (*ipnstate.PingResult, error) {
	return &ipnstate.PingResult{
		IP:             ip.String(),
		NodeIP:         ip.String(),
		NodeName:       "exit-peer.tail5555.ts.net.",
		LatencySeconds: 0.008,
		Endpoint:       "203.0.113.9:41641",
	}, nil
}

func TestSecurityGuardsHostOriginTokenHeadersAndBounds(t *testing.T) {
	mgr := manager.New(manager.Options{Hostname: "sec-test"})
	defer mgr.Shutdown()

	staticFS := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>taildock</title>")},
		"app.js":     {Data: []byte("console.log('ok');")},
	}

	srv, err := NewServer(Options{
		Manager:    mgr,
		ListenAddr: "127.0.0.1:8282",
		StaticFS:   staticFS,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// DashboardURL delivers token ONLY in fragment, never query string.
	dashURL := srv.DashboardURL()
	if !strings.HasPrefix(dashURL, "http://127.0.0.1:8282/#token=") || strings.Contains(dashURL, "?") {
		t.Fatalf("unexpected DashboardURL format: %q", dashURL)
	}
	if len(srv.Token()) < 40 {
		t.Fatalf("expected high-entropy token, got len=%d", len(srv.Token()))
	}

	// Rejects non-127.0.0.1 or port-0 ListenAddr at construction time.
	for _, bad := range []string{"localhost:8282", "0.0.0.0:8282", "[::1]:8282", "127.0.0.1:0", "127.0.0.2:8282"} {
		if _, err := NewServer(Options{Manager: mgr, ListenAddr: bad}); err == nil {
			t.Fatalf("expected NewServer to reject ListenAddr %q", bad)
		}
	}

	doReq := func(method, target, host string, origins []string, auths []string, contentType string, body string) *httptest.ResponseRecorder {
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, bodyReader)
		req.Host = host
		for _, o := range origins {
			req.Header.Add("Origin", o)
		}
		for _, a := range auths {
			req.Header.Add("Authorization", a)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	validAuth := []string{"Bearer " + srv.Token()}
	validOrigin := []string{"http://127.0.0.1:8282"}

	t.Run("exact Host required on all routes", func(t *testing.T) {
		badHosts := []string{
			"",
			"127.0.0.1",
			"127.0.0.1:8283",
			"localhost:8282",
			"[::1]:8282",
			"evil.com",
			"127.0.0.1:8282.evil.com",
		}
		for _, bh := range badHosts {
			for _, route := range []string{"/", "/api/v1/status", "/api/v1/tunnels"} {
				rec := doReq(http.MethodGet, route, bh, nil, validAuth, "", "")
				if rec.Code != http.StatusForbidden {
					t.Errorf("route %s Host %q: got %d, want 403", route, bh, rec.Code)
				}
			}
		}
	})

	t.Run("strict Origin guard on all routes and no CORS", func(t *testing.T) {
		badOrigins := [][]string{
			{"https://evil.com"},
			{"http://evil.com"},
			{"null"},
			{""},
			{"https://127.0.0.1:8282"},
			{"http://localhost:8282"},
			{"http://127.0.0.1:8282/"},
			{"http://127.0.0.1:8282", "http://127.0.0.1:8282"}, // duplicate/ambiguous
		}
		for _, bo := range badOrigins {
			for _, route := range []string{"/", "/api/v1/status", "/api/v1/tunnels"} {
				rec := doReq(http.MethodGet, route, "127.0.0.1:8282", bo, validAuth, "", "")
				if rec.Code != http.StatusForbidden {
					t.Errorf("route %s Origin %v: got %d, want 403", route, bo, rec.Code)
				}
				if rec.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Errorf("unexpected CORS header on response")
				}
			}
		}

		// Valid exact Origin succeeds and still emits zero CORS headers.
		rec := doReq(http.MethodGet, "/api/v1/status", "127.0.0.1:8282", validOrigin, validAuth, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("valid origin status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("CORS header must never be set")
		}

		// OPTIONS preflight rejected.
		optRec := doReq(http.MethodOptions, "/api/v1/status", "127.0.0.1:8282", validOrigin, validAuth, "", "")
		if optRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("OPTIONS status = %d, want 405", optRec.Code)
		}
	})

	t.Run("Bearer token required on every API call even without Origin, never via query or cookie", func(t *testing.T) {
		badAuths := [][]string{
			nil,
			{"Bearer "},
			{"Bearer wrong-token"},
			{"Basic " + srv.Token()},
			{"Bearer " + srv.Token(), "Bearer " + srv.Token()}, // duplicate
		}
		for _, ba := range badAuths {
			rec := doReq(http.MethodGet, "/api/v1/status", "127.0.0.1:8282", nil, ba, "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("auth %v: got %d, want 401", ba, rec.Code)
			}
		}

		// Query string token and cookie token MUST NOT authenticate.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status?token="+srv.Token(), nil)
		req.Host = "127.0.0.1:8282"
		req.AddCookie(&http.Cookie{Name: "token", Value: srv.Token()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("query/cookie token unexpectedly accepted: %d", rec.Code)
		}

		// No unauthenticated token endpoint exists.
		for _, path := range []string{"/token", "/api/token", "/api/v1/token"} {
			r := doReq(http.MethodGet, path, "127.0.0.1:8282", nil, nil, "", "")
			if r.Code == http.StatusOK || strings.Contains(r.Body.String(), srv.Token()) {
				t.Fatalf("unexpected response on %s: %d %q", path, r.Code, r.Body.String())
			}
		}

		// Non-canonical path bypass attempts cannot bypass Bearer auth.
		for _, sneaky := range []string{"//api/v1/status", "/foo/../api/v1/status"} {
			r := doReq(http.MethodGet, sneaky, "127.0.0.1:8282", nil, nil, "", "")
			if r.Code != http.StatusUnauthorized {
				t.Fatalf("path %q bypassed auth with status %d", sneaky, r.Code)
			}
		}
	})

	t.Run("strict HTTP methods, bounded JSON body, and strict Content-Type", func(t *testing.T) {
		// Wrong verb on status.
		rec := doReq(http.MethodPost, "/api/v1/status", "127.0.0.1:8282", nil, validAuth, "application/json", "{}")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("wrong verb got %d Allow=%q, want 405 GET", rec.Code, rec.Header().Get("Allow"))
		}

		// Body exceeding MaxRequestBodyBytes rejected with 413.
		oversized := `{"type":"tcp","listen_addr":"127.0.0.1:0","target":"` + strings.Repeat("a", MaxRequestBodyBytes+100) + `"}`
		rec = doReq(http.MethodPost, "/api/v1/tunnels", "127.0.0.1:8282", nil, validAuth, "application/json", oversized)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized body got %d, want 413", rec.Code)
		}

		// Non-JSON Content-Type rejected with 415.
		rec = doReq(http.MethodPost, "/api/v1/tunnels", "127.0.0.1:8282", nil, validAuth, "text/plain", `{"type":"tcp"}`)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("text/plain got %d, want 415", rec.Code)
		}

		// Unknown JSON field (e.g. browser attempting to pass a filesystem path to save) rejected with 400.
		rec = doReq(http.MethodPost, "/api/v1/profiles/save", "127.0.0.1:8282", nil, validAuth, "application/json", `{"profile":"p","path":"/etc/evil"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unknown field 'path' got %d, want 400", rec.Code)
		}

		// Trailing JSON tokens rejected with 400.
		rec = doReq(http.MethodPut, "/api/v1/exit-node", "127.0.0.1:8282", nil, validAuth, "application/json", `{"target":""}{"extra":1}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("trailing JSON got %d, want 400", rec.Code)
		}
	})

	t.Run("static assets and API responses enforce restrictive CSP, no framing, no caching, no referrer", func(t *testing.T) {
		staticRec := doReq(http.MethodGet, "/", "127.0.0.1:8282", nil, nil, "", "")
		if staticRec.Code != http.StatusOK {
			t.Fatalf("static GET / = %d, want 200", staticRec.Code)
		}
		for hdr, want := range map[string]string{
			"X-Frame-Options":        "DENY",
			"X-Content-Type-Options": "nosniff",
			"Cache-Control":          "no-store",
			"Referrer-Policy":        "no-referrer",
		} {
			if got := staticRec.Header().Get(hdr); got != want {
				t.Errorf("static %s = %q, want %q", hdr, got, want)
			}
		}
		csp := staticRec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("unexpected static CSP: %q", csp)
		}

		// POST to static root rejected with 405.
		postStatic := doReq(http.MethodPost, "/", "127.0.0.1:8282", validOrigin, nil, "application/json", "{}")
		if postStatic.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST / got %d, want 405", postStatic.Code)
		}

		apiRec := doReq(http.MethodGet, "/api/v1/status", "127.0.0.1:8282", nil, validAuth, "", "")
		if apiRec.Header().Get("Content-Security-Policy") != apiCSP {
			t.Errorf("unexpected API CSP: %q", apiRec.Header().Get("Content-Security-Policy"))
		}
	})
}

func TestEndToEndControlAPILifecycleOverEphemeralLoopback(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "taildock", "config.json")

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	boundAddr := ln.Addr().String()

	mgr := manager.New(manager.Options{
		Hostname:        "ui-bridge",
		SaveConfigPath:  cfgPath,
		UIListenAddr:    boundAddr,
		ShutdownTimeout: 300 * time.Millisecond,
	})
	defer mgr.Shutdown()

	srv, err := NewServer(Options{
		Manager:         mgr,
		ListenAddr:      boundAddr,
		ShutdownTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewServer: %v", err)
	}

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	defer func() {
		_ = srv.Shutdown(context.Background())
		<-serveDone
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	callAPI := func(method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, "http://"+boundAddr+path, r)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+srv.Token())
		req.Header.Set("Origin", "http://"+boundAddr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, data
	}

	// Phase 1: Login state before srv.Up completes.
	authLink := "https://login.tailscale.com/a/ephemeral-test"
	mgr.SetAuthURL(authLink)

	resp, data := callAPI(http.MethodGet, "/api/v1/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status during login = %d %s", resp.StatusCode, data)
	}
	var st manager.StatusSnapshot
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.State != "needs_login" || st.Ready || st.AuthURL != authLink || !st.Profile.CanSave {
		t.Fatalf("unexpected login status: %+v", st)
	}

	// Mutations blocked with 503 before ready.
	resp, _ = callAPI(http.MethodPost, "/api/v1/tunnels", map[string]any{"type": "tcp", "listen_addr": "127.0.0.1:0", "target": "100.64.0.1:22"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("POST /tunnels before ready = %d, want 503", resp.StatusCode)
	}
	resp, _ = callAPI(http.MethodGet, "/api/v1/peers", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /peers before ready = %d, want 503", resp.StatusCode)
	}

	// Phase 2: Node comes up -> switches to live node data.
	backend := newStubBackend()
	if err := mgr.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, nil, nil); err != nil {
		t.Fatalf("AttachNodeAndStartInitial: %v", err)
	}

	resp, data = callAPI(http.MethodGet, "/api/v1/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status after ready = %d %s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), authLink) {
		t.Fatalf("auth_url was not cleared from live status JSON: %s", data)
	}
	var liveSt manager.StatusSnapshot
	if err := json.Unmarshal(data, &liveSt); err != nil {
		t.Fatalf("unmarshal live status: %v", err)
	}
	if liveSt.State != "running" || !liveSt.Ready || liveSt.AuthURL != "" || liveSt.Self == nil || liveSt.Self.DNSName != "ui-bridge.tail5555.ts.net" {
		t.Fatalf("unexpected live status: %+v", liveSt)
	}

	// Peers + Ping + Exit-node selection.
	resp, data = callAPI(http.MethodGet, "/api/v1/peers", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"exit_node_option":true`) {
		t.Fatalf("GET /peers = %d %s", resp.StatusCode, data)
	}
	resp, data = callAPI(http.MethodPost, "/api/v1/peers/ping", map[string]any{"target": "exit-peer"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"direct":true`) {
		t.Fatalf("POST /peers/ping = %d %s", resp.StatusCode, data)
	}
	resp, data = callAPI(http.MethodPut, "/api/v1/exit-node", map[string]any{"target": "exit-peer"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"peer_ip":"100.64.0.1"`) {
		t.Fatalf("PUT /exit-node = %d %s", resp.StatusCode, data)
	}

	// Create authenticated proxy rule -> password NEVER returned in JSON response!
	resp, data = callAPI(http.MethodPost, "/api/v1/tunnels", map[string]any{
		"type":        "proxy",
		"listen_addr": "127.0.0.1:0",
		"proxy_user":  "bob",
		"proxy_pass":  "very-secret-token-value",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /tunnels proxy = %d %s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), "very-secret-token-value") || strings.Contains(string(data), "proxy_pass") {
		t.Fatalf("proxy password leaked in response: %s", data)
	}
	var proxySnap manager.RuleSnapshot
	if err := json.Unmarshal(data, &proxySnap); err != nil {
		t.Fatalf("unmarshal proxy rule: %v", err)
	}

	// Stop & Start via API endpoints (with empty body).
	resp, _ = callAPI(http.MethodPost, "/api/v1/tunnels/"+proxySnap.ID+"/stop", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /stop = %d", resp.StatusCode)
	}
	resp, _ = callAPI(http.MethodPost, "/api/v1/tunnels/"+proxySnap.ID+"/start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /start = %d", resp.StatusCode)
	}

	// Save as new named profile on fresh default config path.
	resp, data = callAPI(http.MethodPost, "/api/v1/profiles/save", map[string]any{"profile": "fresh-profile"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /profiles/save = %d %s", resp.StatusCode, data)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected fresh config.json created at %s: %v", cfgPath, err)
	}

	// List profiles reports fresh-profile without leaking password.
	resp, data = callAPI(http.MethodGet, "/api/v1/profiles", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"fresh-profile"`) || strings.Contains(string(data), "very-secret-token-value") {
		t.Fatalf("GET /profiles = %d %s", resp.StatusCode, data)
	}

	// Events endpoint works and never contains authURL or bearer token or proxy password.
	resp, data = callAPI(http.MethodGet, "/api/v1/events?limit=50", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events = %d %s", resp.StatusCode, data)
	}
	evText := string(data)
	for _, secret := range []string{authLink, srv.Token(), "very-secret-token-value"} {
		if strings.Contains(evText, secret) {
			t.Fatalf("secret %q leaked in /events: %s", secret, evText)
		}
	}
}
