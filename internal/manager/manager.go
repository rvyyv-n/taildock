package manager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/ipn/ipnstate"

	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/forward"
	"github.com/rvyyv-n/taildock/internal/node"
	"github.com/rvyyv-n/taildock/internal/proxy"
)

const (
	defaultStatusTimeout = 5 * time.Second
	maxPingCount         = 10
)

// Options configures a runtime Manager.
type Options struct {
	PAC                       PACRegistration
	Hostname                  string
	Private                   bool
	DefaultRewriteOrigin      bool
	DefaultPreserveHost       bool
	ActiveProfile             string
	SaveConfigPath            string
	UIListenAddr              string
	EventCapacity             int
	ShutdownTimeout           time.Duration
	ListenFn                  func(network, address string) (net.Listener, error)
	Logf                      func(format string, args ...any)
	AllowLoopbackProxyTargets bool
}

type ruleConfig struct {
	Type          RuleType
	ListenAddr    string
	Target        string
	TargetURL     *url.URL
	RemotePort    string
	TLS           bool
	PreserveHost  bool
	RewriteOrigin bool
	ProxyUser     string
	ProxyPass     string
	NonLoopback   bool
	Warnings      []string
}

type runInstance struct {
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	boundAddr string
	startedAt time.Time
}

type managedRule struct {
	id        string
	cfg       ruleConfig
	metrics   *forward.Metrics
	inst      *runInstance
	lastError string
}

// Manager owns the live tunnel lifecycle, exit-node selection, bounded event
// ring, and explicit profile persistence for a single taildock session.
//
// Lock ordering: mu -> stateMu -> events.mu (each leaf lock never acquires an
// outer lock). Data-plane workers only touch atomic Metrics and events.mu, so
// stopping a rule while holding mu can never deadlock.
type Manager struct {
	opts Options

	mu                sync.Mutex
	rules             []*managedRule
	ruleByID          map[string]*managedRule
	nextID            uint64
	activeProfile     string
	exitNode          ExitNodeSnapshot
	shuttingDown      bool
	pacScript         atomic.Pointer[string]
	pacClosed         bool
	pacRestorePending bool

	stateMu   sync.RWMutex
	phase     string // "starting", "needs_login", "running", "stopped"
	ready     bool
	authURL   string
	backend   NodeBackend
	transport *http.Transport

	startupWarn string

	events *EventRing
}

// New creates a Manager in the pre-ready "starting" state.
func New(opts Options) *Manager {
	if opts.ListenFn == nil {
		opts.ListenFn = net.Listen
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = forward.DefaultShutdownTimeout
	}
	return &Manager{
		opts:          opts,
		ruleByID:      make(map[string]*managedRule),
		activeProfile: opts.ActiveProfile,
		phase:         "starting",
		events:        NewEventRing(opts.EventCapacity),
	}
}

// SetAuthURL records the latest interactive Tailscale login URL reported via
// node.NewUserLogf's OnAuthURL callback while waiting for srv.Up to finish or
// when re-authentication is required later in a session. The login link is
// exposed exclusively through authenticated Status() and never written into
// the event ring.
func (m *Manager) SetAuthURL(authURL string) {
	authURL = strings.TrimSpace(authURL)
	if authURL == "" {
		return
	}
	m.stateMu.Lock()
	if m.phase != "stopped" {
		m.authURL = authURL
		if !m.ready {
			m.phase = "needs_login"
		}
	}
	m.stateMu.Unlock()
	m.events.Record("info", "lifecycle", "", "Tailscale authentication required")
}

