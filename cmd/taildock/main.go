package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"tailscale.com/tsnet"
)

type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func defaultHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "win-taildock"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		clean = "win"
	}
	if len(clean) > 48 {
		clean = clean[:48]
	}
	return clean + "-taildock"
}

func defaultStateDir() string {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "taildock")
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return ".taildock"
	}
	return filepath.Join(cfg, "taildock")
}

func parseMapping(spec, defaultListen string) (listenAddr, target string, err error) {
	if i := strings.IndexByte(spec, '='); i >= 0 {
		listenAddr = strings.TrimSpace(spec[:i])
		target = strings.TrimSpace(spec[i+1:])
	} else {
		listenAddr = defaultListen
		target = strings.TrimSpace(spec)
	}
	if listenAddr == "" || target == "" {
		return "", "", fmt.Errorf("invalid mapping %q", spec)
	}
	if !strings.Contains(listenAddr, ":") {
		listenAddr = "127.0.0.1:" + listenAddr
	}
	return listenAddr, target, nil
}

func startTCPForward(ctx context.Context, srv *tsnet.Server, listenAddr, target string) (net.Listener, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				log.Printf("tcp accept error (%s): %v", listenAddr, err)
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				remoteConn, err := srv.Dial(dialCtx, "tcp", target)
				if err != nil {
					log.Printf("tcp dial %s failed: %v", target, err)
					return
				}
				defer remoteConn.Close()
				pipeConns(c, remoteConn)
			}(clientConn)
		}
	}()
	return ln, nil
}

func startHTTPForward(ctx context.Context, transport *http.Transport, listenAddr, targetRaw string, rewriteOrigin bool) (*http.Server, error) {
	if !strings.Contains(targetRaw, "://") {
		targetRaw = "http://" + targetRaw
	}
	targetURL, err := url.Parse(targetRaw)
	if err != nil || targetURL.Host == "" {
		return nil, fmt.Errorf("invalid target URL %q", targetRaw)
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			if rewriteOrigin && pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", targetURL.Scheme+"://"+targetURL.Host)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("http proxy error (%s -> %s): %v", r.URL.Path, targetURL, err)
			http.Error(w, fmt.Sprintf("upstream error: %v", err), http.StatusBadGateway)
		},
	}

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           proxy,
		ReadHeaderTimeout: 30 * time.Second,
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http forward error (%s): %v", listenAddr, err)
		}
	}()
	return httpSrv, nil
}

func startHTTPConnectProxy(ctx context.Context, srv *tsnet.Server, transport *http.Transport, listenAddr string) (*http.Server, error) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking not supported", http.StatusInternalServerError)
				return
			}
			dialCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			remoteConn, err := srv.Dial(dialCtx, "tcp", r.Host)
			if err != nil {
				http.Error(w, fmt.Sprintf("dial %s failed: %v", r.Host, err), http.StatusBadGateway)
				return
			}
			clientConn, buf, err := hijacker.Hijack()
			if err != nil {
				_ = remoteConn.Close()
				return
			}
			defer clientConn.Close()
			defer remoteConn.Close()
			if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
				return
			}
			if buf.Reader.Buffered() > 0 {
				if _, err := io.CopyN(remoteConn, buf.Reader, int64(buf.Reader.Buffered())); err != nil {
					return
				}
			}
			pipeConns(clientConn, remoteConn)
			return
		}

		outReq := r.Clone(r.Context())
		outReq.RequestURI = ""
		outReq.Header.Del("Proxy-Connection")
		outReq.Header.Del("Proxy-Authenticate")
		outReq.Header.Del("Proxy-Authorization")
		resp, err := transport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, fmt.Sprintf("proxy error: %v", err), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http proxy server error (%s): %v", listenAddr, err)
		}
	}()
	return httpSrv, nil
}

func pipeConns(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copySide := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
	}
	go copySide(a, b)
	go copySide(b, a)
	wg.Wait()
}

