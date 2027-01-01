package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

func TestStripHopByHopHeaders(t *testing.T) {
	t.Run("strips standard and connection-nominated headers", func(t *testing.T) {
		h := http.Header{}
		h.Add("Connection", "keep-alive, X-Custom-Hop, x-another")
		h.Set("Keep-Alive", "timeout=5")
		h.Set("Proxy-Connection", "keep-alive")
		h.Set("Proxy-Authorization", "Basic secret")
		h.Set("Proxy-Authenticate", "Basic")
		h.Set("Te", "trailers")
		h.Set("Trailer", "X-Checksum")
		h.Set("Transfer-Encoding", "chunked")
		h.Set("Upgrade", "websocket")
		h.Set("X-Custom-Hop", "drop-me")
		h.Set("X-Another", "drop-me-too")
		h.Set("X-End-To-End", "keep-me")

		StripHopByHopHeaders(h, false)

		for _, removed := range []string{
			"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization",
			"Proxy-Authenticate", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
			"X-Custom-Hop", "X-Another",
		} {
			if v := h.Get(removed); v != "" {
				t.Errorf("expected header %q to be stripped, got %q", removed, v)
			}
		}
		if got := h.Get("X-End-To-End"); got != "keep-me" {
			t.Errorf("X-End-To-End = %q, want keep-me", got)
		}
	})

	t.Run("preserves Upgrade and normalizes Connection when requested", func(t *testing.T) {
		h := http.Header{}
		h.Add("Connection", "Upgrade, Keep-Alive, X-Strip-Me")
		h.Set("Upgrade", "websocket")
		h.Set("Keep-Alive", "timeout=5")
		h.Set("Proxy-Connection", "keep-alive")
		h.Set("X-Strip-Me", "secret")
		h.Set("Sec-WebSocket-Key", "abc")

		StripHopByHopHeaders(h, true)

		if got := h.Get("Connection"); got != "Upgrade" {
			t.Errorf("Connection = %q, want Upgrade", got)
		}
		if got := h.Get("Upgrade"); got != "websocket" {
			t.Errorf("Upgrade = %q, want websocket", got)
		}
		if got := h.Get("Sec-WebSocket-Key"); got != "abc" {
			t.Errorf("Sec-WebSocket-Key = %q, want abc", got)
		}
		for _, removed := range []string{"Keep-Alive", "Proxy-Connection", "X-Strip-Me"} {
			if v := h.Get(removed); v != "" {
				t.Errorf("expected %q to be stripped, got %q", removed, v)
			}
		}
	})
}

func TestPlainHTTPProxyStripsHopByHopHeaders(t *testing.T) {
	var seenReqHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenReqHeaders = r.Header.Clone()
		w.Header().Set("Connection", "X-Resp-Hop")
		w.Header().Set("X-Resp-Hop", "should-not-reach-client")
		w.Header().Set("X-App-Header", "ok")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello-proxy"))
	}))
	defer upstream.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dialer := node.DialFunc((&net.Dialer{}).DialContext)
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	Serve(ctx, &wg, ln, Options{
		ListenAddr:           ln.Addr().String(),
		Dialer:               dialer,
		Transport:            tr,
		AllowLoopbackTargets: true,
		Logf:                 func(string, ...any) {},
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}

	req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/test", nil)
	req.Header.Set("Connection", "X-Req-Hop")
	req.Header.Set("X-Req-Hop", "secret-hop")
	req.Header.Set("Proxy-Authorization", "Basic topsecret")
	req.Header.Set("X-Keep", "yes")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(body) != "hello-proxy" {
		t.Fatalf("got status=%d body=%q, want 200/hello-proxy", resp.StatusCode, string(body))
	}
	if seenReqHeaders.Get("X-Req-Hop") != "" {
		t.Errorf("upstream received Connection-nominated X-Req-Hop: %q", seenReqHeaders.Get("X-Req-Hop"))
	}
	if seenReqHeaders.Get("Proxy-Authorization") != "" {
		t.Errorf("upstream received Proxy-Authorization: %q", seenReqHeaders.Get("Proxy-Authorization"))
	}
	if seenReqHeaders.Get("X-Keep") != "yes" {
		t.Errorf("upstream missing X-Keep header")
	}
	if resp.Header.Get("X-Resp-Hop") != "" {
		t.Errorf("client received Connection-nominated X-Resp-Hop: %q", resp.Header.Get("X-Resp-Hop"))
	}
	if resp.Header.Get("X-App-Header") != "ok" {
		t.Errorf("client missing X-App-Header")
	}
}

