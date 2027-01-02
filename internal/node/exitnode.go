package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"tailscale.com/client/local"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/util/dnsname"
)

// PrefsClient abstracts the Tailscale LocalClient preference methods used to
// configure and reset exit-node routing. Satisfied by *local.Client.
type PrefsClient interface {
	GetPrefs(ctx context.Context) (*ipn.Prefs, error)
	EditPrefs(ctx context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error)
}

var _ PrefsClient = (*local.Client)(nil)

// ExitNodeConfig describes the desired exit-node configuration for a session.
type ExitNodeConfig struct {
	Target   string
	Explicit bool
}

// ExitNodeResult summarizes the exit-node state applied by ConfigureExitNode.
type ExitNodeResult struct {
	Cleared    bool
	Auto       string
	PeerName   string
	PeerDNS    string
	PeerIP     string
	PeerOnline bool
	Warning    string
}

// ConfigureExitNode validates and applies an exit node selection via
// LocalClient.EditPrefs, or resets any persisted exit node when Target is empty
// (unconditionally when Explicit is true, or when persisted prefs still have an
// exit node set from an earlier run).
func ConfigureExitNode(ctx context.Context, client PrefsClient, status *ipnstate.Status, cfg ExitNodeConfig) (ExitNodeResult, error) {
	return configureExitNode(ctx, client, status, cfg, buildfeatures.HasUseExitNode)
}

func configureExitNode(ctx context.Context, client PrefsClient, status *ipnstate.Status, cfg ExitNodeConfig, hasUseExitNode bool) (ExitNodeResult, error) {
	target := strings.TrimSpace(cfg.Target)
	if target == "" {
		if client == nil {
			if cfg.Explicit {
				return ExitNodeResult{}, errors.New("exit node reset requires a local client")
			}
			return ExitNodeResult{}, nil
		}
		if !cfg.Explicit {
			prefs, err := client.GetPrefs(ctx)
			if err != nil {
				return ExitNodeResult{}, fmt.Errorf("read current tailscale prefs: %w", err)
			}
			if !hasConfiguredExitNode(prefs) {
				return ExitNodeResult{}, nil
			}
		}
		if _, err := client.EditPrefs(ctx, clearExitNodeMaskedPrefs()); err != nil {
			return ExitNodeResult{}, fmt.Errorf("clear exit node: %w", err)
		}
		return ExitNodeResult{Cleared: true}, nil
	}

	if !hasUseExitNode {
		return ExitNodeResult{}, errors.New("exit node support is not compiled in this build (ts_omit_useexitnode)")
	}
	if client == nil {
		return ExitNodeResult{}, errors.New("exit node configuration requires a local client")
	}

	if expr, ok := ipn.ParseAutoExitNodeString(target); ok {
		if expr != ipn.AnyExitNode {
			return ExitNodeResult{}, fmt.Errorf("unsupported auto exit node %q (supported: auto:any)", target)
		}
		mp := &ipn.MaskedPrefs{
			Prefs: ipn.Prefs{
				AutoExitNode: expr,
			},
			AutoExitNodeSet: true,
			ExitNodeIDSet:   true,
			ExitNodeIPSet:   true,
		}
		if _, err := client.EditPrefs(ctx, mp); err != nil {
			return ExitNodeResult{}, fmt.Errorf("set auto exit node %q: %w", target, err)
		}
		res := ExitNodeResult{
			Auto: ipn.AutoExitNodePrefix + string(expr),
		}
		if status != nil && len(availableExitNodeLabels(status)) == 0 {
			res.Warning = "WARNING: no peers are currently advertising an approved exit node on this tailnet"
		}
		return res, nil
	}

	peer, err := resolveExitNodePeer(target, status)
	if err != nil {
		return ExitNodeResult{}, err
	}

	// Leave AutoExitNodeSet false when setting an explicit exit node;
	// ipnlocal.LocalBackend.adjustEditPrefsLocked clears AutoExitNode
	// automatically without overwriting ExitNodeID if a prior auto exit node
	// was unresolved.
	mp := &ipn.MaskedPrefs{
		ExitNodeIDSet: true,
		ExitNodeIPSet: true,
	}
	if !peer.ID.IsZero() {
		mp.ExitNodeID = peer.ID
	} else if len(peer.TailscaleIPs) > 0 {
		mp.ExitNodeIP = peer.TailscaleIPs[0]
	} else {
		return ExitNodeResult{}, fmt.Errorf("exit node %q has neither a node ID nor a Tailscale IP", target)
	}

	if _, err := client.EditPrefs(ctx, mp); err != nil {
		return ExitNodeResult{}, fmt.Errorf("set exit node %q: %w", target, err)
	}

	peerIP := ""
	if len(peer.TailscaleIPs) > 0 {
		peerIP = peer.TailscaleIPs[0].String()
	}
	peerDNS := strings.TrimSuffix(peer.DNSName, ".")
	res := ExitNodeResult{
		PeerName:   peer.HostName,
		PeerDNS:    peerDNS,
		PeerIP:     peerIP,
		PeerOnline: peer.Online,
	}
	if !peer.Online {
		label := peerDNS
		if label == "" {
			label = peer.HostName
		}
		if label == "" {
			label = peerIP
		}
		res.Warning = fmt.Sprintf("WARNING: exit node %s is currently offline; outbound traffic may stall until it comes online", label)
	}
	return res, nil
}

