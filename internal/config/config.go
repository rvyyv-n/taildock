package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultHTTPListenAddr is the fallback local listen address for -http rules
	// that omit a local listen prefix.
	DefaultHTTPListenAddr = "127.0.0.1:3773"

	// DefaultProxyAddr is used when no -http, -tcp, -proxy, or -peers mode is requested.
	DefaultProxyAddr = "127.0.0.1:1055"

	// DefaultPrivateHostname is used when -private is enabled and -hostname is not explicitly provided.
	DefaultPrivateHostname = "taildock"
)

// HTTPForward defines a validated local-to-tailnet HTTP/WebSocket reverse proxy rule.
type HTTPForward struct {
	ListenAddr  string
	TargetURL   *url.URL
	RawTarget   string
	NonLoopback bool
}

// TCPForward defines a validated local-to-tailnet raw TCP port forward rule.
type TCPForward struct {
	ListenAddr  string
	TargetAddr  string
	NonLoopback bool
}

// Config holds the parsed and validated CLI configuration.
type Config struct {
	Hostname         string
	HostnameExplicit bool
	StateDir         string
	HTTPForwards     []HTTPForward
	TCPForwards      []TCPForward
	ProxyAddr        string
	ProxyNonLoopback bool
	ListPeers        bool
	RewriteOrigin    bool
	Private          bool
	Verbose          bool
	Warnings         []string
}

// HasListeners reports whether any forwarding or proxy listeners are configured.
func (c *Config) HasListeners() bool {
	return len(c.HTTPForwards) > 0 || len(c.TCPForwards) > 0 || c.ProxyAddr != ""
}

// BoundListeners holds pre-bound TCP listeners for every configured service.
type BoundListeners struct {
	HTTP  []net.Listener
	TCP   []net.Listener
	Proxy net.Listener
}

// CloseAll closes every non-nil listener held by the set.
func (b *BoundListeners) CloseAll() {
	if b == nil {
		return
	}
	for i, ln := range b.HTTP {
		if ln != nil {
			_ = ln.Close()
			b.HTTP[i] = nil
		}
	}
	for i, ln := range b.TCP {
		if ln != nil {
			_ = ln.Close()
			b.TCP[i] = nil
		}
	}
	if b.Proxy != nil {
		_ = b.Proxy.Close()
		b.Proxy = nil
	}
}

type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// DefaultHostname derives a sanitized Tailscale node name from the OS hostname.
func DefaultHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "win-taildock"
	}
	return SanitizeHostname(h)
}

