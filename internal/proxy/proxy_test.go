package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func startEchoServer(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln
}

func buildSOCKS5Request(cmd byte, host string, port uint16) []byte {
	pkt := []byte{5, cmd, 0}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			pkt = append(pkt, 1)
			pkt = append(pkt, ip4...)
		} else {
			pkt = append(pkt, 4)
			pkt = append(pkt, ip.To16()...)
		}
	} else {
		pkt = append(pkt, 3, byte(len(host)))
		pkt = append(pkt, []byte(host)...)
	}
	pkt = binary.BigEndian.AppendUint16(pkt, port)
	return pkt
}

func readSOCKS5Reply(t *testing.T, r io.Reader) byte {
	t.Helper()
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(r, hdr); err != nil {
		t.Fatalf("read socks5 reply header: %v", err)
	}
	if hdr[0] != 5 {
		t.Fatalf("socks5 reply version = %d, want 5", hdr[0])
	}
	switch hdr[3] {
	case 1:
		_, err := io.ReadFull(r, make([]byte, 4+2))
		if err != nil {
			t.Fatalf("read socks5 ipv4 bind addr: %v", err)
		}
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			t.Fatalf("read socks5 domain len: %v", err)
		}
		if _, err := io.ReadFull(r, make([]byte, int(l[0])+2)); err != nil {
			t.Fatalf("read socks5 domain bind addr: %v", err)
		}
	case 4:
		if _, err := io.ReadFull(r, make([]byte, 16+2)); err != nil {
			t.Fatalf("read socks5 ipv6 bind addr: %v", err)
		}
	default:
		t.Fatalf("unexpected socks5 reply atyp %d", hdr[3])
	}
	return hdr[1]
}

func dialSOCKS5NoAuth(t *testing.T, proxyAddr, targetHost string, targetPort uint16) (net.Conn, byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		_ = conn.Close()
		t.Fatalf("write socks5 greeting: %v", err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read socks5 greeting reply: %v", err)
	}
	if resp[0] != 5 || resp[1] != 0 {
		_ = conn.Close()
		t.Fatalf("socks5 method reply = %v, want [5 0]", resp)
	}
	if _, err := conn.Write(buildSOCKS5Request(1, targetHost, targetPort)); err != nil {
		_ = conn.Close()
		t.Fatalf("write socks5 connect: %v", err)
	}
	return conn, readSOCKS5Reply(t, conn)
}