func TestPlainHTTPProxyUpgrade101(t *testing.T) {
	// Raw TCP upstream that accepts an HTTP 101 Upgrade and echoes post-upgrade bytes.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	seenStripHeader := make(chan string, 1)
	go func() {
		conn, err := upstreamLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		seenStripHeader <- req.Header.Get("X-Req-Strip")
		if !IsUpgradeHeader(req.Header) {
			_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n"))
			return
		}
		_, _ = conn.Write([]byte(
			"HTTP/1.1 101 Switching Protocols\r\n" +
				"Connection: Upgrade, X-Resp-Strip\r\n" +
				"Upgrade: echo-proto\r\n" +
				"X-Resp-Strip: drop-me\r\n" +
				"X-Proto-Ack: ok\r\n\r\n",
		))
		_, _ = io.Copy(conn, br)
	}()

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dialer := node.DialFunc((&net.Dialer{}).DialContext)
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	Serve(ctx, &wg, proxyLn, Options{
		ListenAddr:           proxyLn.Addr().String(),
		Dialer:               dialer,
		Transport:            tr,
		AllowLoopbackTargets: true,
		Logf:                 func(string, ...any) {},
	})

	clientConn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer clientConn.Close()

	rawReq := "GET http://" + upstreamLn.Addr().String() + "/stream HTTP/1.1\r\n" +
		"Host: " + upstreamLn.Addr().String() + "\r\n" +
		"Connection: Upgrade, X-Req-Strip\r\n" +
		"Upgrade: echo-proto\r\n" +
		"X-Req-Strip: secret\r\n" +
		"Proxy-Connection: keep-alive\r\n\r\n"
	if _, err := clientConn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}

	br := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read 101 response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if resp.Header.Get("Upgrade") != "echo-proto" || !strings.EqualFold(resp.Header.Get("Connection"), "Upgrade") {
		t.Errorf("unexpected upgrade response headers: %+v", resp.Header)
	}
	if resp.Header.Get("X-Resp-Strip") != "" {
		t.Errorf("expected X-Resp-Strip to be stripped from 101 response, got %q", resp.Header.Get("X-Resp-Strip"))
	}
	if resp.Header.Get("X-Proto-Ack") != "ok" {
		t.Errorf("missing X-Proto-Ack header")
	}
	if got := <-seenStripHeader; got != "" {
		t.Errorf("upstream saw X-Req-Strip = %q, want empty", got)
	}

	// Verify bidirectional streaming over the upgraded connection.
	msg := "hello-upgraded-stream\n"
	if _, err := clientConn.Write([]byte(msg)); err != nil {
		t.Fatalf("write upgraded payload: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read upgraded echo: %v", err)
	}
	if line != msg {
		t.Fatalf("upgraded echo = %q, want %q", line, msg)
	}

	// Verify shutdown tears down active 101 upgraded tunnel cleanly.
	cancel()
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("proxy.Serve hung with active 101 upgraded tunnel")
	}
}