func main() {
	var (
		hostname      string
		stateDir      string
		httpForwards  stringSlice
		tcpForwards   stringSlice
		proxyAddr     string
		listPeers     bool
		rewriteOrigin bool
		verbose       bool
	)

	flag.StringVar(&hostname, "hostname", defaultHostname(), "Tailscale node name for this userspace bridge")
	flag.StringVar(&stateDir, "state-dir", defaultStateDir(), "Directory to persist Tailscale login state")
	flag.Var(&httpForwards, "http", "HTTP/HTTPS+WebSocket reverse proxy: [localPort=]http(s)://tailnet-host[:port] (repeatable)")
	flag.Var(&tcpForwards, "tcp", "Raw TCP port forward: localPort=tailnet-host:port (repeatable)")
	flag.StringVar(&proxyAddr, "proxy", "", "Local HTTP/HTTPS proxy address (e.g. 127.0.0.1:1055)")
	flag.BoolVar(&listPeers, "peers", false, "Print reachable tailnet peers after connecting (exits immediately if no forwards/proxy are set)")
	flag.BoolVar(&rewriteOrigin, "rewrite-origin", true, "Rewrite Origin header on -http reverse proxies to match upstream")
	flag.BoolVar(&verbose, "verbose", false, "Print verbose tsnet debug logs")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "taildock: portable, zero-admin userspace client for Tailscale\n\n")
		fmt.Fprintf(os.Stderr, "Examples:\n")
		fmt.Fprintf(os.Stderr, "  taildock -peers\n")
		fmt.Fprintf(os.Stderr, "  taildock -http 3774=http://friend-host:3773\n")
		fmt.Fprintf(os.Stderr, "  taildock -http 3774=https://friend-host.tailxxxx.ts.net\n")
		fmt.Fprintf(os.Stderr, "  taildock -tcp 2222=100.x.y.z:22\n")
		fmt.Fprintf(os.Stderr, "  taildock -proxy 127.0.0.1:1055\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if len(httpForwards) == 0 && len(tcpForwards) == 0 && proxyAddr == "" && !listPeers {
		proxyAddr = "127.0.0.1:1055"
	}

	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		log.Fatalf("create state dir %s: %v", stateDir, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &tsnet.Server{
		Hostname: hostname,
		Dir:      stateDir,
		UserLogf: func(format string, args ...any) {
			fmt.Printf(format+"\n", args...)
		},
	}
	if !verbose {
		srv.Logf = func(string, ...any) {}
	}
	defer srv.Close()

	fmt.Printf("Starting userspace Tailscale node %q (state: %s)...\n", hostname, stateDir)
	status, err := srv.Up(ctx)
	if err != nil {
		log.Fatalf("tailscale startup failed: %v", err)
	}

	var selfIPs []string
	for _, ip := range status.TailscaleIPs {
		selfIPs = append(selfIPs, ip.String())
	}
	selfDNS := ""
	if status.Self != nil {
		selfDNS = strings.TrimSuffix(status.Self.DNSName, ".")
	}
	fmt.Printf("Connected to tailnet! Node: %s (%s)\n", selfDNS, strings.Join(selfIPs, ", "))

	if listPeers {
		fmt.Println("\nReachable peers:")
		type peerRow struct {
			name   string
			dns    string
			ip     string
			online bool
		}
		var rows []peerRow
		for _, p := range status.Peer {
			ip := ""
			if len(p.TailscaleIPs) > 0 {
				ip = p.TailscaleIPs[0].String()
			}
			rows = append(rows, peerRow{
				name:   p.HostName,
				dns:    strings.TrimSuffix(p.DNSName, "."),
				ip:     ip,
				online: p.Online,
			})
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].dns < rows[j].dns })
		for _, r := range rows {
			state := "offline"
			if r.online {
				state = "online "
			}
			fmt.Printf("  [%s] %-16s  %s (%s)\n", state, r.ip, r.dns, r.name)
		}
		if len(httpForwards) == 0 && len(tcpForwards) == 0 && proxyAddr == "" {
			return
		}
		fmt.Println()
	}

	transport := &http.Transport{
		DialContext:       srv.Dial,
		ForceAttemptHTTP2: false,
		TLSNextProto:      make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
	}

	for _, spec := range httpForwards {
		listenAddr, target, err := parseMapping(spec, "127.0.0.1:3773")
		if err != nil {
			log.Fatalf("invalid -http %q: %v", spec, err)
		}
		if _, err := startHTTPForward(ctx, transport, listenAddr, target, rewriteOrigin); err != nil {
			log.Fatalf("start -http %s -> %s: %v", listenAddr, target, err)
		}
		fmt.Printf("HTTP/WS forward active: http://%s -> %s\n", listenAddr, target)
	}

	for _, spec := range tcpForwards {
		listenAddr, target, err := parseMapping(spec, "")
		if err != nil {
			log.Fatalf("invalid -tcp %q: %v", spec, err)
		}
		if _, err := startTCPForward(ctx, srv, listenAddr, target); err != nil {
			log.Fatalf("start -tcp %s -> %s: %v", listenAddr, target, err)
		}
		fmt.Printf("TCP forward active:     %s -> %s\n", listenAddr, target)
	}

	if proxyAddr != "" {
		if !strings.Contains(proxyAddr, ":") {
			proxyAddr = "127.0.0.1:" + proxyAddr
		}
		if _, err := startHTTPConnectProxy(ctx, srv, transport, proxyAddr); err != nil {
			log.Fatalf("start -proxy %s: %v", proxyAddr, err)
		}
		fmt.Printf("HTTP/CONNECT proxy:     http://%s\n", proxyAddr)
	}

	fmt.Println("Press Ctrl+C to stop.")
	<-ctx.Done()
	fmt.Println("\nShutting down...")
}