func dialSOCKS5WithAuth(t *testing.T, proxyAddr, user, pass string, cmd byte, targetHost string, targetPort uint16) (net.Conn, byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	if _, err := conn.Write([]byte{5, 2, 0, 2}); err != nil {
		_ = conn.Close()
		t.Fatalf("write socks5 greeting: %v", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read socks5 method reply: %v", err)
	}
	if methodResp[0] != 5 || methodResp[1] != 2 {
		_ = conn.Close()
		t.Fatalf("socks5 method reply = %v, want [5 2]", methodResp)
	}
	authPkt := []byte{1, byte(len(user))}
	authPkt = append(authPkt, []byte(user)...)
	authPkt = append(authPkt, byte(len(pass)))
	authPkt = append(authPkt, []byte(pass)...)
	if _, err := conn.Write(authPkt); err != nil {
		_ = conn.Close()
		t.Fatalf("write socks5 auth: %v", err)
	}
	var authResp [2]byte
	if _, err := io.ReadFull(conn, authResp[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read socks5 auth reply: %v", err)
	}
	if authResp[0] != 1 || authResp[1] != 0 {
		_ = conn.Close()
		t.Fatalf("socks5 auth reply = %v, want [1 0]", authResp)
	}
	if _, err := conn.Write(buildSOCKS5Request(cmd, targetHost, targetPort)); err != nil {
		_ = conn.Close()
		t.Fatalf("write socks5 request: %v", err)
	}
	return conn, readSOCKS5Reply(t, conn)
}

func TestCombinedSOCKS5AndHTTPMuxWithoutAuth(t *testing.T) {
	echoLn := startEchoServer(t)
	echoHost, echoPortStr, _ := net.SplitHostPort(echoLn.Addr().String())
	echoPort, _ := strconv.Atoi(echoPortStr)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("http-via-mux"))
	}))
	defer upstream.Close()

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
	defer func() {
		cancel()
		wg.Wait()
	}()

	// 1. SOCKS5 CONNECT over the shared listener.
	sConn, reply := dialSOCKS5NoAuth(t, proxyLn.Addr().String(), echoHost, uint16(echoPort))
	defer sConn.Close()
	if reply != 0 {
		t.Fatalf("SOCKS5 CONNECT reply = %d, want 0 (succeeded)", reply)
	}
	msg := "socks5-hello\n"
	if _, err := sConn.Write([]byte(msg)); err != nil {
		t.Fatalf("socks5 write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(sConn, buf); err != nil {
		t.Fatalf("socks5 read: %v", err)
	}
	if string(buf) != msg {
		t.Fatalf("socks5 echo = %q, want %q", string(buf), msg)
	}

	// 2. Plain HTTP proxy over the exact same listener.
	proxyURL, _ := url.Parse("http://" + proxyLn.Addr().String())
	httpClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := httpClient.Get(upstream.URL + "/ok")
	if err != nil {
		t.Fatalf("HTTP proxy GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "http-via-mux" {
		t.Fatalf("HTTP proxy got status=%d body=%q, want 200/http-via-mux", resp.StatusCode, string(body))
	}
}

func TestCombinedSOCKS5AndHTTPMuxWithSharedAuthAndNoSecretLogs(t *testing.T) {
	const (
		wantUser = "alice"
		wantPass = "s3cr:et-pass!"
	)
	echoLn := startEchoServer(t)
	echoHost, echoPortStr, _ := net.SplitHostPort(echoLn.Addr().String())
	echoPort, _ := strconv.Atoi(echoPortStr)

	var seenProxyAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenProxyAuth.Store(r.Header.Get("Proxy-Authorization"))
		_, _ = w.Write([]byte("authed-http"))
	}))
	defer upstream.Close()

	var logMu sync.Mutex
	var logs strings.Builder
	captureLog := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(&logs, format+"\n", args...)
	}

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
		Username:             wantUser,
		Password:             wantPass,
		AllowLoopbackTargets: true,
		Logf:                 captureLog,
	})
	defer func() {
		cancel()
		wg.Wait()
	}()

	// HTTP without credentials -> 407 Proxy Authentication Required.
	noAuthURL, _ := url.Parse("http://" + proxyLn.Addr().String())
	noAuthClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(noAuthURL)}}
	resp, err := noAuthClient.Get(upstream.URL + "/unauth")
	if err != nil {
		t.Fatalf("HTTP no-auth request error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("HTTP no-auth status = %d, want 407", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Proxy-Authenticate"), "Basic") {
		t.Fatalf("missing Basic Proxy-Authenticate header: %q", resp.Header.Get("Proxy-Authenticate"))
	}

	// HTTP with wrong credentials -> 407.
	badAuthURL := &url.URL{Scheme: "http", User: url.UserPassword(wantUser, "wrong"), Host: proxyLn.Addr().String()}
	badAuthClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(badAuthURL)}}
	respBad, err := badAuthClient.Get(upstream.URL + "/badauth")
	if err != nil {
		t.Fatalf("HTTP bad-auth request error: %v", err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("HTTP bad-auth status = %d, want 407", respBad.StatusCode)
	}

	// HTTP with valid credentials -> 200 and Proxy-Authorization stripped before upstream.
	goodAuthURL := &url.URL{Scheme: "http", User: url.UserPassword(wantUser, wantPass), Host: proxyLn.Addr().String()}
	goodAuthClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(goodAuthURL)}}
	respOK, err := goodAuthClient.Get(upstream.URL + "/ok")
	if err != nil {
		t.Fatalf("HTTP authed GET failed: %v", err)
	}
	body, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK || string(body) != "authed-http" {
		t.Fatalf("HTTP authed got status=%d body=%q, want 200/authed-http", respOK.StatusCode, string(body))
	}
	if got := seenProxyAuth.Load().(string); got != "" {
		t.Fatalf("upstream received Proxy-Authorization header %q, want stripped", got)
	}

	// HTTP CONNECT without credentials -> 407; with valid credentials -> 200.
	c1, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy for CONNECT: %v", err)
	}
	_, _ = c1.Write([]byte("CONNECT " + echoLn.Addr().String() + " HTTP/1.1\r\nHost: " + echoLn.Addr().String() + "\r\n\r\n"))
	br1 := bufio.NewReader(c1)
	line1, _ := br1.ReadString('\n')
	_ = c1.Close()
	if !strings.Contains(line1, "407") {
		t.Fatalf("unauthed CONNECT status = %q, want 407", line1)
	}

	c2, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy for authed CONNECT: %v", err)
	}
	defer c2.Close()
	basic := base64.StdEncoding.EncodeToString([]byte(wantUser + ":" + wantPass))
	_, _ = c2.Write([]byte("CONNECT " + echoLn.Addr().String() + " HTTP/1.1\r\nHost: " + echoLn.Addr().String() + "\r\nProxy-Authorization: Basic " + basic + "\r\n\r\n"))
	br2 := bufio.NewReader(c2)
	line2, err := br2.ReadString('\n')
	if err != nil || !strings.Contains(line2, "200 Connection Established") {
		t.Fatalf("authed CONNECT status = %q (err=%v), want 200", line2, err)
	}
	_, _ = br2.ReadString('\n')
	_, _ = c2.Write([]byte("connect-ok\n"))
	echo2, err := br2.ReadString('\n')
	if err != nil || echo2 != "connect-ok\n" {
		t.Fatalf("authed CONNECT echo = %q (err=%v)", echo2, err)
	}

	// SOCKS5 offering only no-auth is rejected with 0xff (no acceptable methods).
	sNoAuth, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial socks5 no-auth: %v", err)
	}
	_, _ = sNoAuth.Write([]byte{5, 1, 0})
	var mResp [2]byte
	if _, err := io.ReadFull(sNoAuth, mResp[:]); err != nil {
		t.Fatalf("read socks5 reject: %v", err)
	}
	_ = sNoAuth.Close()
	if mResp[0] != 5 || mResp[1] != 0xff {
		t.Fatalf("socks5 no-auth reject = %v, want [5 255]", mResp)
	}

	// SOCKS5 with wrong password is rejected with auth status != 0.
	sBad, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial socks5 bad-auth: %v", err)
	}
	_, _ = sBad.Write([]byte{5, 1, 2})
	_, _ = io.ReadFull(sBad, mResp[:])
	badAuthPkt := append([]byte{1, byte(len(wantUser))}, []byte(wantUser)...)
	badAuthPkt = append(badAuthPkt, byte(len("nope")))
	badAuthPkt = append(badAuthPkt, []byte("nope")...)
	_, _ = sBad.Write(badAuthPkt)
	var aResp [2]byte
	if _, err := io.ReadFull(sBad, aResp[:]); err != nil {
		t.Fatalf("read socks5 bad-auth reply: %v", err)
	}
	_ = sBad.Close()
	if aResp[0] != 1 || aResp[1] == 0 {
		t.Fatalf("socks5 bad-auth reply = %v, want non-zero status", aResp)
	}

	// SOCKS5 with valid credentials succeeds.
	sGood, reply := dialSOCKS5WithAuth(t, proxyLn.Addr().String(), wantUser, wantPass, 1, echoHost, uint16(echoPort))
	defer sGood.Close()
	if reply != 0 {
		t.Fatalf("authed SOCKS5 CONNECT reply = %d, want 0", reply)
	}
	_, _ = sGood.Write([]byte("socks-ok\n"))
	sBuf := make([]byte, len("socks-ok\n"))
	if _, err := io.ReadFull(sGood, sBuf); err != nil || string(sBuf) != "socks-ok\n" {
		t.Fatalf("authed SOCKS5 echo = %q (err=%v)", string(sBuf), err)
	}

	// Logs must never contain the proxy password.
	logMu.Lock()
	logOutput := logs.String()
	logMu.Unlock()
	if strings.Contains(logOutput, wantPass) {
		t.Fatalf("proxy logs leaked secret password: %q", logOutput)
	}
}