func TestConnectTunnelAndShutdownTeardown(t *testing.T) {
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

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dialer := node.DialFunc((&net.Dialer{}).DialContext)
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	Serve(ctx, &wg, proxyLn, Options{
		ListenAddr:           proxyLn.Addr().String(),
		Dialer:               dialer,
		Transport:            tr,
		AllowLoopbackTargets: true,
		Logf:                 func(string, ...any) {},
	})

	conn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	// Pipeline initial tunnel payload right after CONNECT headers to test buffered byte draining.
	connectReq := "CONNECT " + upstreamLn.Addr().String() + " HTTP/1.1\r\nHost: " + upstreamLn.Addr().String() + "\r\n\r\npipelined-data\n"
	if _, err := conn.Write([]byte(connectReq)); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200 Connection Established") {
		t.Fatalf("CONNECT status = %q (err=%v), want 200 Connection Established", statusLine, err)
	}
	// Consume blank line ending CONNECT response headers.
	if blank, err := br.ReadString('\n'); err != nil || blank != "\r\n" {
		t.Fatalf("expected blank header terminator, got %q (err=%v)", blank, err)
	}

	echo, err := br.ReadString('\n')
	if err != nil || echo != "pipelined-data\n" {
		t.Fatalf("tunnel echo = %q (err=%v), want pipelined-data\\n", echo, err)
	}

	// Keep the CONNECT tunnel open and cancel ctx; proxy.Serve must close the
	// hijacked tunnel and drain wg cleanly.
	cancel()
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("proxy.Serve hung with active CONNECT tunnel")
	}

	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	one := make([]byte, 1)
	if _, err := conn.Read(one); err == nil {
		t.Fatalf("expected CONNECT client conn to close after shutdown")
	}
}

func TestPlainHTTPProxyStreamsImmediatelyAndForwardsTrailers(t *testing.T) {
	releaseSecondChunk := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Trailer", "X-Stream-Digest")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_, _ = w.Write([]byte("data: first\n\n"))
		_ = rc.Flush()
		<-releaseSecondChunk
		_, _ = w.Write([]byte("data: second\n\n"))
		w.Header().Set("X-Stream-Digest", "sha256-ok")
	}))
	defer upstream.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dialer := node.DialFunc((&net.Dialer{}).DialContext)
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	Serve(ctx, &wg, ln, Options{
		ListenAddr:           ln.Addr().String(),
		Dialer:               dialer,
		Transport:            tr,
		AllowLoopbackTargets: true,
		Logf:                 func(string, ...any) {},
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}

	resp, err := client.Get(upstream.URL + "/events")
	if err != nil {
		t.Fatalf("GET stream failed: %v", err)
	}
	defer resp.Body.Close()

	br := bufio.NewReader(resp.Body)
	firstLineCh := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		firstLineCh <- line
	}()

	// First chunk must arrive BEFORE upstream finishes sending (proves streaming flush).
	select {
	case line := <-firstLineCh:
		if line != "data: first\n" {
			t.Fatalf("first chunk = %q, want data: first\\n", line)
		}
	case <-time.After(2 * time.Second):
		close(releaseSecondChunk)
		t.Fatalf("streaming response stalled instead of flushing first chunk")
	}

	close(releaseSecondChunk)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if !strings.Contains(string(rest), "data: second\n") {
		t.Fatalf("missing second chunk in %q", string(rest))
	}
	if got := resp.Trailer.Get("X-Stream-Digest"); got != "sha256-ok" {
		t.Fatalf("Trailer X-Stream-Digest = %q, want sha256-ok", got)
	}
}

func TestProxyBlocksSelfLoopAndLoopbackByDefault(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dialer := node.DialFunc((&net.Dialer{}).DialContext)
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	Serve(ctx, &wg, ln, Options{
		ListenAddr: ln.Addr().String(),
		Dialer:     dialer,
		Transport:  tr,
		Logf:       func(string, ...any) {},
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	proxyURL, _ := url.Parse("http://" + ln.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}
	defer client.CloseIdleConnections()

	// Targeting the proxy itself must be rejected with 403.
	resp, err := client.Get("http://" + ln.Addr().String() + "/loop")
	if err != nil {
		t.Fatalf("self-loop request error: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("self-loop status = %d, want 403", resp.StatusCode)
	}

	// Targeting another host loopback port must also be rejected by default.
	resp2, err := client.Get("http://127.0.0.1:1/")
	if err != nil {
		t.Fatalf("loopback request error: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("loopback target status = %d, want 403", resp2.StatusCode)
	}
}
