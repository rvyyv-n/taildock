package forward

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

func TestRewriteLocation(t *testing.T) {
	httpsTarget, _ := url.Parse("https://app.tailxxxx.ts.net")
	httpTarget, _ := url.Parse("http://peer-box:3773")

	tests := []struct {
		name      string
		loc       string
		target    *url.URL
		localHost string
		want      string
		wantChg   bool
	}{
		{
			name:      "same origin https rewritten to localhost",
			loc:       "https://app.tailxxxx.ts.net/dashboard?tab=1#top",
			target:    httpsTarget,
			localHost: "localhost:3774",
			want:      "http://localhost:3774/dashboard?tab=1#top",
			wantChg:   true,
		},
		{
			name:      "same origin with explicit default 443 port",
			loc:       "https://app.tailxxxx.ts.net:443/login",
			target:    httpsTarget,
			localHost: "127.0.0.1:3774",
			want:      "http://127.0.0.1:3774/login",
			wantChg:   true,
		},
		{
			name:      "same origin custom port http",
			loc:       "http://peer-box:3773/items",
			target:    httpTarget,
			localHost: "127.0.0.1:8080",
			want:      "http://127.0.0.1:8080/items",
			wantChg:   true,
		},
		{
			name:      "protocol relative same host rewritten",
			loc:       "//app.tailxxxx.ts.net/callback",
			target:    httpsTarget,
			localHost: "127.0.0.1:3774",
			want:      "http://127.0.0.1:3774/callback",
			wantChg:   true,
		},
		{
			name:      "relative path preserved",
			loc:       "/login?next=%2F",
			target:    httpsTarget,
			localHost: "127.0.0.1:3774",
			want:      "/login?next=%2F",
			wantChg:   false,
		},
		{
			name:      "cross origin preserved",
			loc:       "https://accounts.example.com/oauth",
			target:    httpsTarget,
			localHost: "127.0.0.1:3774",
			want:      "https://accounts.example.com/oauth",
			wantChg:   false,
		},
		{
			name:      "different port on same host preserved",
			loc:       "http://peer-box:9999/other",
			target:    httpTarget,
			localHost: "127.0.0.1:8080",
			want:      "http://peer-box:9999/other",
			wantChg:   false,
		},
		{
			name:      "target with path prefix strips prefix on same-origin redirect",
			loc:       "http://peer-box:3773/app/login",
			target:    mustParseURL("http://peer-box:3773/app"),
			localHost: "127.0.0.1:3774",
			want:      "http://127.0.0.1:3774/login",
			wantChg:   true,
		},
		{
			name:      "target with path prefix strips prefix on relative redirect",
			loc:       "/app/settings",
			target:    mustParseURL("http://peer-box:3773/app"),
			localHost: "127.0.0.1:3774",
			want:      "/settings",
			wantChg:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, chg := RewriteLocation(tc.loc, tc.target, "http", tc.localHost)
			if got != tc.want || chg != tc.wantChg {
				t.Fatalf("RewriteLocation(%q) = (%q, %v), want (%q, %v)", tc.loc, got, chg, tc.want, tc.wantChg)
			}
		})
	}
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

func TestHTTPForwardBlocksDNSRebindingAndCSWSH(t *testing.T) {
	var upstreamHits atomic.Int32
	var lastOrigin atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		lastOrigin.Store(r.Header.Get("Origin"))
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	// Use an explicit default port to also verify CanonicalOrigin omits :80.
	targetURL := mustParseURL(upstream.URL)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ServeHTTP(ctx, &wg, ln, HTTPOptions{
		ListenAddr:    ln.Addr().String(),
		TargetURL:     targetURL,
		Transport:     upstream.Client().Transport,
		RewriteOrigin: true,
		NonLoopback:   false,
		Logf:          func(string, ...any) {},
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	client := &http.Client{}

	t.Run("rejects DNS rebinding non-loopback Host", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/secret", nil)
		req.Host = "evil.com:" + port
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 Forbidden", resp.StatusCode)
		}
		if upstreamHits.Load() != 0 {
			t.Fatalf("upstream should not be dialed on forbidden Host")
		}
	})

	t.Run("rejects cross-site WebSocket/POST from evil.com Origin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/ws", nil)
		req.Header.Set("Origin", "https://evil.com")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 Forbidden", resp.StatusCode)
		}
		if upstreamHits.Load() != 0 {
			t.Fatalf("upstream should not be dialed on forbidden Origin")
		}
	})

	t.Run("forwards other local loopback Origin unchanged without spoofing target", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/api", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := lastOrigin.Load().(string); got != "http://localhost:3000" {
			t.Fatalf("upstream saw Origin = %q, want http://localhost:3000 (unchanged)", got)
		}
	})

	t.Run("CanonicalOrigin strips default ports", func(t *testing.T) {
		if got := CanonicalOrigin(mustParseURL("https://App.Tailxxxx.ts.net:443/path")); got != "https://app.tailxxxx.ts.net" {
			t.Errorf("CanonicalOrigin https:443 = %q, want https://app.tailxxxx.ts.net", got)
		}
		if got := CanonicalOrigin(mustParseURL("http://peer:80/")); got != "http://peer" {
			t.Errorf("CanonicalOrigin http:80 = %q, want http://peer", got)
		}
		if got := CanonicalOrigin(mustParseURL("http://peer:3773/")); got != "http://peer:3773" {
			t.Errorf("CanonicalOrigin http:3773 = %q, want http://peer:3773", got)
		}
	})
}