func TestSOCKS5RejectsUDPAssociateAndRestrictedTargets(t *testing.T) {
	var dialCount atomic.Int32
	dialer := node.DialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCount.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	t.Run("no-auth rejects UDP ASSOCIATE with commandNotSupported and blocks loopback/self targets", func(t *testing.T) {
		proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen proxy: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		Serve(ctx, &wg, proxyLn, Options{
			ListenAddr: proxyLn.Addr().String(),
			Dialer:     dialer,
			Transport:  tr,
			Logf:       func(string, ...any) {},
		})
		defer func() {
			cancel()
			wg.Wait()
		}()

		// UDP ASSOCIATE (CMD=3) must return 0x07 (command not supported) without dialing or opening UDP.
		uConn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		_, _ = uConn.Write([]byte{5, 1, 0})
		var mResp [2]byte
		_, _ = io.ReadFull(uConn, mResp[:])
		_, _ = uConn.Write(buildSOCKS5Request(3, "0.0.0.0", 0))
		reply := readSOCKS5Reply(t, uConn)
		_ = uConn.Close()
		if reply != 7 {
			t.Fatalf("SOCKS5 UDP ASSOCIATE reply = %d, want 7 (command not supported)", reply)
		}

		// Loopback target rejected when AllowLoopbackTargets is false.
		lConn, lReply := dialSOCKS5NoAuth(t, proxyLn.Addr().String(), "127.0.0.1", 80)
		_ = lConn.Close()
		if lReply == 0 {
			t.Fatalf("expected SOCKS5 loopback target to be rejected")
		}

		// Self-loop target rejected.
		selfHost, selfPortStr, _ := net.SplitHostPort(proxyLn.Addr().String())
		selfPort, _ := strconv.Atoi(selfPortStr)
		selfConn, selfReply := dialSOCKS5NoAuth(t, proxyLn.Addr().String(), selfHost, uint16(selfPort))
		_ = selfConn.Close()
		if selfReply == 0 {
			t.Fatalf("expected SOCKS5 self-loop target to be rejected")
		}

		// Domain "localhost" and "sub.localhost." targets rejected.
		for _, dom := range []string{"localhost", "localhost.", "sub.localhost"} {
			domConn, domReply := dialSOCKS5NoAuth(t, proxyLn.Addr().String(), dom, 80)
			_ = domConn.Close()
			if domReply == 0 {
				t.Fatalf("expected SOCKS5 %q target to be rejected", dom)
			}
		}

		if dialCount.Load() != 0 {
			t.Fatalf("dialer was invoked %d times for rejected UDP/loopback/self SOCKS5 requests, want 0", dialCount.Load())
		}
	})

	t.Run("authed SOCKS5 also rejects UDP ASSOCIATE with commandNotSupported", func(t *testing.T) {
		proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen proxy: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		Serve(ctx, &wg, proxyLn, Options{
			ListenAddr: proxyLn.Addr().String(),
			Dialer:     dialer,
			Transport:  tr,
			Username:   "bob",
			Password:   "pw",
			Logf:       func(string, ...any) {},
		})
		defer func() {
			cancel()
			wg.Wait()
		}()

		uConn, reply := dialSOCKS5WithAuth(t, proxyLn.Addr().String(), "bob", "pw", 3, "0.0.0.0", 0)
		_ = uConn.Close()
		if reply != 7 {
			t.Fatalf("authed SOCKS5 UDP ASSOCIATE reply = %d, want 7 (command not supported)", reply)
		}
	})
}

