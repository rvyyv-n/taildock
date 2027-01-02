package proxy

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"tailscale.com/net/proxymux"

	"github.com/rvyyv-n/taildock/internal/forward"
	"github.com/rvyyv-n/taildock/internal/node"
)

// Options configures the local combined SOCKS5 + HTTP/HTTPS CONNECT proxy server.
type Options struct {
	ListenAddr           string
	Dialer               node.Dialer
	Transport            http.RoundTripper
	Username             string
	Password             string
	DialTimeout          time.Duration
	ShutdownTimeout      time.Duration
	AllowLoopbackTargets bool
	Logf                 func(format string, args ...any)
	Metrics              *forward.Metrics
	OnEvent              forward.EventHook
}

// standardHopByHopHeaders lists RFC 9110 §7.6.1 and legacy proxy hop-by-hop headers.
var standardHopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// NewHandler creates an HTTP + CONNECT proxy handler that strips RFC 9110
// hop-by-hop headers, flushes streaming responses and forwards trailers,
// supports HTTP 101 upgrades on the plain-HTTP branch, blocks self-loop and
// (by default) loopback targets, and registers hijacked tunnels in tracker.
func NewHandler(opts Options, tracker *forward.ConnTracker) http.Handler {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = forward.DefaultDialTimeout
	}
	if tracker == nil {
		tracker = forward.NewConnTracker()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.Metrics != nil {
			opts.Metrics.ActiveConns.Add(1)
			opts.Metrics.TotalConns.Add(1)
			defer opts.Metrics.ActiveConns.Add(-1)
		}
		if !checkHTTPProxyAuth(r, opts) {
			if opts.Metrics != nil {
				opts.Metrics.ErrorCount.Add(1)
			}
			if opts.OnEvent != nil {
				opts.OnEvent("warn", "error", "HTTP proxy authentication rejected")
			}
			w.Header().Set("Proxy-Authenticate", `Basic realm="taildock"`)
			http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
			return
		}
		if r.Method == http.MethodConnect {
			handleConnect(w, r, opts, dialTimeout, tracker)
			return
		}
		handlePlainHTTP(w, r, opts, tracker)
	})
}

func checkHTTPProxyAuth(r *http.Request, opts Options) bool {
	if opts.Username == "" && opts.Password == "" {
		return true
	}
	raw := r.Header.Get("Proxy-Authorization")
	scheme, token, ok := strings.Cut(raw, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return false
	}
	user, pass, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return false
	}
	userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(opts.Username))
	passMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(opts.Password))
	return userMatch == 1 && passMatch == 1
}

// Serve starts serving a combined SOCKS5 + HTTP/CONNECT proxy on an already-bound
// listener using tailscale.com/net/proxymux and tailscale.com/net/socks5, with
// graceful shutdown and active connection tracking (including pre-mux idle clients).
func Serve(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts Options) *http.Server {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = forward.DefaultDialTimeout
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = forward.DefaultShutdownTimeout
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = ln.Addr().String()
	}

	tracker := forward.NewConnTracker()
	muxLn := &muxAcceptListener{Listener: forward.NewTrackedListenerWithMetrics(ln, tracker, opts.Metrics), ctx: ctx, logf: logf, metrics: opts.Metrics, onEvent: opts.OnEvent}
	socksLn, httpLn := proxymux.SplitSOCKSAndHTTP(muxLn)
	socksTrackedLn := &socksTrackedListener{Listener: socksLn, tracker: tracker, metrics: opts.Metrics, needAuth: opts.Username != "" || opts.Password != ""}
	socksSrv := newSOCKS5Server(ctx, opts, dialTimeout, tracker, logf)

	httpSrv := &http.Server{
		Addr:              opts.ListenAddr,
		Handler:           NewHandler(opts, tracker),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	httpDone := make(chan struct{})
	socksDone := make(chan struct{})
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer close(httpDone)
		if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) && (ctx.Err() == nil || !errors.Is(err, net.ErrClosed)) {
			logf("http proxy server error (%s): %v", opts.ListenAddr, err)
		}
	}()
	go func() {
		defer wg.Done()
		defer close(socksDone)
		if err := socksSrv.Serve(socksTrackedLn); err != nil && ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
			logf("socks5 proxy server error (%s): %v", opts.ListenAddr, err)
		}
	}()
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
		case <-httpDone:
		case <-socksDone:
		}
		_ = ln.Close()
		_ = socksLn.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
		}
		tracker.CloseAndWait()
	}()

	return httpSrv
}

