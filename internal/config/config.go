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

	// DefaultUIPort is the default localhost port for the opt-in -ui control server.
	DefaultUIPort = 8282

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

// ExposeForward defines a validated tailnet-to-local reverse sharing rule.
type ExposeForward struct {
	RemotePort        string
	ListenAddr        string
	TargetAddr        string
	TLS               bool
	TargetNonLoopback bool
}

// Config holds the parsed and validated CLI configuration.
type Config struct {
	ConfigPath       string
	SaveConfigPath   string
	ProfileName      string
	Hostname         string
	HostnameExplicit bool
	StateDir         string
	HTTPForwards     []HTTPForward
	TCPForwards      []TCPForward
	ExposeForwards   []ExposeForward
	ProxyAddr        string
	ProxyNonLoopback bool
	ProxyUser        string
	ProxyPass        string
	ExitNode         string
	ExitNodeExplicit bool
	ListPeers        bool
	PingTarget       string
	UI               bool
	UIPort           int
	UIListenAddr     string
	Desktop          bool
	NoTray           bool
	AtSignIn         bool
	Autostart        string
	ProxyEnv         bool
	RewriteOrigin    bool
	PreserveHost     bool
	Private          bool
	OpenBrowser      bool
	Verbose          bool
	Warnings         []string
}

// HasListeners reports whether any forwarding, reverse expose, or proxy listeners are configured.
func (c *Config) HasListeners() bool {
	return len(c.HTTPForwards) > 0 || len(c.TCPForwards) > 0 || len(c.ExposeForwards) > 0 || c.ProxyAddr != ""
}