// SanitizeHostname converts a raw host name into a DNS-label-safe "<clean>-taildock" value.
func SanitizeHostname(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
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

// DefaultStateDir returns the per-user state directory for taildock.
func DefaultStateDir() string {
	return defaultStateDir(os.Getenv, os.UserConfigDir)
}

func defaultStateDir(getenv func(string) string, userConfigDir func() (string, error)) string {
	if base := getenv("LOCALAPPDATA"); base != "" {
		return filepath.Join(base, "taildock")
	}
	cfg, err := userConfigDir()
	if err != nil || cfg == "" {
		return ".taildock"
	}
	return filepath.Join(cfg, "taildock")
}

// ParseFlags parses CLI arguments into a validated Config without mutating global flag state.
func ParseFlags(args []string, usageOutput io.Writer) (*Config, error) {
	return parseFlagsWithEnv(args, usageOutput, os.Getenv, os.UserConfigDir, DefaultHostname)
}

func parseFlagsWithEnv(
	args []string,
	usageOutput io.Writer,
	getenv func(string) string,
	userConfigDir func() (string, error),
	defaultHostFn func() string,
) (*Config, error) {
	fs := flag.NewFlagSet("taildock", flag.ContinueOnError)
	if usageOutput != nil {
		fs.SetOutput(usageOutput)
	}

	var (
		hostname      string
		stateDir      string
		httpSpecs     stringSlice
		tcpSpecs      stringSlice
		proxyRaw      string
		listPeers     bool
		rewriteOrigin bool
		privateMode   bool
		verbose       bool
	)

	fs.StringVar(&hostname, "hostname", "", "Tailscale node name for this userspace bridge (default: <host>-taildock, or 'taildock' with -private)")
	fs.StringVar(&stateDir, "state-dir", defaultStateDir(getenv, userConfigDir), "Directory to persist Tailscale login state")
	fs.Var(&httpSpecs, "http", "HTTP/HTTPS+WebSocket reverse proxy: [localPort=]http(s)://tailnet-host[:port] (repeatable)")
	fs.Var(&tcpSpecs, "tcp", "Raw TCP port forward: localPort=tailnet-host:port (repeatable)")
	fs.StringVar(&proxyRaw, "proxy", "", "Local HTTP/HTTPS proxy address (e.g. 127.0.0.1:1055)")
	fs.BoolVar(&listPeers, "peers", false, "Print reachable tailnet peers after connecting (exits immediately if no forwards/proxy are set)")
	fs.BoolVar(&rewriteOrigin, "rewrite-origin", true, "Rewrite Origin header on -http reverse proxies to match upstream")
	fs.BoolVar(&privateMode, "private", false, "Privacy / relay-only mode: force DERP relays, omit LAN IPs, disable UPnP/NAT-PMP, scrub host metadata")
	fs.BoolVar(&verbose, "verbose", false, "Print verbose tsnet debug logs")

	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "taildock: portable, zero-admin userspace client for Tailscale\n\n")
		fmt.Fprintf(out, "Examples:\n")
		fmt.Fprintf(out, "  taildock -peers\n")
		fmt.Fprintf(out, "  taildock -http 3774=http://friend-host:3773\n")
		fmt.Fprintf(out, "  taildock -http 3774=https://friend-host.tailxxxx.ts.net\n")
		fmt.Fprintf(out, "  taildock -tcp 2222=100.x.y.z:22\n")
		fmt.Fprintf(out, "  taildock -proxy 127.0.0.1:1055\n")
		fmt.Fprintf(out, "  taildock -private -http 3774=https://friend-host.tailxxxx.ts.net\n\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	hostnameExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "hostname" {
			hostnameExplicit = true
		}
	})

	hostname = strings.TrimSpace(hostname)
	if hostnameExplicit {
		if hostname == "" {
			return nil, errors.New("invalid -hostname: must not be empty")
		}
	} else if privateMode {
		hostname = DefaultPrivateHostname
	} else {
		hostname = defaultHostFn()
	}

	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil, errors.New("invalid -state-dir: must not be empty")
	}

	cfg := &Config{
		Hostname:         hostname,
		HostnameExplicit: hostnameExplicit,
		StateDir:         stateDir,
		ListPeers:        listPeers,
		RewriteOrigin:    rewriteOrigin,
		Private:          privateMode,
		Verbose:          verbose,
	}

	if len(httpSpecs) == 0 && len(tcpSpecs) == 0 && strings.TrimSpace(proxyRaw) == "" && !listPeers {
		proxyRaw = DefaultProxyAddr
	}

	seenAddrs := make(map[string]string)
	seenPortsByFamily := make(map[string]string) // key: "v4:<port>" or "v6:<port>" -> kind
	seenWildcardPort := make(map[string]string)  // key: "v4:<port>" or "v6:<port>" -> kind
	registerAddr := func(kind, addr string) error {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && port == "0" {
			return nil
		}
		key := canonicalListenKey(host, port)
		if prev, exists := seenAddrs[key]; exists {
			return fmt.Errorf("duplicate listen address %s (already used by %s)", addr, prev)
		}
		family := addrFamily(host)
		famPort := family + ":" + port
		if isWildcardHost(host) {
			if prev, exists := seenPortsByFamily[famPort]; exists {
				return fmt.Errorf("listen address %s conflicts with %s on port %s", addr, prev, port)
			}
			seenWildcardPort[famPort] = kind
		} else {
			if prev, exists := seenWildcardPort[famPort]; exists {
				return fmt.Errorf("listen address %s conflicts with wildcard %s listener on port %s", addr, prev, port)
			}
		}
		seenAddrs[key] = kind
		seenPortsByFamily[famPort] = kind
		return nil
	}

	for _, spec := range httpSpecs {
		fwd, err := ParseHTTPMapping(spec, DefaultHTTPListenAddr)
		if err != nil {
			return nil, fmt.Errorf("invalid -http %q: %w", spec, err)
		}
		if err := registerAddr("-http", fwd.ListenAddr); err != nil {
			return nil, err
		}
		if fwd.NonLoopback {
			cfg.Warnings = append(cfg.Warnings, NonLoopbackWarning("-http", fwd.ListenAddr))
		}
		cfg.HTTPForwards = append(cfg.HTTPForwards, fwd)
	}

	for _, spec := range tcpSpecs {
		fwd, err := ParseTCPMapping(spec)
		if err != nil {
			return nil, fmt.Errorf("invalid -tcp %q: %w", spec, err)
		}
		if err := registerAddr("-tcp", fwd.ListenAddr); err != nil {
			return nil, err
		}
		if fwd.NonLoopback {
			cfg.Warnings = append(cfg.Warnings, NonLoopbackWarning("-tcp", fwd.ListenAddr))
		}
		cfg.TCPForwards = append(cfg.TCPForwards, fwd)
	}

	if strings.TrimSpace(proxyRaw) != "" {
		addr, nonLoopback, err := NormalizeListenAddr(proxyRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid -proxy %q: %w", proxyRaw, err)
		}
		if err := registerAddr("-proxy", addr); err != nil {
			return nil, err
		}
		cfg.ProxyAddr = addr
		cfg.ProxyNonLoopback = nonLoopback
		if nonLoopback {
			cfg.Warnings = append(cfg.Warnings, NonLoopbackWarning("-proxy", addr))
		}
	}

	return cfg, nil
}