// AttachNodeAndStartInitial transitions the manager to ready once tsnet is up,
// applies initial exit-node configuration, binds any initial tailnet expose
// listeners, and starts all initial rules from cfg/bound. If any step fails,
// partial startup is unwound in reverse order and the manager stays unready.
func (m *Manager) AttachNodeAndStartInitial(
	ctx context.Context,
	backend NodeBackend,
	transport *http.Transport,
	initialStatus *ipnstate.Status,
	cfg *config.Config,
	bound *config.BoundListeners,
) error {
	if backend == nil {
		return fmt.Errorf("%w: backend is nil", ErrValidation)
	}
	if transport == nil {
		transport = node.NewHTTPTransport(backend)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.shuttingDown {
		return ErrShuttingDown
	}

	// Open tailnet-only expose listeners before starting any goroutines.
	var exposeListeners []net.Listener
	if cfg != nil && len(cfg.ExposeForwards) > 0 {
		specs := make([]node.ExposeListenSpec, len(cfg.ExposeForwards))
		for i, exp := range cfg.ExposeForwards {
			specs[i] = node.ExposeListenSpec{
				ListenAddr: exp.ListenAddr,
				TLS:        exp.TLS,
			}
		}
		var err error
		exposeListeners, err = node.BindExposeListeners(specs, backend)
		if err != nil {
			return err
		}
	}
	closeUnusedExpose := func(from int) {
		for i := from; i < len(exposeListeners); i++ {
			if exposeListeners[i] != nil {
				_ = exposeListeners[i].Close()
				exposeListeners[i] = nil
			}
		}
	}

	// Clear stale routes even when the first listener will be added later.
	var exitSnap ExitNodeSnapshot
	if cfg != nil {
		res, err := node.ConfigureExitNode(ctx, backend, initialStatus, node.ExitNodeConfig{
			Target:   cfg.ExitNode,
			Explicit: cfg.ExitNodeExplicit,
		})
		if err != nil {
			closeUnusedExpose(0)
			return fmt.Errorf("configure exit node: %w", err)
		}
		exitSnap = exitSnapshotFromResult(cfg.ExitNode, res)
		if res.Warning != "" {
			m.events.Record("warn", "lifecycle", "", res.Warning)
		}
	}

	// Temporarily bind backend/transport so startRuleLocked can launch workers.
	m.stateMu.Lock()
	m.backend = backend
	m.transport = transport
	m.startupWarn = node.DataPlaneLogWarning(initialStatus)
	m.stateMu.Unlock()

	var started []*managedRule
	rollback := func() {
		for i := len(started) - 1; i >= 0; i-- {
			r := started[i]
			m.stopRuleInstance(r)
			delete(m.ruleByID, r.id)
		}
		if len(started) > 0 {
			m.rules = m.rules[:len(m.rules)-len(started)]
		}
		m.stateMu.Lock()
		m.backend = nil
		m.transport = nil
		m.ready = false
		m.stateMu.Unlock()
	}

	if cfg != nil {
		for i, fwd := range cfg.HTTPForwards {
			var ln net.Listener
			if bound != nil && i < len(bound.HTTP) {
				ln = bound.HTTP[i]
				bound.HTTP[i] = nil
			}
			rc := ruleConfig{
				Type:          RuleHTTP,
				ListenAddr:    fwd.ListenAddr,
				Target:        fwd.RawTarget,
				TargetURL:     cloneURL(fwd.TargetURL),
				PreserveHost:  cfg.PreserveHost,
				RewriteOrigin: cfg.RewriteOrigin,
				NonLoopback:   fwd.NonLoopback,
			}
			if fwd.NonLoopback {
				rc.Warnings = []string{config.NonLoopbackWarning("-http", fwd.ListenAddr)}
			}
			if ln == nil {
				var err error
				ln, err = m.bindLocalListener("-http", rc.ListenAddr, rc.NonLoopback)
				if err != nil {
					closeUnusedExpose(0)
					rollback()
					return err
				}
			}
			r := m.newManagedRuleLocked(rc)
			m.startRuleWithListenerLocked(r, ln, backend, transport)
			started = append(started, r)
		}

		for i, fwd := range cfg.TCPForwards {
			var ln net.Listener
			if bound != nil && i < len(bound.TCP) {
				ln = bound.TCP[i]
				bound.TCP[i] = nil
			}
			rc := ruleConfig{
				Type:        RuleTCP,
				ListenAddr:  fwd.ListenAddr,
				Target:      fwd.TargetAddr,
				NonLoopback: fwd.NonLoopback,
			}
			if fwd.NonLoopback {
				rc.Warnings = []string{config.NonLoopbackWarning("-tcp", fwd.ListenAddr)}
			}
			if ln == nil {
				var err error
				ln, err = m.bindLocalListener("-tcp", rc.ListenAddr, rc.NonLoopback)
				if err != nil {
					closeUnusedExpose(0)
					rollback()
					return err
				}
			}
			r := m.newManagedRuleLocked(rc)
			m.startRuleWithListenerLocked(r, ln, backend, transport)
			started = append(started, r)
		}

		for i, exp := range cfg.ExposeForwards {
			ln := exposeListeners[i]
			exposeListeners[i] = nil
			rc := ruleConfig{
				Type:        RuleExpose,
				ListenAddr:  exp.ListenAddr,
				Target:      exp.TargetAddr,
				RemotePort:  exp.RemotePort,
				TLS:         exp.TLS,
				NonLoopback: exp.TargetNonLoopback,
			}
			if exp.TargetNonLoopback {
				kind := "-expose"
				if exp.TLS {
					kind = "-expose-tls"
				}
				rc.Warnings = []string{config.NonLoopbackExposeWarning(kind, exp.TargetAddr)}
			}
			r := m.newManagedRuleLocked(rc)
			m.startRuleWithListenerLocked(r, ln, backend, transport)
			started = append(started, r)
		}

		if cfg.ProxyAddr != "" {
			var ln net.Listener
			if bound != nil && bound.Proxy != nil {
				ln = bound.Proxy
				bound.Proxy = nil
			}
			rc := ruleConfig{
				Type:        RuleProxy,
				ListenAddr:  cfg.ProxyAddr,
				ProxyUser:   cfg.ProxyUser,
				ProxyPass:   cfg.ProxyPass,
				NonLoopback: cfg.ProxyNonLoopback,
			}
			if cfg.ProxyNonLoopback {
				rc.Warnings = []string{config.NonLoopbackWarning("-proxy", cfg.ProxyAddr)}
			}
			if ln == nil {
				var err error
				ln, err = m.bindLocalListener("-proxy", rc.ListenAddr, rc.NonLoopback)
				if err != nil {
					closeUnusedExpose(len(cfg.ExposeForwards))
					rollback()
					return err
				}
			}
			r := m.newManagedRuleLocked(rc)
			m.startRuleWithListenerLocked(r, ln, backend, transport)
			started = append(started, r)
		}
	}

	m.exitNode = exitSnap

	m.stateMu.Lock()
	m.ready = true
	m.phase = "running"
	m.authURL = ""
	m.stateMu.Unlock()

	m.events.Record("info", "lifecycle", "", fmt.Sprintf("Node connected (%d initial rule(s) active)", len(started)))
	return nil
}

// Shutdown marks the manager shutting down, rejects further mutations, and
// stops and drains every running rule instance before returning.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.shuttingDown {
		return
	}
	m.shuttingDown = true
	if err := m.disablePACLocked(); err != nil {
		m.opts.Logf("restore proxy settings: %v", err)
	}

	m.stateMu.Lock()
	m.ready = false
	m.phase = "stopped"
	m.authURL = ""
	m.stateMu.Unlock()

	// Cancel all running instances first so they drain concurrently, then join
	// every WaitGroup before returning.
	var toWait []*runInstance
	for _, r := range m.rules {
		if r.inst != nil {
			r.inst.cancel()
			toWait = append(toWait, r.inst)
			r.inst = nil
		}
	}
	for _, inst := range toWait {
		inst.wg.Wait()
	}
	m.events.Record("info", "lifecycle", "", "Manager shutdown complete")
}