func TestPipeConnsClosesNonHalfClosableOnSingleSideEOF(t *testing.T) {
	// net.Pipe does not implement CloseWrite; closing one side must cause
	// PipeConns to close the other side and return instead of leaking goroutines.
	clientA, proxyA := net.Pipe()
	proxyB, serverB := net.Pipe()
	defer serverB.Close()

	done := make(chan struct{})
	go func() {
		PipeConns(proxyA, proxyB)
		close(done)
	}()

	// Client closes immediately while serverB remains open and idle.
	_ = clientA.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("PipeConns leaked when non-CloseWrite peer closed one direction")
	}
}

func TestRewriteSetCookies(t *testing.T) {
	hdr := http.Header{}
	hdr.Add("Set-Cookie", "sid=abc123; Domain=app.tailxxxx.ts.net; Path=/; HttpOnly; Secure; SameSite=None")
	hdr.Add("Set-Cookie", "prefs=dark; Domain=.ts.net; Path=/; Max-Age=3600")
	hdr.Add("Set-Cookie", "local=ok; Domain=localhost; Path=/")
	hdr.Add("Set-Cookie", "__Host-csrf=tok; Path=/; Secure; HttpOnly")
	hdr.Add("Set-Cookie", "__Secure-auth=tok2; Domain=app.tailxxxx.ts.net; Path=/; Secure")

	RewriteSetCookies(hdr, "https", "http", "localhost:3774")

	got := hdr.Values("Set-Cookie")
	want := []string{
		"sid=abc123; Path=/; HttpOnly; SameSite=Lax",
		"prefs=dark; Path=/; Max-Age=3600",
		"local=ok; Domain=localhost; Path=/",
		"__Host-csrf=tok; Path=/; Secure; HttpOnly",
		"__Secure-auth=tok2; Path=/; Secure",
	}

	if len(got) != len(want) {
		t.Fatalf("got %d cookies, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cookie[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestServeHTTPForwardAndGracefulShutdown(t *testing.T) {
	var seenOrigin string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenOrigin = r.Header.Get("Origin")
		w.Header().Add("Set-Cookie", "session=xyz; Domain="+r.Host+"; Path=/; HttpOnly; Secure")
		w.Header().Set("Location", "https://"+r.Host+"/welcome?ok=1")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()

	targetURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ServeHTTP(ctx, &wg, ln, HTTPOptions{
		ListenAddr:    ln.Addr().String(),
		TargetURL:     targetURL,
		Transport:     upstream.Client().Transport,
		RewriteOrigin: true,
		Logf:          func(string, ...any) {},
	})

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/start", nil)
	req.Host = "localhost:" + port
	req.Header.Set("Origin", "http://localhost:"+port)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET through forwarder failed: %v", err)
	}
	_ = resp.Body.Close()

	if seenOrigin != targetURL.Scheme+"://"+targetURL.Host {
		t.Errorf("upstream saw Origin = %q, want %q", seenOrigin, targetURL.Scheme+"://"+targetURL.Host)
	}
	wantLoc := "http://localhost:" + port + "/welcome?ok=1"
	if gotLoc := resp.Header.Get("Location"); gotLoc != wantLoc {
		t.Errorf("Location = %q, want %q", gotLoc, wantLoc)
	}
	gotCookie := resp.Header.Get("Set-Cookie")
	if strings.Contains(strings.ToLower(gotCookie), "domain=") || strings.Contains(strings.ToLower(gotCookie), "secure") {
		t.Errorf("expected mismatched Domain and Secure stripped from Set-Cookie, got %q", gotCookie)
	}

	cancel()
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("ServeHTTP did not shut down cleanly")
	}
}