func hasConfiguredExitNode(p *ipn.Prefs) bool {
	if p == nil {
		return false
	}
	return !p.ExitNodeID.IsZero() || p.ExitNodeIP.IsValid() || p.AutoExitNode.IsSet()
}

func clearExitNodeMaskedPrefs() *ipn.MaskedPrefs {
	return &ipn.MaskedPrefs{
		ExitNodeIDSet:   true,
		ExitNodeIPSet:   true,
		AutoExitNodeSet: true,
	}
}

func resolveExitNodePeer(target string, status *ipnstate.Status) (*ipnstate.PeerStatus, error) {
	if status == nil {
		return nil, errors.New("cannot validate exit node: tailnet status unavailable")
	}

	if ip, err := netip.ParseAddr(target); err == nil {
		ip = ip.Unmap()
		if isSelfTailscaleIP(status, ip) {
			return nil, fmt.Errorf("cannot use %s as an exit node: it is this node's own Tailscale IP", target)
		}
		for _, p := range status.Peer {
			if p == nil {
				continue
			}
			for _, pip := range p.TailscaleIPs {
				if pip.Unmap() == ip {
					if !p.ExitNodeOption {
						return nil, fmt.Errorf("peer %s (%s) is not advertising an approved exit node", peerDisplayLabel(p), ip)
					}
					return p, nil
				}
			}
		}
		return nil, notFoundExitNodeError(target, status)
	}

	var dnsMatches []*ipnstate.PeerStatus
	var hostMatches []*ipnstate.PeerStatus
	for _, p := range status.Peer {
		if p == nil {
			continue
		}
		if matchesPeerDNSOrID(p, target, status.MagicDNSSuffix) {
			dnsMatches = append(dnsMatches, p)
			continue
		}
		if p.HostName != "" && strings.EqualFold(target, p.HostName) {
			hostMatches = append(hostMatches, p)
		}
	}

	matches := dnsMatches
	if len(matches) == 0 {
		matches = hostMatches
	}

	if len(matches) == 0 {
		if status.Self != nil && (matchesPeerDNSOrID(status.Self, target, status.MagicDNSSuffix) ||
			(status.Self.HostName != "" && strings.EqualFold(target, status.Self.HostName))) {
			return nil, fmt.Errorf("cannot use %q as an exit node: it refers to this node itself", target)
		}
		return nil, notFoundExitNodeError(target, status)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous exit node %q matches %d peers; specify its Tailscale IP or full MagicDNS name", target, len(matches))
	}

	peer := matches[0]
	if !peer.ExitNodeOption {
		return nil, fmt.Errorf("peer %s is not advertising an approved exit node", peerDisplayLabel(peer))
	}
	return peer, nil
}

func isSelfTailscaleIP(status *ipnstate.Status, ip netip.Addr) bool {
	for _, sip := range status.TailscaleIPs {
		if sip.Unmap() == ip {
			return true
		}
	}
	if status.Self != nil {
		for _, sip := range status.Self.TailscaleIPs {
			if sip.Unmap() == ip {
				return true
			}
		}
	}
	return false
}

func matchesPeerDNSOrID(p *ipnstate.PeerStatus, target, magicDNSSuffix string) bool {
	if !p.ID.IsZero() && target == string(p.ID) {
		return true
	}
	if p.DNSName == "" {
		return false
	}
	fqdn := p.DNSName
	fqdnSansDot := dnsname.TrimSuffix(fqdn, ".")
	if strings.EqualFold(target, fqdn) || strings.EqualFold(target, fqdnSansDot) {
		return true
	}
	if magicDNSSuffix != "" {
		base := dnsname.TrimSuffix(fqdn, magicDNSSuffix)
		if base != "" && strings.EqualFold(target, base) {
			return true
		}
	}
	if firstLabel, _, ok := strings.Cut(fqdnSansDot, "."); ok && firstLabel != "" && strings.EqualFold(target, firstLabel) {
		return true
	}
	return false
}

func peerDisplayLabel(p *ipnstate.PeerStatus) string {
	if dns := strings.TrimSuffix(p.DNSName, "."); dns != "" {
		return dns
	}
	if p.HostName != "" {
		return p.HostName
	}
	if len(p.TailscaleIPs) > 0 {
		return p.TailscaleIPs[0].String()
	}
	return string(p.ID)
}

func availableExitNodeLabels(status *ipnstate.Status) []string {
	var labels []string
	for _, p := range status.Peer {
		if p == nil || !p.ExitNodeOption {
			continue
		}
		labels = append(labels, peerDisplayLabel(p))
	}
	sort.Strings(labels)
	return labels
}

func notFoundExitNodeError(target string, status *ipnstate.Status) error {
	avail := availableExitNodeLabels(status)
	if len(avail) == 0 {
		return fmt.Errorf("exit node %q not found (no peers are currently advertising an approved exit node)", target)
	}
	if len(avail) > 5 {
		avail = append(avail[:5], "...")
	}
	return fmt.Errorf("exit node %q not found (available exit nodes: %s)", target, strings.Join(avail, ", "))
}
