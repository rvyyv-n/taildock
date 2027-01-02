package forward

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPOptions configures an HTTP/HTTPS + WebSocket reverse proxy listener.
type HTTPOptions struct {
	ListenAddr      string
	TargetURL       *url.URL
	Transport       http.RoundTripper
	RewriteOrigin   bool
	PreserveHost    bool
	NonLoopback     bool
	ShutdownTimeout time.Duration
	Logf            func(format string, args ...any)
	Metrics         *Metrics
	OnEvent         EventHook
}

type incomingOriginKey struct{}

type incomingOrigin struct {
	scheme string
	host   string
}

// NewHTTPHandler builds the reverse proxy handler with DNS-rebinding Host
// checks on loopback listeners, safe Origin rewriting (preventing CSWSH from
// arbitrary websites), same-origin Location rewriting, and Set-Cookie
// Domain/Secure/Path sanitization.
func NewHTTPHandler(listenAddr string, targetURL *url.URL, transport http.RoundTripper, rewriteOrigin bool, logf func(string, ...any)) http.Handler {
	return newHTTPHandlerWithTracker(HTTPOptions{
		ListenAddr:    listenAddr,
		TargetURL:     targetURL,
		Transport:     transport,
		RewriteOrigin: rewriteOrigin,
		NonLoopback:   !isLoopbackAddr(listenAddr),
		Logf:          logf,
	}, nil)
}