// NonLoopbackWarning formats a warning when a listener explicitly binds a non-loopback interface.
func NonLoopbackWarning(kind, addr string) string {
	return fmt.Sprintf("WARNING: %s listener %s binds a non-loopback address and exposes tailnet access to your local network", kind, addr)
}

// NormalizeListenAddr normalizes shorthand ":port" and bare "port" values to
// "127.0.0.1:port" and reports whether an explicit non-loopback address was requested.
func NormalizeListenAddr(raw string) (addr string, nonLoopback bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, errors.New("listen address is empty")
	}

	if !strings.Contains(s, ":") {
		portNorm, err := normalizePort(s, true)
		if err != nil {
			return "", false, fmt.Errorf("invalid listen address %q: %w", raw, err)
		}
		return "127.0.0.1:" + portNorm, false, nil
	}

	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		return "", false, fmt.Errorf("invalid listen address %q: %w", raw, err)
	}
	portNorm, err := normalizePort(portStr, true)
	if err != nil {
		return "", false, fmt.Errorf("invalid listen address %q: %w", raw, err)
	}

	if host == "" {
		return "127.0.0.1:" + portNorm, false, nil
	}

	return net.JoinHostPort(host, portNorm), !isLoopbackHost(host), nil
}

func canonicalListenKey(host, port string) string {
	if strings.EqualFold(host, "localhost") {
		return "127.0.0.1:" + port
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(ip.Unmap().String(), port)
	}
	return strings.ToLower(net.JoinHostPort(host, port))
}

func isWildcardHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsUnspecified()
}

func addrFamily(host string) string {
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() && !ip.Is4In6() {
		return "v6"
	}
	return "v4"
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

func normalizePort(portStr string, allowZero bool) (string, error) {
	if err := validatePort(portStr, allowZero); err != nil {
		return "", err
	}
	p, _ := strconv.Atoi(portStr)
	return strconv.Itoa(p), nil
}

func validatePort(portStr string, allowZero bool) error {
	if portStr == "" {
		return errors.New("port is empty")
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return fmt.Errorf("invalid port %q", portStr)
		}
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p > 65535 || (!allowZero && p == 0) {
		return fmt.Errorf("port %q out of range", portStr)
	}
	return nil
}

// splitMapping splits an optional "listenAddr=target" spec without splitting on
// "=" characters that appear inside a URL scheme, path, query string, or fragment.
func splitMapping(spec, defaultListen string) (listenRaw, target string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", errors.New("mapping is empty")
	}

	eqIdx := strings.IndexByte(spec, '=')
	hasListenPrefix := eqIdx >= 0 &&
		!strings.Contains(spec[:eqIdx], "://") &&
		!strings.ContainsAny(spec[:eqIdx], "/?#")

	if hasListenPrefix {
		listenRaw = strings.TrimSpace(spec[:eqIdx])
		target = strings.TrimSpace(spec[eqIdx+1:])
		if listenRaw == "" {
			return "", "", fmt.Errorf("missing local listen address in %q", spec)
		}
		if target == "" {
			return "", "", fmt.Errorf("missing target in %q", spec)
		}
		return listenRaw, target, nil
	}

	if defaultListen == "" {
		return "", "", fmt.Errorf("missing local listen address prefix (expected localPort=host:port) in %q", spec)
	}
	return defaultListen, spec, nil
}