// BoundListeners holds pre-bound TCP listeners for every configured service.
type BoundListeners struct {
	HTTP  []net.Listener
	TCP   []net.Listener
	Proxy net.Listener
	UI    net.Listener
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
	if b.UI != nil {
		_ = b.UI.Close()
		b.UI = nil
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
		configPathRaw  string
		profileNameRaw string
		hostname       string
		stateDir       string
		httpSpecs      stringSlice
		tcpSpecs       stringSlice
		exposeSpecs    stringSlice
		exposeTLSSpecs stringSlice
		proxyRaw       string
		proxyUser      string
		proxyPass      string
		exitNodeRaw    string
		listPeers      bool
		pingTargetRaw  string
		uiMode         bool
		uiPort         int
		desktopMode    bool
		noTray         bool
		atSignIn       bool
		autostartRaw   string
		proxyEnv       bool
		rewriteOrigin  bool
		preserveHost   bool
		privateMode    bool
		openBrowser    bool
		verbose        bool
	)

	fs.StringVar(&configPathRaw, "config", "", "Path to JSON config file (default: per-user taildock/config.json; pass \"\" to disable)")
	fs.StringVar(&profileNameRaw, "profile", "", "Named profile from config file to load (overrides config \"default\"; pass \"\" to disable)")
	fs.StringVar(&hostname, "hostname", "", "Tailscale node name for this userspace bridge (default: <host>-taildock, or 'taildock' with -private)")
	fs.StringVar(&stateDir, "state-dir", defaultStateDir(getenv, userConfigDir), "Directory to persist Tailscale login state")
	fs.Var(&httpSpecs, "http", "HTTP/HTTPS+WebSocket reverse proxy: [localPort=]http(s)://tailnet-host[:port] (repeatable)")
	fs.Var(&tcpSpecs, "tcp", "Raw TCP port forward: localPort=tailnet-host:port (repeatable)")
	fs.Var(&exposeSpecs, "expose", "Expose a local service onto the tailnet over TCP: [remotePort=]target (default target host 127.0.0.1, repeatable)")
	fs.Var(&exposeTLSSpecs, "expose-tls", "Expose a local service onto the tailnet with Tailscale HTTPS TLS: [remotePort=]target (default target host 127.0.0.1, repeatable)")
	fs.StringVar(&proxyRaw, "proxy", "", "Local combined SOCKS5 + HTTP/HTTPS proxy address (e.g. 127.0.0.1:1055; pass \"\" to disable)")
	fs.StringVar(&proxyUser, "proxy-user", "", "Optional username for SOCKS5 and HTTP proxy authentication (requires -proxy-pass)")
	fs.StringVar(&proxyPass, "proxy-pass", "", "Optional password for SOCKS5 and HTTP proxy authentication (requires -proxy-user)")
	fs.StringVar(&exitNodeRaw, "exit-node", "", "Route outbound traffic through a tailnet exit node (peer IP, MagicDNS name, hostname, or auto:any; pass \"\" to clear)")
	fs.BoolVar(&listPeers, "peers", false, "Print reachable tailnet peers with OS, route, and shared status (exits immediately if no listeners are requested)")
	fs.StringVar(&pingTargetRaw, "ping", "", "Ping a tailnet peer by IP, MagicDNS name, or hostname and report direct/DERP latency (exits immediately if no listeners are requested)")
	fs.BoolVar(&uiMode, "ui", false, "Start the local dashboard and control API on 127.0.0.1:<ui-port> for live tunnel management (opt-in; disables implicit default proxy)")
	fs.IntVar(&uiPort, "ui-port", DefaultUIPort, "Loopback port for the -ui control server on 127.0.0.1 (0 picks an ephemeral port)")
	fs.BoolVar(&desktopMode, "desktop", false, "Start desktop companion mode with the local dashboard and system tray (implies -ui; disables implicit default proxy)")
	fs.BoolVar(&noTray, "no-tray", false, "Suppress the system tray icon in desktop mode")
	fs.BoolVar(&atSignIn, "at-sign-in", false, "Silent startup at user sign-in (requires an explicit valid saved -profile)")
	fs.BoolVar(&proxyEnv, "proxy-env", false, "Print proxy environment assignments for one shell command and exit")
	fs.StringVar(&autostartRaw, "autostart", "", "Configure per-user sign-in autostart: enable, disable, or systemd (enable/systemd require an explicit valid saved -profile)")
	fs.BoolVar(&rewriteOrigin, "rewrite-origin", true, "Rewrite Origin header on -http reverse proxies to match upstream")
	fs.BoolVar(&preserveHost, "preserve-host", false, "Preserve incoming Host header on -http reverse proxies instead of rewriting it to the upstream host")
	fs.BoolVar(&privateMode, "private", false, "Privacy / relay-only mode: force DERP relays, omit LAN IPs, disable UPnP/NAT-PMP, scrub host metadata")
	fs.BoolVar(&openBrowser, "open", false, "Automatically open the first-run login URL in the default browser")
	fs.BoolVar(&verbose, "verbose", false, "Print verbose tsnet debug logs")

	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "taildock: portable, zero-admin userspace client for Tailscale\n\n")
		fmt.Fprintf(out, "Examples:\n")
		fmt.Fprintf(out, "  taildock -peers\n")
		fmt.Fprintf(out, "  taildock -ping friend-host\n")
		fmt.Fprintf(out, "  taildock -profile work\n")
		fmt.Fprintf(out, "  taildock -open -http 3774=http://friend-host:3773\n")
		fmt.Fprintf(out, "  taildock -preserve-host -http 3774=https://friend-host.tailxxxx.ts.net\n")
		fmt.Fprintf(out, "  taildock -tcp 2222=100.x.y.z:22\n")
		fmt.Fprintf(out, "  taildock -proxy 127.0.0.1:1055\n")
		fmt.Fprintf(out, "  taildock -proxy 127.0.0.1:1055 -proxy-user alice -proxy-pass secret\n")
		fmt.Fprintf(out, "  taildock -expose 8080=127.0.0.1:3000\n")
		fmt.Fprintf(out, "  taildock -expose-tls 443=127.0.0.1:3000\n")
		fmt.Fprintf(out, "  taildock -exit-node home-exit -proxy 127.0.0.1:1055\n")
		fmt.Fprintf(out, "  taildock -private -http 3774=https://friend-host.tailxxxx.ts.net\n\n")
		fmt.Fprint(out, "  -version\n    \tPrint build version and exit (use alone)\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, errors.New("unexpected positional arguments")
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	var autostart string
	if setFlags["autostart"] {
		autostart = strings.ToLower(strings.TrimSpace(autostartRaw))
		switch autostart {
		case "enable", "disable", "systemd":
		default:
			return nil, fmt.Errorf("invalid -autostart %q: expected enable, disable, or systemd", autostartRaw)
		}
	}

	var pingTarget string
	if setFlags["ping"] {
		pingTarget = strings.TrimSpace(pingTargetRaw)
		if pingTarget == "" {
			return nil, errors.New("invalid -ping: must specify a peer hostname or Tailscale IP")
		}
	}

	if uiPort < 0 || uiPort > 65535 {
		return nil, fmt.Errorf("invalid -ui-port %d: port out of range (0-65535)", uiPort)
	}

	if desktopMode {
		uiMode = true
	}

	diagMode := listPeers || pingTarget != ""
	if proxyEnv && (autostart != "" || atSignIn || diagMode || uiMode) {
		return nil, errors.New("-proxy-env cannot be combined with startup, dashboard or diagnostic modes")
	}
	if autostart != "" {
		if atSignIn {
			return nil, errors.New("-autostart cannot be combined with -at-sign-in")
		}
		if diagMode {
			return nil, errors.New("-autostart cannot be combined with -peers or -ping")
		}
	}
	if atSignIn && diagMode {
		return nil, errors.New("-at-sign-in cannot be combined with -peers or -ping")
	}

	// Allow disabling autostart even when the saved config file is missing or broken.
	if autostart == "disable" {
		cfg := &Config{
			Desktop:   desktopMode,
			NoTray:    noTray,
			Autostart: autostart,
			UI:        uiMode,
			UIPort:    uiPort,
			Verbose:   verbose,
		}
		if uiMode {
			cfg.UIListenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(uiPort))
		}
		return cfg, nil
	}

	requireExplicitProfile := atSignIn || autostart == "enable" || autostart == "systemd"
	if requireExplicitProfile {
		if !setFlags["profile"] || strings.TrimSpace(profileNameRaw) == "" {
			if autostart != "" {
				return nil, fmt.Errorf("-autostart %s requires an explicit saved -profile", autostart)
			}
			return nil, errors.New("-at-sign-in requires an explicit saved -profile")
		}
	}

	loadedConfigPath, saveConfigPath, activeProfileName, activeProfile, err := resolveProfile(
		setFlags["config"], configPathRaw,
		setFlags["profile"], profileNameRaw,
		getenv, userConfigDir,
	)
	if err != nil {
		return nil, err
	}
	if requireExplicitProfile {
		if loadedConfigPath == "" || activeProfile == nil || activeProfileName == "" {
			if autostart != "" {
				return nil, fmt.Errorf("-autostart %s requires an explicit valid saved -profile", autostart)
			}
			return nil, errors.New("-at-sign-in requires an explicit valid saved -profile")
		}
		if err := ValidateProfile(*activeProfile); err != nil {
			return nil, fmt.Errorf("invalid profile %q: %w", activeProfileName, err)
		}
	}

	// Diagnostics-only invocations (-peers or -ping) inherit node identity and
	// connection settings from the active profile, but never inherit implicit
	// profile listeners or exit-node mutations so diagnostic checks cannot
	// unexpectedly bind local ports or start reverse -expose shares.
	outbound := len(httpSpecs) > 0 || len(tcpSpecs) > 0 || proxyRaw != ""

	hostnameExplicit := setFlags["hostname"]
	exitNodeExplicit := setFlags["exit-node"]
	proxyExplicit := setFlags["proxy"]

	if activeProfile != nil {
		if !setFlags["hostname"] && activeProfile.Hostname != nil {
			hostname = *activeProfile.Hostname
			hostnameExplicit = true
		}
		if !setFlags["state-dir"] && activeProfile.StateDir != nil {
			stateDir = *activeProfile.StateDir
		}
		if !setFlags["rewrite-origin"] && activeProfile.RewriteOrigin != nil {
			rewriteOrigin = *activeProfile.RewriteOrigin
		}
		if !setFlags["preserve-host"] && activeProfile.PreserveHost != nil {
			preserveHost = *activeProfile.PreserveHost
		}
		if !setFlags["private"] && activeProfile.Private != nil {
			privateMode = *activeProfile.Private
		}
		if !setFlags["open"] && activeProfile.Open != nil {
			openBrowser = *activeProfile.Open
		}
		if !setFlags["verbose"] && activeProfile.Verbose != nil {
			verbose = *activeProfile.Verbose
		}

		if !diagMode {
			if !setFlags["http"] && activeProfile.HTTP != nil {
				httpSpecs = append(stringSlice(nil), (*activeProfile.HTTP)...)
			}
			if !setFlags["tcp"] && activeProfile.TCP != nil {
				tcpSpecs = append(stringSlice(nil), (*activeProfile.TCP)...)
			}
			if !setFlags["expose"] && activeProfile.Expose != nil {
				exposeSpecs = append(stringSlice(nil), (*activeProfile.Expose)...)
			}
			if !setFlags["expose-tls"] && activeProfile.ExposeTLS != nil {
				exposeTLSSpecs = append(stringSlice(nil), (*activeProfile.ExposeTLS)...)
			}
			if !setFlags["proxy"] && activeProfile.Proxy != nil {
				proxyRaw = *activeProfile.Proxy
				proxyExplicit = true
			}
		}
		// Diagnostic output must not change the credentials or route of an
		// explicitly requested proxy, even when profile listeners are skipped.
		if proxyRaw != "" || (!diagMode && !setFlags["proxy"]) {
			if !setFlags["proxy-user"] && activeProfile.ProxyUser != nil {
				proxyUser = *activeProfile.ProxyUser
			}
			if !setFlags["proxy-pass"] && activeProfile.ProxyPass != nil {
				proxyPass = *activeProfile.ProxyPass
			}
		}
		if (!diagMode || outbound) && !exitNodeExplicit && activeProfile.ExitNode != nil {
			exitNodeRaw = *activeProfile.ExitNode
			exitNodeExplicit = true
		}
	}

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

	exitNode := strings.TrimSpace(exitNodeRaw)
	if exitNodeExplicit && exitNodeRaw != "" && exitNode == "" {
		return nil, errors.New("invalid -exit-node: must not be whitespace-only (pass \"\" to clear)")
	}

	if proxyRaw != "" && strings.TrimSpace(proxyRaw) == "" {
		return nil, errors.New("invalid -proxy: must not be whitespace-only (pass \"\" to disable)")
	}

	cfg := &Config{
		ConfigPath:       loadedConfigPath,
		SaveConfigPath:   saveConfigPath,
		ProfileName:      activeProfileName,
		Hostname:         hostname,
		HostnameExplicit: hostnameExplicit,
		StateDir:         stateDir,
		ExitNode:         exitNode,
		ExitNodeExplicit: exitNodeExplicit,
		ListPeers:        listPeers,
		PingTarget:       pingTarget,
		UI:               uiMode,
		UIPort:           uiPort,
		Desktop:          desktopMode,
		NoTray:           noTray,
		AtSignIn:         atSignIn,
		Autostart:        autostart,
		ProxyEnv:         proxyEnv,
		RewriteOrigin:    rewriteOrigin,
		PreserveHost:     preserveHost,
		Private:          privateMode,
		OpenBrowser:      openBrowser,
		Verbose:          verbose,
	}
	if uiMode {
		cfg.UIListenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(uiPort))
	}

	if !proxyExplicit && len(httpSpecs) == 0 && len(tcpSpecs) == 0 && len(exposeSpecs) == 0 && len(exposeTLSSpecs) == 0 && strings.TrimSpace(proxyRaw) == "" && !diagMode && !uiMode && !atSignIn && autostart == "" {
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

	if cfg.UI {
		if err := registerAddr("-ui", cfg.UIListenAddr); err != nil {
			return nil, err
		}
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

	seenExposePorts := make(map[string]string)
	registerExpose := func(kind string, exp ExposeForward) error {
		if prev, exists := seenExposePorts[exp.RemotePort]; exists {
			return fmt.Errorf("duplicate tailnet expose port %s (already used by %s)", exp.RemotePort, prev)
		}
		seenExposePorts[exp.RemotePort] = kind
		if exp.TargetNonLoopback {
			cfg.Warnings = append(cfg.Warnings, NonLoopbackExposeWarning(kind, exp.TargetAddr))
		}
		cfg.ExposeForwards = append(cfg.ExposeForwards, exp)
		return nil
	}

	for _, spec := range exposeSpecs {
		exp, err := ParseExposeMapping(spec, false)
		if err != nil {
			return nil, fmt.Errorf("invalid -expose %q: %w", spec, err)
		}
		if err := registerExpose("-expose", exp); err != nil {
			return nil, err
		}
	}

	for _, spec := range exposeTLSSpecs {
		exp, err := ParseExposeMapping(spec, true)
		if err != nil {
			return nil, fmt.Errorf("invalid -expose-tls %q: %w", spec, err)
		}
		if err := registerExpose("-expose-tls", exp); err != nil {
			return nil, err
		}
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

	if err := ValidateProxyAuth(proxyUser, proxyPass, cfg.ProxyAddr != ""); err != nil {
		return nil, err
	}
	cfg.ProxyUser = proxyUser
	cfg.ProxyPass = proxyPass

	return cfg, nil
}

func resolveProfile(
	configExplicit bool, configPathRaw string,
	profileExplicit bool, profileNameRaw string,
	getenv func(string) string,
	userConfigDir func() (string, error),
) (configPath, saveConfigPath, profileName string, profile *Profile, err error) {
	if configExplicit && configPathRaw != "" && strings.TrimSpace(configPathRaw) == "" {
		return "", "", "", nil, errors.New(`invalid -config: must not be whitespace-only (pass "" to disable)`)
	}
	if profileExplicit && profileNameRaw != "" && strings.TrimSpace(profileNameRaw) == "" {
		return "", "", "", nil, errors.New(`invalid -profile: must not be whitespace-only (pass "" to disable)`)
	}

	cfgPath := strings.TrimSpace(configPathRaw)
	profName := strings.TrimSpace(profileNameRaw)

	// Explicitly disabled config loading via -config "".
	if configExplicit && cfgPath == "" {
		if profName != "" {
			return "", "", "", nil, fmt.Errorf("profile %q cannot be loaded when -config is empty", profName)
		}
		return "", "", "", nil, nil
	}

	if !configExplicit {
		cfgPath = defaultConfigPath(getenv, userConfigDir)
		if profileExplicit && profName == "" {
			return "", cfgPath, "", nil, nil
		}
		if cfgPath == "" {
			if profName != "" {
				return "", "", "", nil, fmt.Errorf("profile %q requested, but no user config directory is available (specify -config)", profName)
			}
			return "", "", "", nil, nil
		}
	}

	cf, err := LoadConfigFile(cfgPath)
	if err != nil {
		if !configExplicit && profName == "" && errors.Is(err, os.ErrNotExist) {
			return "", cfgPath, "", nil, nil
		}
		return "", "", "", nil, err
	}

	selected := cf.Default
	if profileExplicit {
		selected = profName
	}
	if selected == "" {
		return cfgPath, cfgPath, "", nil, nil
	}
	p, err := lookupProfile(cf, selected)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("config %s: %w", cfgPath, err)
	}
	return cfgPath, cfgPath, selected, &p, nil
}

// ValidateProxyAuth validates optional SOCKS5/HTTP proxy credentials.
func ValidateProxyAuth(user, pass string, hasProxy bool) error {
	authRequested := user != "" || pass != ""
	if !authRequested {
		return nil
	}
	if !hasProxy {
		return errors.New("-proxy-user and -proxy-pass require an active -proxy listener")
	}
	if user == "" || pass == "" {
		return errors.New("-proxy-user and -proxy-pass must both be non-empty when enabling proxy authentication")
	}
	if strings.ContainsRune(user, ':') {
		return errors.New("invalid -proxy-user: must not contain ':'")
	}
	if strings.ContainsAny(user, "\r\n") {
		return errors.New("invalid -proxy-user: must not contain control characters")
	}
	if strings.ContainsAny(pass, "\r\n") {
		return errors.New("invalid -proxy-pass: must not contain control characters")
	}
	if len(user) > 255 {
		return errors.New("invalid -proxy-user: must not exceed 255 bytes")
	}
	if len(pass) > 255 {
		return errors.New("invalid -proxy-pass: must not exceed 255 bytes")
	}
	return nil
}

// NonLoopbackWarning formats a warning when a listener explicitly binds a non-loopback interface.
func NonLoopbackWarning(kind, addr string) string {
	return fmt.Sprintf("WARNING: %s listener %s binds a non-loopback address and exposes tailnet access to your local network", kind, addr)
}

// NonLoopbackExposeWarning formats a warning when an -expose target is not a loopback address.
func NonLoopbackExposeWarning(kind, targetAddr string) string {
	return fmt.Sprintf("WARNING: %s target %s is a non-loopback address and exposes that host to your tailnet", kind, targetAddr)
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

// ListenAddrsConflict reports whether two normalized local listen addresses
// would conflict on the same interface/port or via a wildcard bind on the same
// IP family and port. Ephemeral ":0" addresses never statically conflict.
func ListenAddrsConflict(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil || portA == "0" || portB == "0" || portA != portB {
		return false
	}
	if canonicalListenKey(hostA, portA) == canonicalListenKey(hostB, portB) {
		return true
	}
	if addrFamily(hostA) == addrFamily(hostB) && (isWildcardHost(hostA) || isWildcardHost(hostB)) {
		return true
	}
	return false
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
	return err == nil && ip.Unmap().IsUnspecified()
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

// ParseExposeMapping parses and validates an -expose or -expose-tls spec:
// "[remotePort=]localTarget". Bare ports and ":port" targets default to
// 127.0.0.1:<port>, and omitting remotePort reuses the target's port.
func ParseExposeMapping(spec string, useTLS bool) (ExposeForward, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ExposeForward{}, errors.New("mapping is empty")
	}

	var remoteRaw, targetRaw string
	if left, right, hasEq := strings.Cut(spec, "="); hasEq {
		remoteRaw = strings.TrimSpace(left)
		targetRaw = strings.TrimSpace(right)
		if remoteRaw == "" {
			return ExposeForward{}, fmt.Errorf("missing tailnet remote port in %q", spec)
		}
		if targetRaw == "" {
			return ExposeForward{}, fmt.Errorf("missing local target in %q", spec)
		}
	} else {
		targetRaw = spec
	}

	targetAddr, targetPort, nonLoopback, err := normalizeExposeTarget(targetRaw)
	if err != nil {
		return ExposeForward{}, err
	}

	remotePort := targetPort
	if remoteRaw != "" {
		p := strings.TrimPrefix(remoteRaw, ":")
		if strings.Contains(p, ":") {
			return ExposeForward{}, fmt.Errorf("invalid tailnet remote port %q: must be a port number without host", remoteRaw)
		}
		remotePort, err = normalizePort(p, false)
		if err != nil {
			return ExposeForward{}, fmt.Errorf("invalid tailnet remote port %q: %w", remoteRaw, err)
		}
	}

	return ExposeForward{
		RemotePort:        remotePort,
		ListenAddr:        ":" + remotePort,
		TargetAddr:        targetAddr,
		TLS:               useTLS,
		TargetNonLoopback: nonLoopback,
	}, nil
}

func normalizeExposeTarget(raw string) (addr, port string, nonLoopback bool, err error) {
	addr, nonLoopback, err = NormalizeListenAddr(raw)
	if err != nil {
		return "", "", false, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "0" || isWildcardHost(host) {
		return "", "", false, fmt.Errorf("invalid expose target %q: specify a host and nonzero port", raw)
	}
	return addr, port, nonLoopback, nil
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
		if err := VerifyLoopbackBind(ln, fwd.NonLoopback, "-http", fwd.ListenAddr); err != nil {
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
		if err := VerifyLoopbackBind(ln, fwd.NonLoopback, "-tcp", fwd.ListenAddr); err != nil {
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
		if err := VerifyLoopbackBind(ln, cfg.ProxyNonLoopback, "-proxy", cfg.ProxyAddr); err != nil {
			_ = ln.Close()
			bound.CloseAll()
			return nil, err
		}
		bound.Proxy = ln
	}

	if cfg.UI {
		ln, err := listenFn("tcp4", cfg.UIListenAddr)
		if err != nil {
			bound.CloseAll()
			return nil, fmt.Errorf("pre-bind -ui %s: %w", cfg.UIListenAddr, err)
		}
		if err := VerifyIPv4LoopbackBind(ln, "-ui", cfg.UIListenAddr); err != nil {
			_ = ln.Close()
			bound.CloseAll()
			return nil, err
		}
		bound.UI = ln
	}

	return bound, nil
}

// VerifyIPv4LoopbackBind ensures a bound listener resolved strictly to IPv4
// 127.0.0.1 (required for the localhost control API).
func VerifyIPv4LoopbackBind(ln net.Listener, kind, configuredAddr string) error {
	if ln == nil {
		return nil
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil {
		return fmt.Errorf("pre-bind %s %s did not resolve to an IPv4 loopback TCP address", kind, configuredAddr)
	}
	ip4 := tcpAddr.IP.To4()
	if ip4 == nil || !ip4.Equal(net.IPv4(127, 0, 0, 1)) {
		return fmt.Errorf("pre-bind %s %s resolved to %s; control listener must bind strictly to 127.0.0.1", kind, configuredAddr, tcpAddr.String())
	}
	return nil
}

func VerifyLoopbackBind(ln net.Listener, allowNonLoopback bool, kind, configuredAddr string) error {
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