// Status returns an authenticated status snapshot that works before srv.Up
// finishes (reporting auth_url during login) and switches to live node data
// once connected.
func (m *Manager) Status(ctx context.Context) StatusSnapshot {
	m.stateMu.RLock()
	phase := m.phase
	ready := m.ready
	authURL := m.authURL
	backend := m.backend
	startupWarn := m.startupWarn
	m.stateMu.RUnlock()

	m.mu.Lock()
	routing, _ := m.pacStatusLocked()
	activeProfile := m.activeProfile
	exitSnap := m.exitNode
	summary := TunnelSummarySnapshot{Total: len(m.rules)}
	for _, r := range m.rules {
		if r.inst != nil {
			summary.Running++
		} else {
			summary.Stopped++
		}
	}
	m.mu.Unlock()

	snap := StatusSnapshot{
		PAC:          routing,
		PreserveHost: m.opts.DefaultPreserveHost, RewriteOrigin: m.opts.DefaultRewriteOrigin,
		State:    phase,
		Ready:    ready,
		AuthURL:  authURL,
		Hostname: m.opts.Hostname,
		Private:  m.opts.Private,
		Profile: ProfileStatusSnapshot{
			Active:  activeProfile,
			CanSave: m.opts.SaveConfigPath != "",
		},
		Tunnels: summary,
		Warning: startupWarn,
	}

	if exitSnap.Target != "" || exitSnap.Auto != "" || exitSnap.PeerIP != "" || exitSnap.PeerDNS != "" {
		cp := exitSnap
		snap.ExitNode = &cp
	}

	if !ready || backend == nil {
		return snap
	}

	statusCtx, cancel := context.WithTimeout(ctx, defaultStatusTimeout)
	defer cancel()
	live, err := backend.Status(statusCtx)
	if err != nil {
		snap.State = "reconnecting"
		snap.Warning = fmt.Sprintf("unable to query tailscale status: %v", err)
		return snap
	}
	if live == nil {
		snap.State = "reconnecting"
		return snap
	}

	snap.BackendState = live.BackendState
	switch live.BackendState {
	case "NeedsLogin":
		snap.State = "needs_login"
		if live.AuthURL != "" {
			snap.AuthURL = live.AuthURL
		}
	case "NeedsMachineAuth":
		snap.State = "needs_machine_auth"
		if live.AuthURL != "" {
			snap.AuthURL = live.AuthURL
		}
	case "Running":
		snap.AuthURL = ""
		if authURL != "" {
			m.stateMu.Lock()
			if m.ready && m.authURL == authURL {
				m.authURL = ""
			}
			m.stateMu.Unlock()
		}
		if live.Self != nil && !live.Self.Online {
			snap.State = "reconnecting"
		} else {
			snap.State = "running"
		}
	case "Starting", "NoState":
		snap.State = "reconnecting"
	default:
		if live.BackendState != "" {
			snap.State = strings.ToLower(live.BackendState)
		}
	}

	if len(live.Health) > 0 {
		snap.Health = append([]string(nil), live.Health...)
	}
	if warn := node.DataPlaneLogWarning(live); warn != "" {
		snap.Warning = warn
	}

	var ips []string
	for _, ip := range live.TailscaleIPs {
		ips = append(ips, ip.String())
	}
	if live.Self != nil {
		snap.Self = &SelfSnapshot{
			Name:         live.Self.HostName,
			DNSName:      strings.TrimSuffix(live.Self.DNSName, "."),
			TailscaleIPs: ips,
			Online:       live.Self.Online,
			OS:           live.Self.OS,
		}
	} else if len(ips) > 0 {
		snap.Self = &SelfSnapshot{
			Name:         m.opts.Hostname,
			TailscaleIPs: ips,
		}
	}

	tn := &TailnetSnapshot{}
	if live.CurrentTailnet != nil {
		tn.Name = live.CurrentTailnet.Name
		tn.MagicDNSSuffix = strings.Trim(live.CurrentTailnet.MagicDNSSuffix, ".")
	}
	if tn.MagicDNSSuffix == "" {
		tn.MagicDNSSuffix = strings.Trim(live.MagicDNSSuffix, ".")
	}
	if tn.Name != "" || tn.MagicDNSSuffix != "" {
		snap.Tailnet = tn
	}

	// Reflect live exit-node status if Tailscale reports an active exit node
	// even if it was pre-existing before this UI session.
	if live.ExitNodeStatus != nil && !live.ExitNodeStatus.ID.IsZero() {
		if snap.ExitNode == nil {
			snap.ExitNode = &ExitNodeSnapshot{}
		}
		snap.ExitNode.PeerOnline = live.ExitNodeStatus.Online
		for _, p := range live.Peer {
			if p != nil && p.ID == live.ExitNodeStatus.ID {
				snap.ExitNode.PeerName = p.HostName
				snap.ExitNode.PeerDNS = strings.TrimSuffix(p.DNSName, ".")
				if len(p.TailscaleIPs) > 0 {
					snap.ExitNode.PeerIP = p.TailscaleIPs[0].String()
				}
				if snap.ExitNode.Target == "" {
					if snap.ExitNode.PeerDNS != "" {
						snap.ExitNode.Target = snap.ExitNode.PeerDNS
					} else if snap.ExitNode.PeerName != "" {
						snap.ExitNode.Target = snap.ExitNode.PeerName
					} else {
						snap.ExitNode.Target = snap.ExitNode.PeerIP
					}
				}
				break
			}
		}
	}

	return snap
}

// Peers returns live sorted tailnet peers including exit-node capability.
func (m *Manager) Peers(ctx context.Context) ([]PeerSnapshot, error) {
	backend, err := m.requireReadyBackend()
	if err != nil {
		return nil, err
	}

	statusCtx, cancel := context.WithTimeout(ctx, defaultStatusTimeout)
	defer cancel()
	live, err := backend.Status(statusCtx)
	if err != nil {
		return nil, fmt.Errorf("read tailscale status: %w", err)
	}
	peers := node.ExtractPeers(live)
	out := make([]PeerSnapshot, len(peers))
	for i, p := range peers {
		out[i] = PeerSnapshot{
			ID:             p.ID,
			Name:           p.Name,
			DNS:            p.DNS,
			IP:             p.IP,
			OS:             p.OS,
			Online:         p.Online,
			Active:         p.Active,
			DirectAddr:     p.DirectAddr,
			Relay:          p.Relay,
			PeerRelay:      p.PeerRelay,
			Connection:     p.Connection,
			Shared:         p.Shared,
			Sharee:         p.Sharee,
			ExitNodeOption: p.ExitNodeOption,
			ExitNode:       p.ExitNode,
		}
	}
	return out, nil
}

// Ping runs bounded disco ping probes against target and returns the summary.
func (m *Manager) Ping(ctx context.Context, req PingRequest) (*PingResultSnapshot, error) {
	backend, err := m.requireReadyBackend()
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return nil, fmt.Errorf("%w: target is required", ErrValidation)
	}

	statusCtx, cancel := context.WithTimeout(ctx, defaultStatusTimeout)
	live, err := backend.Status(statusCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("read tailscale status: %w", err)
	}

	if _, _, err := node.ResolvePeerTarget(target, live); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}

	opts := node.PingOptions{
		Count:       node.DefaultPingCount,
		UntilDirect: true,
	}
	if m.opts.Private {
		opts.Count = 1
		opts.UntilDirect = false
	}
	if req.Count > 0 {
		if req.Count > maxPingCount {
			return nil, fmt.Errorf("%w: count must be between 1 and %d", ErrValidation, maxPingCount)
		}
		opts.Count = req.Count
	} else if req.Count < 0 {
		return nil, fmt.Errorf("%w: count must be positive", ErrValidation)
	}
	if req.UntilDirect != nil {
		opts.UntilDirect = *req.UntilDirect
	}

	summary, err := node.PingPeer(ctx, backend, live, target, opts)
	if err != nil {
		return nil, err
	}

	replies := make([]PingReplySnapshot, len(summary.Replies))
	for i, rep := range summary.Replies {
		replies[i] = PingReplySnapshot{
			Attempt:        rep.Attempt,
			IP:             rep.IP,
			NodeIP:         rep.NodeIP,
			NodeName:       rep.NodeName,
			LatencyMS:      float64(rep.Latency) / float64(time.Millisecond),
			Endpoint:       rep.Endpoint,
			PeerRelay:      rep.PeerRelay,
			DERPRegionID:   int(rep.DERPRegionID),
			DERPRegionCode: rep.DERPRegionCode,
			Via:            rep.Via,
			Direct:         rep.Direct,
			TimedOut:       rep.TimedOut,
		}
	}

	return &PingResultSnapshot{
		TargetLabel:  summary.TargetLabel,
		TargetIP:     summary.TargetIP.String(),
		Direct:       summary.Direct,
		SuccessCount: summary.SuccessCount,
		Replies:      replies,
	}, nil
}