func TestProxyTrackedShutdownPreMuxIdleAndActiveSOCKS5(t *testing.T) {
	echoLn := startEchoServer(t)
	echoHost, echoPortStr, _ := net.SplitHostPort(echoLn.Addr().String())
	echoPort, _ := strconv.Atoi(echoPortStr)

	dialStarted := make(chan struct{}, 1)
	dialer := node.DialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "slow-peer.ts.net:443" {
			select {
			case dialStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	tr := node.NewHTTPTransport(dialer)
	defer tr.CloseIdleConnections()

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	Serve(ctx, &wg, proxyLn, Options{
		ListenAddr:           proxyLn.Addr().String(),
		Dialer:               dialer,
		Transport:            tr,
		AllowLoopbackTargets: true,
		Logf:                 func(string, ...any) {},
	})

	// 1. Pre-mux idle client: connects and sends 0 bytes (parked in proxymux peek).
	idleConn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial idle client: %v", err)
	}
	defer idleConn.Close()

	// 2. Active SOCKS5 tunnel kept open across shutdown.
	activeSocks, reply := dialSOCKS5NoAuth(t, proxyLn.Addr().String(), echoHost, uint16(echoPort))
	defer activeSocks.Close()
	if reply != 0 {
		t.Fatalf("active SOCKS5 reply = %d, want 0", reply)
	}

	// 3. In-flight hung SOCKS5 dial waiting on ctx cancellation.
	hungDialConn, err := net.DialTimeout("tcp", proxyLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial hung socks5: %v", err)
	}
	defer hungDialConn.Close()
	_, _ = hungDialConn.Write([]byte{5, 1, 0})
	var mResp [2]byte
	if _, err := io.ReadFull(hungDialConn, mResp[:]); err != nil {
		t.Fatalf("read hung greeting: %v", err)
	}
	_, _ = hungDialConn.Write(buildSOCKS5Request(1, "slow-peer.ts.net", 443))
	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("slow SOCKS5 dial did not start")
	}

	// Trigger shutdown: must promptly close pre-mux idle conn, active SOCKS5 conn,
	// cancel hung SOCKS5 dial, and drain wg well before proxymux's 15s peek timeout.
	start := time.Now()
	cancel()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("proxy.Serve hung on shutdown with pre-mux idle client and active/hung SOCKS5")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown took too long (%v); pre-mux idle client may not have been closed promptly", elapsed)
	}

	for name, c := range map[string]net.Conn{
		"pre-mux idle":  idleConn,
		"active SOCKS5": activeSocks,
	} {
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		one := make([]byte, 1)
		if _, err := c.Read(one); err == nil {
			t.Fatalf("expected %s connection to be closed on shutdown", name)
		}
	}
}
