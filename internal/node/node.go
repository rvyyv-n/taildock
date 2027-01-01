package node

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/envknob"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// DefaultDialTimeout bounds how long outbound dials over tsnet may stall.
const DefaultDialTimeout = 15 * time.Second

// Dialer abstracts outbound network dialing (satisfied by *tsnet.Server).
type Dialer interface {
	Dial(ctx context.Context, network, address string) (net.Conn, error)
}

// DialFunc adapts a function to the Dialer interface for tests and wrappers.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Dial invokes f.
func (f DialFunc) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

// Options configures a tsnet node instance.
type Options struct {
	Hostname  string
	StateDir  string
	Private   bool
	Verbose   bool
	UserLogf  func(format string, args ...any)
	DebugLogf func(format string, args ...any)
}

// PeerInfo summarizes a tailnet peer for CLI output.
type PeerInfo struct {
	Name   string
	DNS    string
	IP     string
	Online bool
}

var (
	privateHookOnce     sync.Once
	privateHookMu       sync.RWMutex
	privateHookEnabled  bool
	privateHookHostname string
)

// ApplyTelemetryDefaults disables background logtail uploads in non-slim dev
// builds unless the user explicitly configured TS_NO_LOGS_NO_SUPPORT.
// In slim builds (ts_omit_logtail), logtail is omitted at compile time, so we
// avoid setting TS_NO_LOGS_NO_SUPPORT because tailnets with DataPlaneAuditLogs
// will stop nodes that report NoLogsNoSupport.
func ApplyTelemetryDefaults() {
	applyTelemetryDefaults(buildfeatures.HasLogTail)
}

func applyTelemetryDefaults(hasLogTail bool) {
	if !hasLogTail {
		return
	}
	if val, ok := os.LookupEnv("TS_NO_LOGS_NO_SUPPORT"); !ok || strings.TrimSpace(val) == "" {
		envknob.SetNoLogsNoSupport()
	}
}

// DataPlaneLogWarning inspects status for the Tailscale health/stopped condition
// triggered when a tailnet requires DataPlaneAuditLogs while TS_NO_LOGS_NO_SUPPORT
// is enabled, returning a user-actionable warning message if detected.
func DataPlaneLogWarning(status *ipnstate.Status) string {
	if status == nil {
		return ""
	}
	for _, h := range status.Health {
		lower := strings.ToLower(h)
		if strings.Contains(lower, "requires logging to be enabled") || strings.Contains(lower, "no-logs-no-support") {
			return "WARNING: tailnet requires network flow logging to be enabled, so the node was stopped. Re-run with TS_NO_LOGS_NO_SUPPORT=false (or use a slim build)."
		}
	}
	if strings.EqualFold(status.BackendState, "Stopped") && envknob.NoLogsNoSupport() {
		return "WARNING: tailnet node entered Stopped state while TS_NO_LOGS_NO_SUPPORT=true. If your tailnet requires flow logging, re-run with TS_NO_LOGS_NO_SUPPORT=false."
	}
	return ""
}

// ApplyPrivacyMode configures Tailscale envknobs and a hostinfo scrubber hook
// when private mode is enabled. Because magicsock and portmapper register these
// knobs via envknob.RegisterBool during package init, mutations must go through
// envknob.Setenv rather than os.Setenv so cached pointers update reliably.
func ApplyPrivacyMode(enabled bool, hostname string) {
	privateHookOnce.Do(func() {
		hostinfo.RegisterHostinfoNewHook(func(hi *tailcfg.Hostinfo) {
			privateHookMu.RLock()
			active := privateHookEnabled
			overrideHost := privateHookHostname
			privateHookMu.RUnlock()
			if active {
				ScrubHostinfo(hi, overrideHost)
			}
		})
	})

	privateHookMu.Lock()
	privateHookEnabled = enabled
	privateHookHostname = hostname
	privateHookMu.Unlock()

	if !enabled {
		return
	}

	envknob.Setenv("TS_DEBUG_ALWAYS_USE_DERP", "true")
	envknob.Setenv("TS_DEBUG_OMIT_LOCAL_ADDRS", "true")
	envknob.Setenv("TS_DISABLE_PORTMAPPER", "true")
}

// ScrubHostinfo strips identifying OS, hardware, hosting environment, and build
// metadata from hi and replaces Hostname so os.Hostname() is never leaked in
// private mode.
func ScrubHostinfo(hi *tailcfg.Hostinfo, hostname string) {
	if hi == nil {
		return
	}
	hi.Hostname = hostname
	hi.OSVersion = ""
	hi.Distro = ""
	hi.DistroVersion = ""
	hi.DistroCodeName = ""
	hi.DeviceModel = ""
	hi.Machine = ""
	hi.Package = ""
	hi.GoVersion = ""
	hi.GoArchVar = ""
	hi.Desktop = ""
	hi.Cloud = ""
	hi.Env = ""
	hi.Container = ""
	hi.App = ""
}

// NewServer constructs a configured *tsnet.Server without starting it.
// In tsnet, Server.Logf is nil-silent: setting it enables verbose backend logs,
// while leaving it nil discards backend debug logs.
func NewServer(opts Options) *tsnet.Server {
	srv := &tsnet.Server{
		Hostname: opts.Hostname,
		Dir:      opts.StateDir,
		UserLogf: opts.UserLogf,
	}
	if opts.Verbose {
		if opts.DebugLogf != nil {
			srv.Logf = opts.DebugLogf
		} else {
			srv.Logf = log.Printf
		}
	}
	return srv
}

// NewHTTPTransport constructs a pooled HTTP/1.1 transport backed by dialer with
// explicit dial, TLS handshake, idle, and expect-continue timeouts. HTTP/2 is
// disabled so WebSocket upgrades over HTTP/1.1 work reliably.
func NewHTTPTransport(dialer Dialer) *http.Transport {
	return NewHTTPTransportWithDialTimeout(dialer, DefaultDialTimeout)
}

// NewHTTPTransportWithDialTimeout constructs a pooled HTTP/1.1 transport with a
// custom per-dial timeout.
func NewHTTPTransportWithDialTimeout(dialer Dialer, dialTimeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dialTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, dialTimeout)
				defer cancel()
			}
			return dialer.Dial(ctx, network, addr)
		},
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
	}
}

// ExtractPeers returns sorted peer summaries from a Tailscale status snapshot.
func ExtractPeers(status *ipnstate.Status) []PeerInfo {
	if status == nil {
		return nil
	}
	rows := make([]PeerInfo, 0, len(status.Peer))
	for _, p := range status.Peer {
		if p == nil {
			continue
		}
		ip := ""
		if len(p.TailscaleIPs) > 0 {
			ip = p.TailscaleIPs[0].String()
		}
		rows = append(rows, PeerInfo{
			Name:   p.HostName,
			DNS:    strings.TrimSuffix(p.DNSName, "."),
			IP:     ip,
			Online: p.Online,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].DNS != rows[j].DNS {
			return rows[i].DNS < rows[j].DNS
		}
		return rows[i].IP < rows[j].IP
	})
	return rows
}
