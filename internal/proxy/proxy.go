package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"github.com/rvyyv-n/taildock/internal/forward"
	"github.com/rvyyv-n/taildock/internal/node"
)

// Options configures the local HTTP and HTTPS CONNECT proxy server.
type Options struct {
	ListenAddr      string
	Dialer          node.Dialer
	Transport       http.RoundTripper
	DialTimeout     time.Duration
	ShutdownTimeout time.Duration
	Logf            func(format string, args ...any)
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
// hop-by-hop headers, supports HTTP 101 upgrades on the plain-HTTP branch, and
// registers hijacked tunnels in tracker and wg for clean teardown.
func NewHandler(opts Options, tracker *forward.ConnTracker, wg *sync.WaitGroup) http.Handler {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = forward.DefaultDialTimeout
	}
	if tracker == nil {
		tracker = forward.NewConnTracker()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			handleConnect(w, r, opts.Dialer, dialTimeout, tracker, wg)
			return
		}
		handlePlainHTTP(w, r, opts.Transport, tracker, wg)
	})
}

// Serve starts serving the HTTP/CONNECT proxy on an already-bound listener with
// graceful shutdown and active connection tracking.
func Serve(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts Options) *http.Server {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = forward.DefaultShutdownTimeout
	}
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = ln.Addr().String()
	}

	tracker := forward.NewConnTracker()
	trackedLn := forward.NewTrackedListener(ln, tracker)

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           NewHandler(opts, tracker, wg),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	done := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(done)
		if err := httpSrv.Serve(trackedLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("http proxy server error (%s): %v", listenAddr, err)
		}
	}()
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			if err := httpSrv.Shutdown(shutdownCtx); err != nil {
				_ = httpSrv.Close()
			}
			tracker.CloseAll()
			<-done
		case <-done:
			tracker.CloseAll()
		}
	}()

	return httpSrv
}

func handleConnect(w http.ResponseWriter, r *http.Request, dialer node.Dialer, dialTimeout time.Duration, tracker *forward.ConnTracker, wg *sync.WaitGroup) {
	if _, _, err := net.SplitHostPort(r.Host); err != nil {
		http.Error(w, fmt.Sprintf("invalid CONNECT target %q", r.Host), http.StatusBadRequest)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), dialTimeout)
	defer cancel()
	remoteConn, err := dialer.Dial(dialCtx, "tcp", r.Host)
	if err != nil {
		http.Error(w, fmt.Sprintf("dial %s failed: %v", r.Host, err), http.StatusBadGateway)
		return
	}

	// Register with wg BEFORE Hijack so Shutdown cannot return and let wg hit 0
	// while the hijacked tunnel is still starting.
	if wg != nil {
		wg.Add(1)
		defer wg.Done()
	}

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

func handlePlainHTTP(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, tracker *forward.ConnTracker, wg *sync.WaitGroup) {
	if r.URL == nil || r.URL.Host == "" || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
		http.Error(w, "invalid proxy request URL", http.StatusBadRequest)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	upgradeRequested := IsUpgradeHeader(outReq.Header)
	StripHopByHopHeaders(outReq.Header, upgradeRequested)

	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, fmt.Sprintf("proxy error: %v", err), http.StatusBadGateway)
		return
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		handleUpgradeResponse(w, resp, tracker, wg)
		return
	}

	defer resp.Body.Close()
	respHeaders := resp.Header.Clone()
	StripHopByHopHeaders(respHeaders, false)
	for k, vals := range respHeaders {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func handleUpgradeResponse(w http.ResponseWriter, resp *http.Response, tracker *forward.ConnTracker, wg *sync.WaitGroup) {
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

	if wg != nil {
		wg.Add(1)
		defer wg.Done()
	}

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