// ParseHTTPMapping parses and validates an -http mapping spec.
func ParseHTTPMapping(spec, defaultListen string) (HTTPForward, error) {
	listenRaw, targetRaw, err := splitMapping(spec, defaultListen)
	if err != nil {
		return HTTPForward{}, err
	}

	listenAddr, nonLoopback, err := NormalizeListenAddr(listenRaw)
	if err != nil {
		return HTTPForward{}, err
	}

	if !strings.Contains(targetRaw, "://") {
		targetRaw = "http://" + targetRaw
	}
	u, err := url.Parse(targetRaw)
	if err != nil {
		return HTTPForward{}, fmt.Errorf("invalid target URL %q: %w", targetRaw, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return HTTPForward{}, fmt.Errorf("unsupported target URL scheme %q (expected http or https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return HTTPForward{}, fmt.Errorf("invalid target URL %q: missing host", targetRaw)
	}
	if port := u.Port(); port != "" {
		if err := validatePort(port, false); err != nil {
			return HTTPForward{}, fmt.Errorf("invalid target URL %q: %w", targetRaw, err)
		}
	}

	return HTTPForward{
		ListenAddr:  listenAddr,
		TargetURL:   u,
		RawTarget:   u.String(),
		NonLoopback: nonLoopback,
	}, nil
}

// ParseTCPMapping parses and validates a -tcp mapping spec.
func ParseTCPMapping(spec string) (TCPForward, error) {
	listenRaw, targetRaw, err := splitMapping(spec, "")
	if err != nil {
		return TCPForward{}, err
	}

	listenAddr, nonLoopback, err := NormalizeListenAddr(listenRaw)
	if err != nil {
		return TCPForward{}, err
	}

	host, portStr, err := net.SplitHostPort(targetRaw)
	if err != nil {
		return TCPForward{}, fmt.Errorf("invalid TCP target %q: %w", targetRaw, err)
	}
	if strings.TrimSpace(host) == "" {
		return TCPForward{}, fmt.Errorf("invalid TCP target %q: missing host", targetRaw)
	}
	if err := validatePort(portStr, false); err != nil {
		return TCPForward{}, fmt.Errorf("invalid TCP target %q: %w", targetRaw, err)
	}

	return TCPForward{
		ListenAddr:  listenAddr,
		TargetAddr:  net.JoinHostPort(host, portStr),
		NonLoopback: nonLoopback,
	}, nil
}

// PreBind binds every local TCP listener declared in cfg before tsnet starts.
// If any bind fails, all previously bound listeners are closed before returning the error.
func PreBind(cfg *Config, listenFn func(network, address string) (net.Listener, error)) (*BoundListeners, error) {
	if listenFn == nil {
		listenFn = net.Listen
	}
	bound := &BoundListeners{
		HTTP: make([]net.Listener, 0, len(cfg.HTTPForwards)),
		TCP:  make([]net.Listener, 0, len(cfg.TCPForwards)),
	}

	for _, fwd := range cfg.HTTPForwards {
		ln, err := listenFn("tcp", fwd.ListenAddr)
		if err != nil {
			bound.CloseAll()
			return nil, fmt.Errorf("pre-bind -http %s: %w", fwd.ListenAddr, err)
		}
		if err := verifyLoopbackBind(ln, fwd.NonLoopback, "-http", fwd.ListenAddr); err != nil {
			_ = ln.Close()
			bound.CloseAll()
			return nil, err
		}
		bound.HTTP = append(bound.HTTP, ln)
	}

	for _, fwd := range cfg.TCPForwards {
		ln, err := listenFn("tcp", fwd.ListenAddr)
		if err != nil {
			bound.CloseAll()
			return nil, fmt.Errorf("pre-bind -tcp %s: %w", fwd.ListenAddr, err)
		}
		if err := verifyLoopbackBind(ln, fwd.NonLoopback, "-tcp", fwd.ListenAddr); err != nil {
			_ = ln.Close()
			bound.CloseAll()
			return nil, err
		}
		bound.TCP = append(bound.TCP, ln)
	}

	if cfg.ProxyAddr != "" {
		ln, err := listenFn("tcp", cfg.ProxyAddr)
		if err != nil {
			bound.CloseAll()
			return nil, fmt.Errorf("pre-bind -proxy %s: %w", cfg.ProxyAddr, err)
		}
		if err := verifyLoopbackBind(ln, cfg.ProxyNonLoopback, "-proxy", cfg.ProxyAddr); err != nil {
			_ = ln.Close()
			bound.CloseAll()
			return nil, err
		}
		bound.Proxy = ln
	}

	return bound, nil
}

func verifyLoopbackBind(ln net.Listener, allowNonLoopback bool, kind, configuredAddr string) error {
	if allowNonLoopback || ln == nil {
		return nil
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil {
		return nil
	}
	if !tcpAddr.IP.IsLoopback() {
		return fmt.Errorf("pre-bind %s %s resolved to non-loopback address %s; specify an explicit IP if non-loopback binding is intended", kind, configuredAddr, tcpAddr.String())
	}
	return nil
}
