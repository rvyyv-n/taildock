package forward

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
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
	ShutdownTimeout time.Duration
	Logf            func(format string, args ...any)
}

type incomingOriginKey struct{}

type incomingOrigin struct {
	scheme string
	host   string
}

// NewHTTPHandler builds the reverse proxy handler with same-origin Location
// rewriting and Set-Cookie Domain/Secure sanitization.
func NewHTTPHandler(listenAddr string, targetURL *url.URL, transport http.RoundTripper, rewriteOrigin bool, logf func(string, ...any)) http.Handler {
	if logf == nil {
		logf = log.Printf
	}
	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			if rewriteOrigin && pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", targetURL.Scheme+"://"+targetURL.Host)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			orig := incomingOrigin{scheme: "http", host: listenAddr}
			if resp.Request != nil {
				if v, ok := resp.Request.Context().Value(incomingOriginKey{}).(incomingOrigin); ok && v.host != "" {
					orig = v
				}
			}
			if loc := resp.Header.Get("Location"); loc != "" {
				if rewritten, changed := RewriteLocation(loc, targetURL, orig.scheme, orig.host); changed {
					resp.Header.Set("Location", rewritten)
				}
			}
			RewriteSetCookies(resp.Header, targetURL.Scheme, orig.scheme, orig.host)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logf("http proxy error (%s -> %s): %v", r.URL.Path, targetURL, err)
			http.Error(w, fmt.Sprintf("upstream error: %v", err), http.StatusBadGateway)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if host == "" {
			host = listenAddr
		}
		ctx := context.WithValue(r.Context(), incomingOriginKey{}, incomingOrigin{
			scheme: "http",
			host:   host,
		})
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ServeHTTP starts serving an HTTP reverse proxy on an already-bound net.Listener.
// Active connections and server shutdown are tracked in wg so callers can wait
// for a clean drain on ctx cancellation.
func ServeHTTP(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts HTTPOptions) *http.Server {
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = ln.Addr().String()
	}

	tracker := NewConnTracker()
	trackedLn := NewTrackedListener(ln, tracker)

	handler := NewHTTPHandler(listenAddr, opts.TargetURL, opts.Transport, opts.RewriteOrigin, logf)
	httpSrv := &http.Server{
		Addr:              listenAddr,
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
			logf("http forward error (%s): %v", listenAddr, err)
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

// RewriteLocation rewrites Location headers that point to the same origin as
// targetURL back to localScheme://localHost while leaving relative URLs and
// cross-origin redirects intact.
func RewriteLocation(loc string, targetURL *url.URL, localScheme, localHost string) (string, bool) {
	if loc == "" || targetURL == nil || localHost == "" {
		return loc, false
	}
	locURL, err := url.Parse(loc)
	if err != nil || locURL.Host == "" {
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
	cookies := hdr.Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	localHostname := extractHostname(localHost)
	stripSecure := strings.EqualFold(upstreamScheme, "https") && strings.EqualFold(localScheme, "http")

	rewritten := make([]string, len(cookies))
	for i, raw := range cookies {
		rewritten[i] = rewriteSingleSetCookie(raw, localHostname, stripSecure)
	}
	hdr["Set-Cookie"] = rewritten
}

func extractHostname(hostPort string) string {
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(hostPort, "[]")
}

func rewriteSingleSetCookie(raw, localHostname string, stripSecure bool) string {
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