func TestAcceptBackoff(t *testing.T) {
	b := AcceptBackoff{
		Initial: 5 * time.Millisecond,
		Max:     25 * time.Millisecond,
	}
	want := []time.Duration{
		5 * time.Millisecond,
		10 * time.Millisecond,
		20 * time.Millisecond,
		25 * time.Millisecond,
		25 * time.Millisecond,
	}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Fatalf("step %d: Next() = %v, want %v", i, got, w)
		}
	}
	b.Reset()
	if got := b.Next(); got != 5*time.Millisecond {
		t.Fatalf("after Reset: Next() = %v, want 5ms", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b2 := AcceptBackoff{Initial: time.Second, Max: time.Second}
	if ok := b2.Sleep(ctx); ok {
		t.Fatalf("expected Sleep to return false immediately on canceled context")
	}
}

type flakyListener struct {
	net.Listener
	transientLeft atomic.Int32
	acceptCalls   atomic.Int32
}

func (f *flakyListener) Accept() (net.Conn, error) {
	f.acceptCalls.Add(1)
	if f.transientLeft.Add(-1) >= 0 {
		return nil, errors.New("temporary EMFILE")
	}
	return f.Listener.Accept()
}

func TestServeTCPForwardBackoffAndShutdownTeardown(t *testing.T) {
	// Start an upstream echo server that also supports staying open until closed.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	go func() {
		for {
			c, err := upstreamLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local: %v", err)
	}
	flaky := &flakyListener{Listener: rawLn}
	flaky.transientLeft.Store(2)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ServeTCP(ctx, &wg, flaky, TCPOptions{
		ListenAddr:     rawLn.Addr().String(),
		TargetAddr:     upstreamLn.Addr().String(),
		Dialer:         node.DialFunc((&net.Dialer{}).DialContext),
		BackoffInitial: 2 * time.Millisecond,
		BackoffMax:     10 * time.Millisecond,
		Logf:           func(string, ...any) {},
	})

	conn, err := net.DialTimeout("tcp", rawLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp forwarder: %v", err)
	}
	defer conn.Close()

	payload := "ping-over-tcp\n"
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read echoed payload: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("echo = %q, want %q", string(buf), payload)
	}
	if flaky.acceptCalls.Load() < 3 {
		t.Errorf("expected at least 3 Accept calls (2 transient errors + 1 conn), got %d", flaky.acceptCalls.Load())
	}

	// Keep the TCP connection open and trigger shutdown; ServeTCP must close
	// active connections and drain wg cleanly without hanging.
	cancel()
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("ServeTCP hung waiting for active connection teardown")
	}

	// Subsequent read on the client connection must observe EOF/closed error.
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	one := make([]byte, 1)
	if _, err := conn.Read(one); err == nil {
		t.Fatalf("expected active client conn to be closed after shutdown")
	}
}