// SetExitNode validates and applies a new exit-node selection (or clears it
// when target is empty).
func (m *Manager) SetExitNode(ctx context.Context, target string) (*ExitNodeSnapshot, error) {
	if target != "" && strings.TrimSpace(target) == "" {
		return nil, fmt.Errorf("%w: exit node target must not be whitespace-only", ErrValidation)
	}
	target = strings.TrimSpace(target)

	m.mu.Lock()
	defer m.mu.Unlock()

	backend, err := m.requireReadyLocked()
	if err != nil {
		return nil, err
	}

	statusCtx, cancel := context.WithTimeout(ctx, defaultStatusTimeout)
	live, err := backend.Status(statusCtx)
	cancel()
	if err != nil && target != "" {
		return nil, fmt.Errorf("read tailscale status: %w", err)
	}

	res, err := node.ConfigureExitNode(ctx, backend, live, node.ExitNodeConfig{
		Target:   target,
		Explicit: true,
	})
	if err != nil {
		// Peer lookup / unsupported auto / self-IP errors are client validation errors.
		if isExitNodeValidationError(err) {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		return nil, err
	}

	snap := exitSnapshotFromResult(target, res)
	m.exitNode = snap

	if res.Cleared {
		m.events.Record("info", "lifecycle", "", "Exit node cleared")
	} else if res.Auto != "" {
		m.events.Record("info", "lifecycle", "", "Exit node set to "+res.Auto)
	} else {
		label := res.PeerDNS
		if label == "" {
			label = res.PeerName
		}
		if label == "" {
			label = res.PeerIP
		}
		m.events.Record("info", "lifecycle", "", fmt.Sprintf("Exit node set to %s", label))
	}
	if res.Warning != "" {
		m.events.Record("warn", "lifecycle", "", res.Warning)
	}

	return &snap, nil
}

// ListRules returns value copies of all session rules in creation order.
func (m *Manager) ListRules() []RuleSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]RuleSnapshot, len(m.rules))
	for i, r := range m.rules {
		out[i] = r.snapshot()
	}
	return out
}