func newHTTPHandlerWithTracker(opts HTTPOptions, tracker *ConnTracker) http.Handler {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	targetURL := opts.TargetURL
	targetOrigin := CanonicalOrigin(targetURL)
	targetPathPrefix := normalizePathPrefix(targetURL.Path)

	rp := &httputil.ReverseProxy{
		Transport:     opts.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			if opts.PreserveHost {
				if pr.In.Host != "" {
					pr.Out.Host = pr.In.Host
				} else {
					pr.Out.Host = opts.ListenAddr
				}
			} else {
				pr.Out.Host = targetURL.Host
			}
			if opts.RewriteOrigin {
				inOrigin := pr.In.Header.Get("Origin")
				if inOrigin != "" && originMatchesRequest(inOrigin, "http", pr.In.Host, opts.ListenAddr) {
					pr.Out.Header.Set("Origin", targetOrigin)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			orig := incomingOrigin{scheme: "http", host: opts.ListenAddr}
			if resp.Request != nil {
				if v, ok := resp.Request.Context().Value(incomingOriginKey{}).(incomingOrigin); ok && v.host != "" {
					orig = v
				}
			}
			if loc := resp.Header.Get("Location"); loc != "" {
				if rewritten, changed := RewriteLocation(loc, targetURL, orig.scheme, orig.host); changed {
					resp.Header.Set("Location", rewritten)
				} else if opts.PreserveHost {
					preservedTarget := &url.URL{
						Scheme: targetURL.Scheme,
						Host:   orig.host,
						Path:   targetURL.Path,
					}
					if rewritten, changed := RewriteLocation(loc, preservedTarget, orig.scheme, orig.host); changed {
						resp.Header.Set("Location", rewritten)
					}
				}
			}
			RewriteSetCookiesWithPath(resp.Header, targetURL.Scheme, targetPathPrefix, orig.scheme, orig.host)
			if opts.OnEvent != nil && resp.Request != nil {
				opts.OnEvent("info", "traffic", fmt.Sprintf("HTTP %s %s -> %d", resp.Request.Method, targetURL.Host, resp.StatusCode))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if opts.Metrics != nil {
				opts.Metrics.ErrorCount.Add(1)
			}
			logf("http proxy error (%s): %v", targetURL.Host, err)
			if opts.OnEvent != nil {
				opts.OnEvent("error", "error", fmt.Sprintf("HTTP %s to %s failed", r.Method, targetURL.Host))
			}
			http.Error(w, fmt.Sprintf("upstream error: %v", err), http.StatusBadGateway)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !opts.NonLoopback {
			if r.Host != "" && !isLoopbackHostname(extractHostname(r.Host)) {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				if opts.OnEvent != nil {
					opts.OnEvent("warn", "error", "HTTP request rejected: forbidden host")
				}
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
			if inOrigin := r.Header.Get("Origin"); inOrigin != "" && !isLoopbackOrigin(inOrigin) {
				if opts.Metrics != nil {
					opts.Metrics.ErrorCount.Add(1)
				}
				if opts.OnEvent != nil {
					opts.OnEvent("warn", "error", "HTTP request rejected: forbidden origin")
				}
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}

		if tracker != nil {
			if !tracker.BeginHandler() {
				http.Error(w, "server shutting down", http.StatusServiceUnavailable)
				return
			}
			defer tracker.EndHandler()
		}

		if opts.Metrics != nil {
			opts.Metrics.ActiveConns.Add(1)
			opts.Metrics.TotalConns.Add(1)
			defer opts.Metrics.ActiveConns.Add(-1)
		}

		host := r.Host
		if host == "" {
			host = opts.ListenAddr
		}
		ctx := context.WithValue(r.Context(), incomingOriginKey{}, incomingOrigin{
			scheme: "http",
			host:   host,
		})
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ServeHTTP starts serving an HTTP reverse proxy on an already-bound net.Listener.
// Active connections (including hijacked WebSockets) and server shutdown are
// tracked so callers waiting on wg observe a complete drain on ctx cancellation.
func ServeHTTP(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts HTTPOptions) *http.Server {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = ln.Addr().String()
	}

	tracker := NewConnTracker()
	trackedLn := NewTrackedListenerWithMetrics(ln, tracker, opts.Metrics)

	handler := newHTTPHandlerWithTracker(opts, tracker)
	httpSrv := &http.Server{
		Addr:              opts.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	done := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(done)
		if err := httpSrv.Serve(trackedLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("http forward error (%s): %v", opts.ListenAddr, err)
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
			tracker.CloseAndWait()
			<-done
		case <-done:
			tracker.CloseAndWait()
		}
	}()

	return httpSrv
}

// CanonicalOrigin formats u's origin as "scheme://host[:port]", lowercasing
// scheme and hostname and omitting default ports (:80 for http, :443 for https).
func CanonicalOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || port == effectivePort(scheme, "") {
		if strings.Contains(host, ":") {
			return scheme + "://[" + host + "]"
		}
		return scheme + "://" + host
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func originMatchesRequest(inOrigin, localScheme, reqHost, fallbackHost string) bool {
	originURL, err := url.Parse(inOrigin)
	if err != nil || originURL.Scheme == "" || originURL.Host == "" {
		return false
	}
	host := reqHost
	if host == "" {
		host = fallbackHost
	}
	localURL := &url.URL{
		Scheme: localScheme,
		Host:   host,
	}
	return sameOrigin(originURL, localURL)
}

func isLoopbackOrigin(inOrigin string) bool {
	originURL, err := url.Parse(inOrigin)
	if err != nil || originURL.Host == "" {
		return false
	}
	scheme := strings.ToLower(originURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return isLoopbackHostname(originURL.Hostname())
}

func isLoopbackAddr(addr string) bool {
	if addr == "" {
		return true
	}
	return isLoopbackHostname(extractHostname(addr))
}

func isLoopbackHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

func normalizePathPrefix(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "/" + trimmed
	}
	return trimmed
}

func stripPathPrefix(path, prefix string) string {
	if prefix == "" {
		return path
	}
	if path == prefix {
		return "/"
	}
	if strings.HasPrefix(path, prefix+"/") {
		return strings.TrimPrefix(path, prefix)
	}
	return path
}

// RewriteLocation rewrites Location headers that point to the same origin as
// targetURL back to localScheme://localHost while leaving relative URLs and
// cross-origin redirects intact. If targetURL includes a non-root path prefix,
// that prefix is stripped from the rewritten redirect path.
func RewriteLocation(loc string, targetURL *url.URL, localScheme, localHost string) (string, bool) {
	if loc == "" || targetURL == nil || localHost == "" {
		return loc, false
	}
	locURL, err := url.Parse(loc)
	if err != nil {
		return loc, false
	}

	prefix := normalizePathPrefix(targetURL.Path)

	// Relative redirect: only rewrite if targetURL has a path prefix that matches.
	if locURL.Host == "" {
		if prefix != "" && (locURL.Path == prefix || strings.HasPrefix(locURL.Path, prefix+"/")) {
			locURL.Path = stripPathPrefix(locURL.Path, prefix)
			locURL.RawPath = ""
			return locURL.String(), true
		}
		return loc, false
	}

	if locURL.Scheme == "" {
		// Protocol-relative redirect (e.g. //upstream-host/path).
		candidate := *locURL
		candidate.Scheme = targetURL.Scheme
		if !sameOrigin(&candidate, targetURL) {
			return loc, false
		}
	} else if !sameOrigin(locURL, targetURL) {
		return loc, false
	}

	locURL.Scheme = localScheme
	locURL.Host = localHost
	if prefix != "" {
		locURL.Path = stripPathPrefix(locURL.Path, prefix)
		locURL.RawPath = ""
	}
	return locURL.String(), true
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA := strings.ToLower(a.Scheme)
	schemeB := strings.ToLower(b.Scheme)
	if schemeA != schemeB {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(schemeA, a.Port()) == effectivePort(schemeB, b.Port())
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// RewriteSetCookies strips mismatched Domain attributes from Set-Cookie headers
// and strips Secure (downgrading SameSite=None to Lax) when terminating HTTPS
// upstream onto plain HTTP localhost, except for __Secure- and __Host- cookies.
func RewriteSetCookies(hdr http.Header, upstreamScheme, localScheme, localHost string) {
	RewriteSetCookiesWithPath(hdr, upstreamScheme, "", localScheme, localHost)
}

// RewriteSetCookiesWithPath behaves like RewriteSetCookies and additionally
// strips targetPathPrefix from matching Set-Cookie Path attributes.
func RewriteSetCookiesWithPath(hdr http.Header, upstreamScheme, targetPathPrefix, localScheme, localHost string) {
	cookies := hdr.Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	localHostname := extractHostname(localHost)
	stripSecure := strings.EqualFold(upstreamScheme, "https") && strings.EqualFold(localScheme, "http")
	prefix := normalizePathPrefix(targetPathPrefix)

	rewritten := make([]string, len(cookies))
	for i, raw := range cookies {
		rewritten[i] = rewriteSingleSetCookie(raw, localHostname, prefix, stripSecure)
	}
	hdr["Set-Cookie"] = rewritten
}

func extractHostname(hostPort string) string {
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(hostPort, "[]")
}

func rewriteSingleSetCookie(raw, localHostname, pathPrefix string, stripSecure bool) string {
	parts := strings.Split(raw, ";")
	if len(parts) <= 1 {
		return raw
	}

	nameVal := strings.TrimSpace(parts[0])
	cookieName, _, _ := strings.Cut(nameVal, "=")
	cookieName = strings.TrimSpace(cookieName)

	// Preserve Secure on __Secure- and __Host- cookies so modern browsers do not
	// reject them on trustworthy loopback origins.
	canStripSecure := stripSecure &&
		!strings.HasPrefix(cookieName, "__Secure-") &&
		!strings.HasPrefix(cookieName, "__Host-")

	kept := make([]string, 0, len(parts))
	kept = append(kept, nameVal)

	for _, attr := range parts[1:] {
		trimmed := strings.TrimSpace(attr)
		if trimmed == "" {
			continue
		}
		key, val, hasVal := strings.Cut(trimmed, "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		switch {
		case strings.EqualFold(key, "Domain") && hasVal:
			cookieDomain := strings.TrimPrefix(strings.ToLower(val), ".")
			if !strings.EqualFold(cookieDomain, localHostname) {
				continue
			}
			kept = append(kept, trimmed)
		case strings.EqualFold(key, "Path") && hasVal && pathPrefix != "":
			newPath := stripPathPrefix(val, pathPrefix)
			if newPath != val {
				kept = append(kept, "Path="+newPath)
				continue
			}
			kept = append(kept, trimmed)
		case strings.EqualFold(key, "Secure") && !hasVal:
			if canStripSecure {
				continue
			}
			kept = append(kept, trimmed)
		case strings.EqualFold(key, "SameSite") && hasVal:
			if canStripSecure && strings.EqualFold(val, "None") {
				kept = append(kept, "SameSite=Lax")
				continue
			}
			kept = append(kept, trimmed)
		default:
			kept = append(kept, trimmed)
		}
	}

	return strings.Join(kept, "; ")
}