func TestServeHTTPPreserveHostAndProtections(t *testing.T) {
	var seenHost atomic.Value
	var upstreamHits atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		seenHost.Store(r.Host)
		if r.URL.Path == "/redirect-self" {
			w.Header().Set("Location", "https://"+r.Host+"/after-login")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.URL.Path == "/redirect-other" {
			w.Header().Set("Location", "https://accounts.example.com/auth")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("host=" + r.Host))
	}))
	defer upstream.Close()

	targetURL := mustParseURL(upstream.URL)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	ServeHTTP(ctx, &wg, ln, HTTPOptions{
		ListenAddr:    ln.Addr().String(),
		TargetURL:     targetURL,
		Transport:     upstream.Client().Transport,
		RewriteOrigin: true,
		PreserveHost:  true,
		NonLoopback:   false,
		Logf:          func(string, ...any) {},
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	t.Run("preserves loopback Host header over HTTPS upstream", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/dpop", nil)
		req.Host = "localhost:" + port
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		wantHost := "localhost:" + port
		if got := seenHost.Load().(string); got != wantHost {
			t.Fatalf("upstream saw Host = %q, want %q", got, wantHost)
		}
		if string(body) != "host="+wantHost {
			t.Fatalf("body = %q, want %q", string(body), "host="+wantHost)
		}
	})

	t.Run("rewrites HTTPS self-redirect built from preserved Host back to http", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/redirect-self", nil)
		req.Host = "localhost:" + port
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		wantLoc := "http://localhost:" + port + "/after-login"
		if got := resp.Header.Get("Location"); got != wantLoc {
			t.Fatalf("Location = %q, want %q", got, wantLoc)
		}
	})

	t.Run("leaves cross-origin redirect intact with preserve-host", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/redirect-other", nil)
		req.Host = "localhost:" + port
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Location"); got != "https://accounts.example.com/auth" {
			t.Fatalf("Location = %q, want cross-origin URL intact", got)
		}
	})

	t.Run("keeps DNS-rebinding Host and Origin rejections active", func(t *testing.T) {
		before := upstreamHits.Load()

		reqHost, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/secret", nil)
		reqHost.Host = "evil.com:" + port
		respHost, err := client.Do(reqHost)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = respHost.Body.Close()
		if respHost.StatusCode != http.StatusForbidden {
			t.Fatalf("non-loopback Host status = %d, want 403", respHost.StatusCode)
		}

		reqOrigin, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/ws", nil)
		reqOrigin.Host = "localhost:" + port
		reqOrigin.Header.Set("Origin", "https://evil.com")
		respOrigin, err := client.Do(reqOrigin)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = respOrigin.Body.Close()
		if respOrigin.StatusCode != http.StatusForbidden {
			t.Fatalf("non-loopback Origin status = %d, want 403", respOrigin.StatusCode)
		}

		if upstreamHits.Load() != before {
			t.Fatalf("upstream should not have been hit for forbidden Host/Origin")
		}
	})
}

func makeSelfSignedTLSCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestServeExposeTCPAndTLSAndShutdown(t *testing.T) {
	// Local service exposed to tailnet peers.
	var localDials atomic.Int32
	localSvc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local service: %v", err)
	}
	defer localSvc.Close()

	go func() {
		for {
			c, err := localSvc.Accept()
			if err != nil {
				return
			}
			localDials.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	t.Run("plain TCP expose forwards and tears down cleanly", func(t *testing.T) {
		tailnetLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tailnet mock: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		ServeExpose(ctx, &wg, tailnetLn, ExposeOptions{
			ListenAddr: ":8080",
			TargetAddr: localSvc.Addr().String(),
			Logf:       func(string, ...any) {},
		})

		conn, err := net.DialTimeout("tcp", tailnetLn.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial expose: %v", err)
		}
		defer conn.Close()

		msg := "hello-expose-tcp\n"
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatalf("write: %v", err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("read echo: %v", err)
		}
		if string(buf) != msg {
			t.Fatalf("echo = %q, want %q", string(buf), msg)
		}

		cancel()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("ServeExpose TCP hung on shutdown")
		}
	})

	t.Run("TLS expose terminates TLS, skips local dial on bad handshake, and tears down cleanly", func(t *testing.T) {
		cert := makeSelfSignedTLSCert(t)
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen raw: %v", err)
		}
		tlsLn := tls.NewListener(rawLn, &tls.Config{Certificates: []tls.Certificate{cert}})

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		ServeExpose(ctx, &wg, tlsLn, ExposeOptions{
			ListenAddr:       ":443",
			TargetAddr:       localSvc.Addr().String(),
			HandshakeTimeout: time.Second,
			Logf:             func(string, ...any) {},
		})

		// Non-TLS garbage must fail handshake without dialing the local service.
		dialsBefore := localDials.Load()
		badConn, err := net.DialTimeout("tcp", rawLn.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial bad tls: %v", err)
		}
		_, _ = badConn.Write([]byte("NOT-TLS-CLIENT-HELLO\r\n"))
		_ = badConn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.ReadAll(badConn)
		_ = badConn.Close()
		if localDials.Load() != dialsBefore {
			t.Fatalf("failed TLS handshake should not dial local service")
		}

		// Valid TLS client exchanges data through the TLS listener.
		tlsConn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", rawLn.Addr().String(), &tls.Config{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Fatalf("tls dial: %v", err)
		}
		defer tlsConn.Close()

		msg := "hello-expose-tls\n"
		if _, err := tlsConn.Write([]byte(msg)); err != nil {
			t.Fatalf("tls write: %v", err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(tlsConn, buf); err != nil {
			t.Fatalf("tls read echo: %v", err)
		}
		if string(buf) != msg {
			t.Fatalf("tls echo = %q, want %q", string(buf), msg)
		}

		// Keep TLS tunnel open and cancel ctx to verify tracked shutdown.
		cancel()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("ServeExpose TLS hung on shutdown")
		}
	})
}