func validateTargetHostPort(targetHost, targetPort string, opts Options) error {
	if targetHost == "" {
		return errors.New("proxy target host is empty")
	}

	// Always block requests that target the proxy's own listening address to
	// prevent infinite self-recursion.
	if opts.ListenAddr != "" {
		if selfHost, selfPort, err := net.SplitHostPort(opts.ListenAddr); err == nil && selfPort == targetPort {
			if strings.EqualFold(targetHost, selfHost) || (isLoopbackOrUnspecified(selfHost) && isLoopbackOrUnspecified(targetHost)) {
				return errors.New("proxy target cannot point to the proxy itself")
			}
		}
	}

	if !opts.AllowLoopbackTargets && isLoopbackOrUnspecified(targetHost) {
		return errors.New("proxy targets on loopback addresses are not allowed")
	}
	return nil
}

func isLoopbackOrUnspecified(host string) bool {
	h := strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	lower := strings.ToLower(h)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsUnspecified()
}

func handleConnect(w http.ResponseWriter, r *http.Request, opts Options, dialTimeout time.Duration, tracker *forward.ConnTracker) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" || port == "" {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("warn", "error", "CONNECT rejected: invalid target")
		}
		http.Error(w, fmt.Sprintf("invalid CONNECT target %q", r.Host), http.StatusBadRequest)
		return
	}
	if err := validateTargetHostPort(host, port, opts); err != nil {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("warn", "error", fmt.Sprintf("CONNECT %s blocked: %v", r.Host, err))
		}
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if opts.Dialer == nil {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		http.Error(w, "proxy dialer is not configured", http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	defer cancel()
	remoteConn, err := opts.Dialer.Dial(dialCtx, "tcp", r.Host)
	if err != nil {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("error", "error", fmt.Sprintf("CONNECT %s failed: %v", r.Host, err))
		}
		http.Error(w, fmt.Sprintf("dial %s failed: %v", r.Host, err), http.StatusBadGateway)
		return
	}
	if opts.OnEvent != nil {
		opts.OnEvent("info", "traffic", fmt.Sprintf("CONNECT %s", r.Host))
	}

	if !tracker.BeginHandler() {
		_ = remoteConn.Close()
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	defer tracker.EndHandler()

	clientConn, buf, err := hijacker.Hijack()
	if err != nil {
		_ = remoteConn.Close()
		return
	}
	if !tracker.Add(clientConn) {
		_ = remoteConn.Close()
		return
	}
	defer func() {
		tracker.Remove(clientConn)
		_ = clientConn.Close()
	}()
	if !tracker.Add(remoteConn) {
		return
	}
	defer func() {
		tracker.Remove(remoteConn)
		_ = remoteConn.Close()
	}()

	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	if buf != nil && buf.Reader.Buffered() > 0 {
		if _, err := io.CopyN(remoteConn, buf.Reader, int64(buf.Reader.Buffered())); err != nil {
			return
		}
	}
	forward.PipeConns(clientConn, remoteConn)
}

func handlePlainHTTP(w http.ResponseWriter, r *http.Request, opts Options, tracker *forward.ConnTracker) {
	if r.URL == nil || r.URL.Host == "" || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("warn", "error", "HTTP proxy rejected: invalid request URL")
		}
		http.Error(w, "invalid proxy request URL", http.StatusBadRequest)
		return
	}

	targetPort := r.URL.Port()
	if targetPort == "" {
		if r.URL.Scheme == "https" {
			targetPort = "443"
		} else {
			targetPort = "80"
		}
	}
	if err := validateTargetHostPort(r.URL.Hostname(), targetPort, opts); err != nil {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("warn", "error", fmt.Sprintf("HTTP proxy %s blocked: %v", r.URL.Host, err))
		}
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	upgradeRequested := IsUpgradeHeader(outReq.Header)
	StripHopByHopHeaders(outReq.Header, upgradeRequested)

	resp, err := opts.Transport.RoundTrip(outReq)
	if err != nil {
		if opts.Metrics != nil {
			opts.Metrics.ErrorCount.Add(1)
		}
		if opts.OnEvent != nil {
			opts.OnEvent("error", "error", fmt.Sprintf("HTTP proxy %s %s failed: %v", r.Method, r.URL.Host, err))
		}
		http.Error(w, fmt.Sprintf("proxy error: %v", err), http.StatusBadGateway)
		return
	}
	if opts.OnEvent != nil {
		opts.OnEvent("info", "traffic", fmt.Sprintf("HTTP proxy %s %s -> %d", r.Method, r.URL.Host, resp.StatusCode))
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		handleUpgradeResponse(w, resp, tracker)
		return
	}

	defer resp.Body.Close()

	// Preserve declared trailer keys before stripping hop-by-hop headers.
	trailerKeys := make([]string, 0, len(resp.Trailer))
	for k := range resp.Trailer {
		trailerKeys = append(trailerKeys, k)
	}

	respHeaders := resp.Header.Clone()
	StripHopByHopHeaders(respHeaders, false)
	for k, vals := range respHeaders {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	for _, k := range trailerKeys {
		w.Header().Add("Trailer", k)
	}

	w.WriteHeader(resp.StatusCode)
	copyWithFlush(w, resp.Body)

	// Forward HTTP trailers populated after reading resp.Body to EOF.
	for k, vals := range resp.Trailer {
		for _, v := range vals {
			w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}

func copyWithFlush(w http.ResponseWriter, src io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			_ = rc.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

func handleUpgradeResponse(w http.ResponseWriter, resp *http.Response, tracker *forward.ConnTracker) {
	backConn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()
		http.Error(w, "upstream 101 response body is not writable", http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = backConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	if !tracker.BeginHandler() {
		_ = backConn.Close()
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	defer tracker.EndHandler()

	clientConn, buf, err := hijacker.Hijack()
	if err != nil {
		_ = backConn.Close()
		return
	}
	if !tracker.Add(clientConn) {
		_ = backConn.Close()
		return
	}
	defer func() {
		tracker.Remove(clientConn)
		_ = clientConn.Close()
	}()
	if !tracker.Add(backConn) {
		return
	}
	defer func() {
		tracker.Remove(backConn)
		_ = backConn.Close()
	}()

	respHeaders := resp.Header.Clone()
	StripHopByHopHeaders(respHeaders, true)

	bw := bufio.NewWriter(clientConn)
	if _, err := fmt.Fprintf(bw, "HTTP/1.1 101 %s\r\n", http.StatusText(http.StatusSwitchingProtocols)); err != nil {
		return
	}
	if err := respHeaders.Write(bw); err != nil {
		return
	}
	if _, err := bw.WriteString("\r\n"); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}

	if buf != nil && buf.Reader.Buffered() > 0 {
		if _, err := io.CopyN(backConn, buf.Reader, int64(buf.Reader.Buffered())); err != nil {
			return
		}
	}
	forward.PipeConns(clientConn, backConn)
}

// IsUpgradeHeader reports whether hdr requests or acknowledges an HTTP protocol
// upgrade (RFC 9110: Upgrade header present and Connection includes "upgrade").
func IsUpgradeHeader(hdr http.Header) bool {
	if strings.TrimSpace(hdr.Get("Upgrade")) == "" {
		return false
	}
	return headerContainsToken(hdr, "Connection", "upgrade")
}

// StripHopByHopHeaders removes RFC 9110 hop-by-hop headers and any headers
// nominated by the Connection header. When preserveUpgrade is true, Upgrade is
// retained and Connection is normalized to "Upgrade".
func StripHopByHopHeaders(hdr http.Header, preserveUpgrade bool) {
	if hdr == nil {
		return
	}

	// Collect headers nominated in Connection before deleting Connection itself.
	for _, connVal := range hdr.Values("Connection") {
		for _, token := range strings.Split(connVal, ",") {
			name := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(token))
			if name == "" {
				continue
			}
			if preserveUpgrade && name == "Upgrade" {
				continue
			}
			hdr.Del(name)
		}
	}

	upgradeVal := ""
	if preserveUpgrade {
		upgradeVal = hdr.Get("Upgrade")
	}

	for _, h := range standardHopByHopHeaders {
		hdr.Del(h)
	}

	if preserveUpgrade && strings.TrimSpace(upgradeVal) != "" {
		hdr.Set("Connection", "Upgrade")
		hdr.Set("Upgrade", upgradeVal)
	}
}

func headerContainsToken(hdr http.Header, key, target string) bool {
	for _, val := range hdr.Values(key) {
		for _, token := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(token), target) {
				return true
			}
		}
	}
	return false
}
