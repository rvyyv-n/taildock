package forward

import (
	"context"
	"errors"
	"io"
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