// GetRule returns a value copy of a single rule by ID.
func (m *Manager) GetRule(id string) (RuleSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	r, ok := m.ruleByID[id]
	if !ok {
		return RuleSnapshot{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return r.snapshot(), nil
}

// AddRule validates, optionally pre-binds and starts, and registers a new live rule.
func (m *Manager) AddRule(spec RuleSpec) (RuleSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	backend, transport, err := m.requireReadyBackendAndTransportLocked()
	if err != nil {
		return RuleSnapshot{}, err
	}

	rc, err := m.parseRuleSpec(spec, nil)
	if err != nil {
		return RuleSnapshot{}, err
	}

	if rc.Type == RuleProxy && m.hasProxyRuleLocked("") {
		return RuleSnapshot{}, fmt.Errorf("%w: a proxy rule already exists; edit or delete it instead", ErrConflict)
	}

	enabled := true
	if spec.Enabled != nil {
		enabled = *spec.Enabled
	}

	if !enabled {
		r := m.newManagedRuleLocked(rc)
		m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Added stopped %s rule", rc.summary()))
		return r.snapshot(), nil
	}

	if err := m.checkConflictsLocked(rc, ""); err != nil {
		return RuleSnapshot{}, err
	}

	ln, err := m.bindRuleListener(rc, backend)
	if err != nil {
		return RuleSnapshot{}, err
	}

	r := m.newManagedRuleLocked(rc)
	m.startRuleWithListenerLocked(r, ln, backend, transport)
	for _, w := range rc.Warnings {
		m.events.Record("warn", "lifecycle", r.id, w)
	}
	m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Started %s rule on %s", rc.Type, r.inst.boundAddr))
	return r.snapshot(), nil
}

// UpdateRule edits an existing rule live. When the rule is running:
//   - If the new config binds a different port, the new listener is pre-bound
//     before stopping the old listener so bind failures never interrupt traffic.
//   - If the new config binds the same port, the old listener is drained first;
//     if binding the new listener fails, the manager attempts to restore the
//     original listener and reports failed restoration as stopped.
func (m *Manager) UpdateRule(id string, spec RuleSpec) (RuleSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	backend, transport, err := m.requireReadyBackendAndTransportLocked()
	if err != nil {
		return RuleSnapshot{}, err
	}

	r, err := m.mutableRuleLocked(id)
	if err != nil {
		return RuleSnapshot{}, err
	}

	if spec.Type == "" {
		spec.Type = string(r.cfg.Type)
	}
	rc, err := m.parseRuleSpec(spec, &r.cfg)
	if err != nil {
		return RuleSnapshot{}, err
	}
	if rc.Type != r.cfg.Type {
		return RuleSnapshot{}, fmt.Errorf("%w: cannot change rule type from %s to %s", ErrValidation, r.cfg.Type, rc.Type)
	}

	wasRunning := r.inst != nil
	wantRunning := wasRunning
	if spec.Enabled != nil {
		wantRunning = *spec.Enabled
	}

	// Case 1: Target state is stopped.
	if !wantRunning {
		if wasRunning {
			m.stopRuleInstance(r)
		}
		r.cfg = rc
		r.lastError = ""
		m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Updated %s rule (stopped)", rc.summary()))
		return r.snapshot(), nil
	}

	// Target state is running. Verify no conflicts with UI or other running rules.
	if err := m.checkConflictsLocked(rc, r.id); err != nil {
		return RuleSnapshot{}, err
	}

	// Case 2: Currently stopped -> bind and start with new config; leave old config intact on failure.
	if !wasRunning {
		ln, err := m.bindRuleListener(rc, backend)
		if err != nil {
			r.lastError = err.Error()
			m.events.Record("error", "error", r.id, fmt.Sprintf("Failed to start updated %s rule: %v", rc.Type, err))
			return RuleSnapshot{}, err
		}
		r.cfg = rc
		r.lastError = ""
		m.startRuleWithListenerLocked(r, ln, backend, transport)
		for _, w := range rc.Warnings {
			m.events.Record("warn", "lifecycle", r.id, w)
		}
		m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Updated and started %s rule on %s", rc.Type, r.inst.boundAddr))
		return r.snapshot(), nil
	}

	// Case 3: Currently running and staying running.
	oldCfg := r.cfg
	samePort := rulePortsConflict(oldCfg, rc)

	if !samePort {
		// Pre-bind new listener BEFORE stopping the working old listener!
		newLn, err := m.bindRuleListener(rc, backend)
		if err != nil {
			m.events.Record("error", "error", r.id, fmt.Sprintf("Update pre-bind failed (kept previous listener running): %v", err))
			return RuleSnapshot{}, err
		}
		m.stopRuleInstance(r)
		r.cfg = rc
		r.lastError = ""
		m.startRuleWithListenerLocked(r, newLn, backend, transport)
		for _, w := range rc.Warnings {
			m.events.Record("warn", "lifecycle", r.id, w)
		}
		m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Updated %s rule on %s", rc.Type, r.inst.boundAddr))
		return r.snapshot(), nil
	}

	// Same-port replacement: drain first, bind new, and restore original on failure.
	m.stopRuleInstance(r)
	newLn, bindErr := m.bindRuleListener(rc, backend)
	if bindErr == nil {
		r.cfg = rc
		r.lastError = ""
		m.startRuleWithListenerLocked(r, newLn, backend, transport)
		for _, w := range rc.Warnings {
			m.events.Record("warn", "lifecycle", r.id, w)
		}
		m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Reloaded %s rule on %s", rc.Type, r.inst.boundAddr))
		return r.snapshot(), nil
	}

	// Bind failed; attempt to restore original listener.
	restoreLn, restoreErr := m.bindRuleListener(oldCfg, backend)
	if restoreErr != nil {
		r.lastError = fmt.Sprintf("update bind failed (%v); restore also failed (%v); rule stopped", bindErr, restoreErr)
		m.events.Record("error", "error", r.id, r.lastError)
		return r.snapshot(), fmt.Errorf("%w: %s", ErrRestoreFailed, r.lastError)
	}

	r.cfg = oldCfg
	m.startRuleWithListenerLocked(r, restoreLn, backend, transport)
	r.lastError = bindErr.Error()
	m.events.Record("warn", "error", r.id, fmt.Sprintf("Update failed (%v); restored previous listener", bindErr))
	return RuleSnapshot{}, bindErr
}

// StartRule starts a stopped rule (idempotent if already running).
func (m *Manager) StartRule(id string) (RuleSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	backend, transport, err := m.requireReadyBackendAndTransportLocked()
	if err != nil {
		return RuleSnapshot{}, err
	}

	r, ok := m.ruleByID[id]
	if !ok {
		return RuleSnapshot{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if r.inst != nil {
		return r.snapshot(), nil
	}

	if err := m.checkConflictsLocked(r.cfg, r.id); err != nil {
		r.lastError = err.Error()
		return RuleSnapshot{}, err
	}

	ln, err := m.bindRuleListener(r.cfg, backend)
	if err != nil {
		r.lastError = err.Error()
		m.events.Record("error", "error", r.id, fmt.Sprintf("Failed to start %s rule: %v", r.cfg.Type, err))
		return RuleSnapshot{}, err
	}

	r.lastError = ""
	m.startRuleWithListenerLocked(r, ln, backend, transport)
	m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Started %s rule on %s", r.cfg.Type, r.inst.boundAddr))
	return r.snapshot(), nil
}

// StopRule stops a running rule and waits for active connections to drain
// (idempotent if already stopped).
func (m *Manager) StopRule(id string) (RuleSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, err := m.requireReadyLocked(); err != nil {
		return RuleSnapshot{}, err
	}

	r, err := m.mutableRuleLocked(id)
	if err != nil {
		return RuleSnapshot{}, err
	}
	if r.inst == nil {
		return r.snapshot(), nil
	}

	m.stopRuleInstance(r)
	m.events.Record("info", "lifecycle", r.id, fmt.Sprintf("Stopped %s rule", r.cfg.summary()))
	return r.snapshot(), nil
}

// DeleteRule stops (if running) and deletes a rule from the session.
func (m *Manager) DeleteRule(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, err := m.requireReadyLocked(); err != nil {
		return err
	}

	r, err := m.mutableRuleLocked(id)
	if err != nil {
		return err
	}
	if r.inst != nil {
		m.stopRuleInstance(r)
	}

	delete(m.ruleByID, id)
	for i, existing := range m.rules {
		if existing.id == id {
			m.rules = append(m.rules[:i], m.rules[i+1:]...)
			break
		}
	}
	m.events.Record("info", "lifecycle", id, fmt.Sprintf("Deleted %s rule", r.cfg.summary()))
	return nil
}

// Events returns a filtered copy of the bounded event ring.
func (m *Manager) Events(filter EventFilter) EventSnapshot {
	return m.events.Snapshot(filter)
}

// ListProfiles returns the active profile name, persistence capability, and
// profile names present in the configured config file (if any).
func (m *Manager) ListProfiles() (ProfileListSnapshot, error) {
	m.mu.Lock()
	active := m.activeProfile
	savePath := m.opts.SaveConfigPath
	m.mu.Unlock()

	defName, names, err := config.ListProfileInfo(savePath)
	if err != nil {
		return ProfileListSnapshot{}, err
	}
	if names == nil {
		names = []string{}
	}
	return ProfileListSnapshot{
		Active:   active,
		Default:  defName,
		CanSave:  savePath != "",
		Profiles: names,
	}, nil
}

// SaveProfile snapshots all currently running rules and the active exit-node
// selection into the active profile or a new named profile. Stopped rules stay
// session-only. Never accepts a path from callers and never overwrites a
// different existing profile.
func (m *Manager) SaveProfile(targetProfile string) (*SaveProfileResultSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, err := m.requireReadyLocked(); err != nil {
		return nil, err
	}
	if m.opts.SaveConfigPath == "" {
		return nil, ErrProfileSaveDisabled
	}

	var snap config.ProfileSnapshot
	var counts SavedRuleCounts

	for _, r := range m.rules {
		if r.inst == nil {
			continue // Stopped rules stay available for this session only.
		}
		switch r.cfg.Type {
		case RuleHTTP:
			// The existing profile schema applies these settings to every HTTP rule.
			if snap.PreserveHost != nil && (*snap.PreserveHost != r.cfg.PreserveHost || *snap.RewriteOrigin != r.cfg.RewriteOrigin) {
				return nil, fmt.Errorf("%w: use the same Preserve Host and Rewrite Origin settings on all running HTTP tunnels before saving", ErrValidation)
			}
			snap.PreserveHost, snap.RewriteOrigin = &r.cfg.PreserveHost, &r.cfg.RewriteOrigin
			snap.HTTP = append(snap.HTTP, fmt.Sprintf("%s=%s", r.cfg.ListenAddr, r.cfg.Target))
			counts.HTTP++
		case RuleTCP:
			snap.TCP = append(snap.TCP, fmt.Sprintf("%s=%s", r.cfg.ListenAddr, r.cfg.Target))
			counts.TCP++
		case RuleExpose:
			spec := fmt.Sprintf("%s=%s", r.cfg.RemotePort, r.cfg.Target)
			if r.cfg.TLS {
				snap.ExposeTLS = append(snap.ExposeTLS, spec)
				counts.ExposeTLS++
			} else {
				snap.Expose = append(snap.Expose, spec)
				counts.Expose++
			}
		case RuleProxy:
			snap.Proxy = r.cfg.ListenAddr
			snap.ProxyUser = r.cfg.ProxyUser
			snap.ProxyPass = r.cfg.ProxyPass
			counts.Proxy = true
		}
	}

	snap.ExitNode = m.exitNode.Target

	res, err := config.SaveProfile(config.SaveProfileOptions{
		Path:          m.opts.SaveConfigPath,
		ActiveProfile: m.activeProfile,
		TargetProfile: targetProfile,
		Snapshot:      snap,
	})
	if err != nil {
		if errors.Is(err, config.ErrProfileExists) {
			return nil, fmt.Errorf("%w: %v", ErrConflict, err)
		}
		if isProfileValidationError(err) {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		return nil, err
	}

	m.activeProfile = res.Profile
	m.events.Record("info", "lifecycle", "", fmt.Sprintf("Saved profile %q", res.Profile))

	return &SaveProfileResultSnapshot{
		Profile:    res.Profile,
		Created:    res.Created,
		RulesSaved: counts,
		ExitNode:   snap.ExitNode,
	}, nil
}

// --- Internal helpers ---

func (m *Manager) requireReadyBackend() (NodeBackend, error) {
	m.stateMu.RLock()
	ready := m.ready
	phase := m.phase
	backend := m.backend
	m.stateMu.RUnlock()

	if phase == "stopped" {
		return nil, ErrShuttingDown
	}
	if !ready || backend == nil {
		return nil, ErrNotReady
	}
	return backend, nil
}

func (m *Manager) requireReadyLocked() (NodeBackend, error) {
	if m.shuttingDown {
		return nil, ErrShuttingDown
	}
	m.stateMu.RLock()
	ready := m.ready
	backend := m.backend
	m.stateMu.RUnlock()
	if !ready || backend == nil {
		return nil, ErrNotReady
	}
	return backend, nil
}

func (m *Manager) requireReadyBackendAndTransportLocked() (NodeBackend, *http.Transport, error) {
	if m.shuttingDown {
		return nil, nil, ErrShuttingDown
	}
	m.stateMu.RLock()
	ready := m.ready
	backend := m.backend
	transport := m.transport
	m.stateMu.RUnlock()
	if !ready || backend == nil {
		return nil, nil, ErrNotReady
	}
	return backend, transport, nil
}

func (m *Manager) newManagedRuleLocked(rc ruleConfig) *managedRule {
	m.nextID++
	id := "t" + strconv.FormatUint(m.nextID, 10)
	r := &managedRule{
		id:      id,
		cfg:     rc,
		metrics: &forward.Metrics{},
	}
	m.rules = append(m.rules, r)
	m.ruleByID[id] = r
	return r
}

func (m *Manager) stopRuleInstance(r *managedRule) {
	if r == nil || r.inst == nil {
		return
	}
	inst := r.inst
	r.inst = nil
	inst.cancel()
	inst.wg.Wait()
}

func (m *Manager) startRuleWithListenerLocked(r *managedRule, ln net.Listener, backend NodeBackend, transport *http.Transport) {
	ruleCtx, cancel := context.WithCancel(context.Background())
	inst := &runInstance{
		cancel:    cancel,
		boundAddr: ln.Addr().String(),
		startedAt: time.Now().UTC(),
	}
	if r.cfg.Type == RuleExpose && inst.boundAddr == "" {
		inst.boundAddr = r.cfg.ListenAddr
	}
	r.inst = inst

	ruleID := r.id
	onEvent := func(level, category, msg string) {
		m.events.Record(level, category, ruleID, msg)
	}

	switch r.cfg.Type {
	case RuleHTTP:
		forward.ServeHTTP(ruleCtx, &inst.wg, ln, forward.HTTPOptions{
			ListenAddr:      inst.boundAddr,
			TargetURL:       cloneURL(r.cfg.TargetURL),
			Transport:       transport,
			RewriteOrigin:   r.cfg.RewriteOrigin,
			PreserveHost:    r.cfg.PreserveHost,
			NonLoopback:     r.cfg.NonLoopback,
			ShutdownTimeout: m.opts.ShutdownTimeout,
			Logf:            m.opts.Logf,
			Metrics:         r.metrics,
			OnEvent:         onEvent,
		})
	case RuleTCP:
		forward.ServeTCP(ruleCtx, &inst.wg, ln, forward.TCPOptions{
			ListenAddr: inst.boundAddr,
			TargetAddr: r.cfg.Target,
			Dialer:     backend,
			Logf:       m.opts.Logf,
			Metrics:    r.metrics,
			OnEvent:    onEvent,
			EventLabel: "tcp",
		})
	case RuleExpose:
		forward.ServeExpose(ruleCtx, &inst.wg, ln, forward.ExposeOptions{
			ListenAddr: r.cfg.ListenAddr,
			TargetAddr: r.cfg.Target,
			TLS:        r.cfg.TLS,
			Logf:       m.opts.Logf,
			Metrics:    r.metrics,
			OnEvent:    onEvent,
		})
	case RuleProxy:
		proxy.Serve(ruleCtx, &inst.wg, ln, proxy.Options{
			ListenAddr:           inst.boundAddr,
			Dialer:               backend,
			Transport:            transport,
			Username:             r.cfg.ProxyUser,
			Password:             r.cfg.ProxyPass,
			ShutdownTimeout:      m.opts.ShutdownTimeout,
			AllowLoopbackTargets: m.opts.AllowLoopbackProxyTargets,
			Logf:                 m.opts.Logf,
			Metrics:              r.metrics,
			OnEvent:              onEvent,
		})
	}
}

func (m *Manager) bindLocalListener(kind, listenAddr string, allowNonLoopback bool) (net.Listener, error) {
	ln, err := m.opts.ListenFn("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("%w: bind %s %s: %v", ErrConflict, kind, listenAddr, err)
	}
	if err := config.VerifyLoopbackBind(ln, allowNonLoopback, kind, listenAddr); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return ln, nil
}

func (m *Manager) bindRuleListener(rc ruleConfig, backend NodeBackend) (net.Listener, error) {
	switch rc.Type {
	case RuleHTTP:
		return m.bindLocalListener("-http", rc.ListenAddr, rc.NonLoopback)
	case RuleTCP:
		return m.bindLocalListener("-tcp", rc.ListenAddr, rc.NonLoopback)
	case RuleProxy:
		return m.bindLocalListener("-proxy", rc.ListenAddr, rc.NonLoopback)
	case RuleExpose:
		lns, err := node.BindExposeListeners([]node.ExposeListenSpec{{
			ListenAddr: rc.ListenAddr,
			TLS:        rc.TLS,
		}}, backend)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrConflict, err)
		}
		return lns[0], nil
	default:
		return nil, fmt.Errorf("%w: unsupported rule type %q", ErrValidation, rc.Type)
	}
}

func (m *Manager) hasProxyRuleLocked(excludeID string) bool {
	for _, r := range m.rules {
		if r.id != excludeID && r.cfg.Type == RuleProxy {
			return true
		}
	}
	return false
}

func (m *Manager) checkConflictsLocked(rc ruleConfig, excludeID string) error {
	if rc.Type == RuleExpose {
		for _, r := range m.rules {
			if r.id == excludeID || r.inst == nil || r.cfg.Type != RuleExpose {
				continue
			}
			if r.cfg.RemotePort == rc.RemotePort {
				return fmt.Errorf("%w: tailnet expose port %s is already in use by rule %s", ErrConflict, rc.RemotePort, r.id)
			}
		}
		return nil
	}

	if m.opts.UIListenAddr != "" && config.ListenAddrsConflict(m.opts.UIListenAddr, rc.ListenAddr) {
		return fmt.Errorf("%w: listen address %s conflicts with control API listener %s", ErrConflict, rc.ListenAddr, m.opts.UIListenAddr)
	}
	for _, r := range m.rules {
		if r.id == excludeID || r.inst == nil || r.cfg.Type == RuleExpose {
			continue
		}
		if config.ListenAddrsConflict(r.cfg.ListenAddr, rc.ListenAddr) || config.ListenAddrsConflict(r.inst.boundAddr, rc.ListenAddr) {
			return fmt.Errorf("%w: listen address %s conflicts with running %s rule %s", ErrConflict, rc.ListenAddr, r.cfg.Type, r.id)
		}
	}
	return nil
}

func rulePortsConflict(a, b ruleConfig) bool {
	if a.Type == RuleExpose && b.Type == RuleExpose {
		return a.RemotePort == b.RemotePort
	}
	if a.Type != RuleExpose && b.Type != RuleExpose {
		return config.ListenAddrsConflict(a.ListenAddr, b.ListenAddr)
	}
	return false
}

func (m *Manager) parseRuleSpec(spec RuleSpec, existing *ruleConfig) (ruleConfig, error) {
	rawType := strings.ToLower(strings.TrimSpace(spec.Type))
	var rtype RuleType
	forceTLS := false

	switch rawType {
	case string(RuleHTTP):
		rtype = RuleHTTP
	case string(RuleTCP):
		rtype = RuleTCP
	case string(RuleExpose):
		rtype = RuleExpose
	case "expose-tls":
		if spec.TLS != nil && !*spec.TLS {
			return ruleConfig{}, fmt.Errorf("%w: expose-tls rule cannot set tls=false", ErrValidation)
		}
		rtype = RuleExpose
		forceTLS = true
	case string(RuleProxy):
		rtype = RuleProxy
	default:
		return ruleConfig{}, fmt.Errorf("%w: unsupported rule type %q (expected http, tcp, expose, or proxy)", ErrValidation, spec.Type)
	}

	switch rtype {
	case RuleHTTP:
		listenRaw := strings.TrimSpace(spec.ListenAddr)
		targetRaw := strings.TrimSpace(spec.Target)
		if existing != nil {
			if listenRaw == "" {
				listenRaw = existing.ListenAddr
			}
			if targetRaw == "" {
				targetRaw = existing.Target
			}
		}
		if strings.Contains(listenRaw, "=") {
			return ruleConfig{}, fmt.Errorf("%w: invalid listen_addr %q", ErrValidation, listenRaw)
		}
		if targetRaw == "" {
			return ruleConfig{}, fmt.Errorf("%w: target is required for http rule", ErrValidation)
		}
		mapping := targetRaw
		if listenRaw != "" {
			mapping = listenRaw + "=" + targetRaw
		}
		fwd, err := config.ParseHTTPMapping(mapping, config.DefaultHTTPListenAddr)
		if err != nil {
			return ruleConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		rewriteOrigin := m.opts.DefaultRewriteOrigin
		preserveHost := m.opts.DefaultPreserveHost
		if existing != nil {
			rewriteOrigin = existing.RewriteOrigin
			preserveHost = existing.PreserveHost
		}
		if spec.RewriteOrigin != nil {
			rewriteOrigin = *spec.RewriteOrigin
		}
		if spec.PreserveHost != nil {
			preserveHost = *spec.PreserveHost
		}
		rc := ruleConfig{
			Type:          RuleHTTP,
			ListenAddr:    fwd.ListenAddr,
			Target:        fwd.RawTarget,
			TargetURL:     fwd.TargetURL,
			PreserveHost:  preserveHost,
			RewriteOrigin: rewriteOrigin,
			NonLoopback:   fwd.NonLoopback,
		}
		if fwd.NonLoopback {
			rc.Warnings = []string{config.NonLoopbackWarning("-http", fwd.ListenAddr)}
		}
		return rc, nil

	case RuleTCP:
		listenRaw := strings.TrimSpace(spec.ListenAddr)
		targetRaw := strings.TrimSpace(spec.Target)
		if existing != nil {
			if listenRaw == "" {
				listenRaw = existing.ListenAddr
			}
			if targetRaw == "" {
				targetRaw = existing.Target
			}
		}
		if strings.Contains(listenRaw, "=") {
			return ruleConfig{}, fmt.Errorf("%w: invalid listen_addr %q", ErrValidation, listenRaw)
		}
		if listenRaw == "" || targetRaw == "" {
			return ruleConfig{}, fmt.Errorf("%w: listen_addr and target are required for tcp rule", ErrValidation)
		}
		fwd, err := config.ParseTCPMapping(listenRaw + "=" + targetRaw)
		if err != nil {
			return ruleConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		rc := ruleConfig{
			Type:        RuleTCP,
			ListenAddr:  fwd.ListenAddr,
			Target:      fwd.TargetAddr,
			NonLoopback: fwd.NonLoopback,
		}
		if fwd.NonLoopback {
			rc.Warnings = []string{config.NonLoopbackWarning("-tcp", fwd.ListenAddr)}
		}
		return rc, nil

	case RuleExpose:
		remoteRaw := strings.TrimSpace(spec.RemotePort)
		targetRaw := strings.TrimSpace(spec.Target)
		useTLS := forceTLS
		if existing != nil {
			if remoteRaw == "" {
				remoteRaw = existing.RemotePort
			}
			if targetRaw == "" {
				targetRaw = existing.Target
			}
			if !forceTLS {
				useTLS = existing.TLS
			}
		}
		if spec.TLS != nil {
			useTLS = *spec.TLS
		}
		if strings.Contains(remoteRaw, "=") {
			return ruleConfig{}, fmt.Errorf("%w: invalid remote_port %q", ErrValidation, remoteRaw)
		}
		if targetRaw == "" {
			return ruleConfig{}, fmt.Errorf("%w: target is required for expose rule", ErrValidation)
		}
		mapping := targetRaw
		if remoteRaw != "" {
			mapping = remoteRaw + "=" + targetRaw
		}
		exp, err := config.ParseExposeMapping(mapping, useTLS)
		if err != nil {
			return ruleConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		rc := ruleConfig{
			Type:        RuleExpose,
			ListenAddr:  exp.ListenAddr,
			Target:      exp.TargetAddr,
			RemotePort:  exp.RemotePort,
			TLS:         exp.TLS,
			NonLoopback: exp.TargetNonLoopback,
		}
		if exp.TargetNonLoopback {
			kind := "-expose"
			if exp.TLS {
				kind = "-expose-tls"
			}
			rc.Warnings = []string{config.NonLoopbackExposeWarning(kind, exp.TargetAddr)}
		}
		return rc, nil

	case RuleProxy:
		listenRaw := strings.TrimSpace(spec.ListenAddr)
		if listenRaw == "" && existing != nil {
			listenRaw = existing.ListenAddr
		}
		if listenRaw == "" {
			return ruleConfig{}, fmt.Errorf("%w: listen_addr is required for proxy rule", ErrValidation)
		}
		addr, nonLoopback, err := config.NormalizeListenAddr(listenRaw)
		if err != nil {
			return ruleConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}

		user, pass := mergeProxyAuth(spec, existing)
		if err := config.ValidateProxyAuth(user, pass, true); err != nil {
			return ruleConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		rc := ruleConfig{
			Type:        RuleProxy,
			ListenAddr:  addr,
			ProxyUser:   user,
			ProxyPass:   pass,
			NonLoopback: nonLoopback,
		}
		if nonLoopback {
			rc.Warnings = []string{config.NonLoopbackWarning("-proxy", addr)}
		}
		return rc, nil
	}

	return ruleConfig{}, fmt.Errorf("%w: unsupported rule type", ErrValidation)
}

// mergeProxyAuth preserves an existing proxy password on edit when proxy_pass
// is omitted or left blank while auth remains enabled, and clears both fields
// when clear_proxy_auth is set or proxy_user is explicitly cleared to "".
func mergeProxyAuth(spec RuleSpec, existing *ruleConfig) (user, pass string) {
	if spec.ClearProxyAuth {
		return "", ""
	}
	var existingUser, existingPass string
	if existing != nil {
		existingUser = existing.ProxyUser
		existingPass = existing.ProxyPass
	}

	// Determine effective username.
	if spec.ProxyUser != nil {
		user = *spec.ProxyUser
	} else {
		user = existingUser
	}

	// Explicitly clearing username to "" disables auth unless caller also
	// supplied a non-empty password (which ValidateProxyAuth will reject).
	if spec.ProxyUser != nil && *spec.ProxyUser == "" {
		if spec.ProxyPass != nil && *spec.ProxyPass != "" {
			return "", *spec.ProxyPass
		}
		return "", ""
	}

	// Determine effective password: preserve existing password when omitted or
	// blank on edit while a username is active.
	switch {
	case spec.ProxyPass != nil && *spec.ProxyPass != "":
		pass = *spec.ProxyPass
	case user != "" && existingPass != "":
		pass = existingPass
	case spec.ProxyPass != nil:
		pass = *spec.ProxyPass
	default:
		pass = existingPass
	}
	return user, pass
}

func (r *managedRule) snapshot() RuleSnapshot {
	snap := RuleSnapshot{
		ID:               r.id,
		Type:             r.cfg.Type,
		State:            StateStopped,
		ListenAddr:       r.cfg.ListenAddr,
		Target:           r.cfg.Target,
		RemotePort:       r.cfg.RemotePort,
		TLS:              r.cfg.TLS,
		PreserveHost:     r.cfg.PreserveHost,
		RewriteOrigin:    r.cfg.RewriteOrigin,
		ProxyUser:        r.cfg.ProxyUser,
		ProxyAuthEnabled: r.cfg.Type == RuleProxy && (r.cfg.ProxyUser != "" || r.cfg.ProxyPass != ""),
		NonLoopback:      r.cfg.NonLoopback,
		LastError:        r.lastError,
		Stats: RuleStats{
			ActiveConns: r.metrics.ActiveConns.Load(),
			TotalConns:  r.metrics.TotalConns.Load(),
			BytesIn:     r.metrics.BytesIn.Load(),
			BytesOut:    r.metrics.BytesOut.Load(),
			ErrorCount:  r.metrics.ErrorCount.Load(),
		},
	}
	if len(r.cfg.Warnings) > 0 {
		snap.Warnings = append([]string(nil), r.cfg.Warnings...)
	}
	if r.inst != nil {
		snap.State = StateRunning
		snap.BoundAddr = r.inst.boundAddr
		ts := r.inst.startedAt
		snap.StartedAt = &ts
	}
	return snap
}

func (rc ruleConfig) summary() string {
	switch rc.Type {
	case RuleHTTP:
		return fmt.Sprintf("http (%s)", rc.ListenAddr)
	case RuleTCP:
		return fmt.Sprintf("tcp (%s -> %s)", rc.ListenAddr, rc.Target)
	case RuleExpose:
		kind := "expose"
		if rc.TLS {
			kind = "expose-tls"
		}
		return fmt.Sprintf("%s (:%s -> %s)", kind, rc.RemotePort, rc.Target)
	case RuleProxy:
		return fmt.Sprintf("proxy (%s)", rc.ListenAddr)
	default:
		return string(rc.Type)
	}
}

func exitSnapshotFromResult(target string, res node.ExitNodeResult) ExitNodeSnapshot {
	if res.Cleared {
		return ExitNodeSnapshot{Cleared: true}
	}
	return ExitNodeSnapshot{
		Target:     target,
		Auto:       res.Auto,
		PeerName:   res.PeerName,
		PeerDNS:    res.PeerDNS,
		PeerIP:     res.PeerIP,
		PeerOnline: res.PeerOnline,
		Warning:    res.Warning,
	}
}

func isExitNodeValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "ambiguous exit node") ||
		strings.Contains(msg, "not advertising an approved exit node") ||
		strings.Contains(msg, "cannot use ") ||
		strings.Contains(msg, "unsupported auto exit node")
}

func isProfileValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no active profile") ||
		strings.Contains(msg, "profile name") ||
		strings.Contains(msg, "validate profile")
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}
