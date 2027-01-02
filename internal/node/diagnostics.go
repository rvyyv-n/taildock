package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/util/dnsname"
)

const (
	// DefaultPingCount is the default maximum number of disco ping probes sent
	// by -ping while attempting to observe a direct UDP upgrade.
	DefaultPingCount = 5

	// DefaultPingAttemptTimeout bounds each individual LocalClient.Ping call.
	DefaultPingAttemptTimeout = 5 * time.Second

	// DefaultPingTotalTimeout bounds the entire -ping operation across retries.
	DefaultPingTotalTimeout = 15 * time.Second

	// DefaultPingInterval is the delay between consecutive -ping attempts.
	DefaultPingInterval = 500 * time.Millisecond
)

// PeerInfo summarizes a tailnet peer for CLI diagnostics output and control API.
type PeerInfo struct {
	ID             string
	Name           string
	DNS            string
	IP             string
	OS             string
	Online         bool
	Active         bool
	DirectAddr     string
	Relay          string
	PeerRelay      string
	Connection     string
	Shared         bool
	Sharee         bool
	ExitNodeOption bool
	ExitNode       bool
}

// ExtractPeers returns sorted peer summaries from a Tailscale status snapshot,
// including OS, active direct/DERP/idle connection state, and whether each peer
// is shared from another tailnet.
func ExtractPeers(status *ipnstate.Status) []PeerInfo {
	if status == nil {
		return nil
	}
	ownSuffix := tailnetSuffix(status)
	rows := make([]PeerInfo, 0, len(status.Peer))
	for _, p := range status.Peer {
		if p == nil {
			continue
		}
		ip := ""
		if len(p.TailscaleIPs) > 0 {
			ip = p.TailscaleIPs[0].String()
		}
		var directAddr string
		if p.Active {
			directAddr = p.CurAddr
		}
		rows = append(rows, PeerInfo{
			ID:             string(p.ID),
			Name:           p.HostName,
			DNS:            strings.TrimSuffix(p.DNSName, "."),
			IP:             ip,
			OS:             p.OS,
			Online:         p.Online,
			Active:         p.Active,
			DirectAddr:     directAddr,
			Relay:          p.Relay,
			PeerRelay:      p.PeerRelay,
			Connection:     peerConnectionStatus(p),
			Shared:         isSharedFromOtherTailnet(p, ownSuffix),
			Sharee:         p.ShareeNode,
			ExitNodeOption: p.ExitNodeOption,
			ExitNode:       p.ExitNode,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].DNS != rows[j].DNS {
			return rows[i].DNS < rows[j].DNS
		}
		if rows[i].IP != rows[j].IP {
			return rows[i].IP < rows[j].IP
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

func peerConnectionStatus(p *ipnstate.PeerStatus) string {
	if p == nil {
		return "offline"
	}
	if p.Active {
		if p.CurAddr != "" {
			return "direct " + p.CurAddr
		}
		if p.PeerRelay != "" {
			return "peer-relay " + p.PeerRelay
		}
		if p.Relay != "" {
			return "DERP(" + p.Relay + ")"
		}
		return "active"
	}
	if !p.Online {
		return "offline"
	}
	return "idle"
}

// tailnetSuffix extracts this node's normalized MagicDNS suffix (without
// surrounding dots) from CurrentTailnet, the legacy MagicDNSSuffix field, or
// Self.DNSName as a fallback.
func tailnetSuffix(status *ipnstate.Status) string {
	if status == nil {
		return ""
	}
	if status.CurrentTailnet != nil {
		if s := strings.Trim(strings.ToLower(strings.TrimSpace(status.CurrentTailnet.MagicDNSSuffix)), "."); s != "" {
			return s
		}
	}
	if s := strings.Trim(strings.ToLower(strings.TrimSpace(status.MagicDNSSuffix)), "."); s != "" {
		return s
	}
	if status.Self != nil {
		dns := strings.Trim(strings.ToLower(strings.TrimSpace(status.Self.DNSName)), ".")
		if _, suffix, ok := strings.Cut(dns, "."); ok && suffix != "" {
			return suffix
		}
	}
	return ""
}

// isSharedFromOtherTailnet reports whether p was shared into our tailnet from
// another tailnet. ShareeNode indicates the opposite direction (an external
// user's node allowed to connect to a node we shared out) and is never marked
// as shared-in.
func isSharedFromOtherTailnet(p *ipnstate.PeerStatus, ownSuffix string) bool {
	if p == nil || p.ShareeNode {
		return false
	}
	if !p.AltSharerUserID.IsZero() {
		return true
	}
	if ownSuffix == "" {
		return false
	}
	dns := strings.Trim(strings.ToLower(strings.TrimSpace(p.DNSName)), ".")
	if dns == "" || !strings.Contains(dns, ".") {
		return false
	}
	return !dnsname.HasSuffix(dns, ownSuffix)
}

// FormatPeers renders peer summaries into aligned columns showing online state,
// Tailscale IP, DNS/hostname, OS, active direct/DERP/idle path, and sharing badges.
func FormatPeers(peers []PeerInfo) string {
	if len(peers) == 0 {
		return "  (none)\n"
	}
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	for _, r := range peers {
		state := "[offline]"
		if r.Online {
			state = "[online]"
		}
		ip := r.IP
		if ip == "" {
			ip = "-"
		}
		label := formatPeerNameColumn(r.DNS, r.Name)
		osName := r.OS
		if osName == "" {
			osName = "-"
		}
		route := r.Connection
		if route == "" || (!r.Online && !r.Active) {
			route = "-"
		}
		var badges []string
		if r.Shared {
			badges = append(badges, "[shared]")
		}
		if r.Sharee {
			badges = append(badges, "[sharee]")
		}
		if len(badges) > 0 {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", state, ip, label, osName, route, strings.Join(badges, " "))
		} else {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", state, ip, label, osName, route)
		}
	}
	_ = tw.Flush()
	return buf.String()
}

func formatPeerNameColumn(dns, name string) string {
	switch {
	case dns != "" && name != "":
		return fmt.Sprintf("%s (%s)", dns, name)
	case dns != "":
		return dns
	case name != "":
		return name
	default:
		return "-"
	}
}

// PingClient abstracts LocalClient.Ping for peer latency diagnostics and tests.
type PingClient interface {
	Ping(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error)
}

var _ PingClient = (*local.Client)(nil)

// PingOptions configures bounded peer ping probes.
type PingOptions struct {
	Count          int
	AttemptTimeout time.Duration
	TotalTimeout   time.Duration
	Interval       time.Duration // negative disables pause between attempts
	UntilDirect    bool
	PingType       tailcfg.PingType
	OnStart        func(label string, ip netip.Addr)
	OnResult       func(PingReply)
}

// PingReply represents a single ping probe result or timeout.
type PingReply struct {
	Attempt        int
	IP             string
	NodeIP         string
	NodeName       string
	Latency        time.Duration
	Endpoint       string
	PeerRelay      string
	DERPRegionID   tailcfg.DERPRegionID
	DERPRegionCode string
	Via            string
	Direct         bool
	TimedOut       bool
}

// PingSummary summarizes all probes issued by PingPeer.
type PingSummary struct {
	TargetLabel  string
	TargetIP     netip.Addr
	Replies      []PingReply
	SuccessCount int
	Direct       bool
}

// Prefer a stable ID or MagicDNS name over a potentially ambiguous host name.
func peersByName(status *ipnstate.Status, target string) []*ipnstate.PeerStatus {
	suffix := tailnetSuffix(status)
	var dnsMatches []*ipnstate.PeerStatus
	var hostMatches []*ipnstate.PeerStatus
	for _, p := range status.Peer {
		if p == nil {
			continue
		}
		if matchesPeerDNSOrID(p, target, suffix) {
			dnsMatches = append(dnsMatches, p)
			continue
		}
		if p.HostName != "" && strings.EqualFold(target, p.HostName) {
			hostMatches = append(hostMatches, p)
		}
	}

	if len(dnsMatches) > 0 {
		return dnsMatches
	}
	return hostMatches
}

// ResolvePeerTarget resolves a peer IP, MagicDNS FQDN, short DNS name, hostname,
// or StableNodeID into a target IP and human-readable label.
func ResolvePeerTarget(target string, status *ipnstate.Status) (netip.Addr, string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return netip.Addr{}, "", errors.New("ping target is empty")
	}

	if ip, err := netip.ParseAddr(target); err == nil {
		ip = ip.Unmap()
		if status != nil && isSelfTailscaleIP(status, ip) {
			return netip.Addr{}, "", fmt.Errorf("cannot ping %s: it is this node's own Tailscale IP", ip)
		}
		if status != nil {
			for _, p := range status.Peer {
				if p == nil {
					continue
				}
				for _, pip := range p.TailscaleIPs {
					if pip.Unmap() == ip {
						return ip, peerDisplayLabel(p), nil
					}
				}
			}
		}
		return ip, ip.String(), nil
	}

	if status == nil {
		return netip.Addr{}, "", fmt.Errorf("cannot resolve ping target %q: tailnet status unavailable", target)
	}

	matches := peersByName(status, target)
	if len(matches) == 0 {
		if status.Self != nil && (matchesPeerDNSOrID(status.Self, target, tailnetSuffix(status)) ||
			(status.Self.HostName != "" && strings.EqualFold(target, status.Self.HostName))) {
			return netip.Addr{}, "", fmt.Errorf("cannot ping %q: it refers to this node itself", target)
		}
		return netip.Addr{}, "", fmt.Errorf("peer %q not found on this tailnet", target)
	}
	if len(matches) > 1 {
		return netip.Addr{}, "", fmt.Errorf("ambiguous peer %q matches %d peers; specify its Tailscale IP or full MagicDNS name", target, len(matches))
	}

	peer := matches[0]
	if len(peer.TailscaleIPs) == 0 {
		return netip.Addr{}, "", fmt.Errorf("peer %s has no Tailscale IP", peerDisplayLabel(peer))
	}
	return peer.TailscaleIPs[0].Unmap(), peerDisplayLabel(peer), nil
}

// PingPeer resolves target and issues bounded LocalClient.Ping probes,
// optionally stopping early once a direct UDP path responds.
func PingPeer(ctx context.Context, client PingClient, status *ipnstate.Status, target string, opts PingOptions) (*PingSummary, error) {
	if client == nil {
		return nil, errors.New("ping requires a local client")
	}

	ip, label, err := ResolvePeerTarget(target, status)
	if err != nil {
		return nil, err
	}

	count := opts.Count
	if count <= 0 {
		count = DefaultPingCount
	}
	attemptTimeout := opts.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = DefaultPingAttemptTimeout
	}
	totalTimeout := opts.TotalTimeout
	if totalTimeout <= 0 {
		totalTimeout = DefaultPingTotalTimeout
	}
	interval := opts.Interval
	if interval == 0 {
		interval = DefaultPingInterval
	} else if interval < 0 {
		interval = 0
	}
	pingType := opts.PingType
	if pingType == "" {
		pingType = tailcfg.PingDisco
	}

	summary := &PingSummary{
		TargetLabel: label,
		TargetIP:    ip,
	}
	if opts.OnStart != nil {
		opts.OnStart(label, ip)
	}

	totalCtx, totalCancel := context.WithTimeout(ctx, totalTimeout)
	defer totalCancel()

	for attempt := 1; attempt <= count; attempt++ {
		if totalCtx.Err() != nil {
			break
		}

		attemptCtx, attemptCancel := context.WithTimeout(totalCtx, attemptTimeout)
		pr, err := client.Ping(attemptCtx, ip, pingType)
		attemptCancel()

		if err != nil {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				reply := PingReply{
					Attempt:  attempt,
					IP:       ip.String(),
					NodeIP:   ip.String(),
					NodeName: label,
					TimedOut: true,
				}
				summary.Replies = append(summary.Replies, reply)
				if opts.OnResult != nil {
					opts.OnResult(reply)
				}
				if totalCtx.Err() != nil {
					break
				}
				if attempt < count && !waitInterval(totalCtx, interval) {
					break
				}
				continue
			}
			return summary, fmt.Errorf("ping %s (%s): %w", label, ip, err)
		}

		if pr == nil {
			return summary, fmt.Errorf("ping %s (%s): empty ping response", label, ip)
		}
		if pr.IsLocalIP {
			msg := pr.Err
			if msg == "" {
				msg = "is local Tailscale IP"
			}
			return summary, fmt.Errorf("ping %s (%s): %s", label, ip, msg)
		}
		if pr.Err != "" {
			return summary, fmt.Errorf("ping %s (%s): %s", label, ip, pr.Err)
		}

		reply := buildPingReply(attempt, ip, label, pr, pingType)
		summary.Replies = append(summary.Replies, reply)
		summary.SuccessCount++
		if reply.Direct {
			summary.Direct = true
		}
		if opts.OnResult != nil {
			opts.OnResult(reply)
		}

		if opts.UntilDirect && reply.Direct {
			break
		}
		if attempt < count && !waitInterval(totalCtx, interval) {
			break
		}
	}

	if ctx.Err() != nil {
		return summary, ctx.Err()
	}
	if summary.SuccessCount == 0 {
		return summary, fmt.Errorf("ping %s (%s): no reply (timed out)", label, ip)
	}
	return summary, nil
}

func waitInterval(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func buildPingReply(attempt int, targetIP netip.Addr, fallbackLabel string, pr *ipnstate.PingResult, pingType tailcfg.PingType) PingReply {
	ipStr := pr.IP
	if ipStr == "" {
		ipStr = targetIP.String()
	}
	nodeIP := pr.NodeIP
	if nodeIP == "" {
		nodeIP = ipStr
	}
	nodeName := strings.TrimSuffix(strings.TrimSpace(pr.NodeName), ".")
	if nodeName == "" {
		nodeName = fallbackLabel
	}
	latency := time.Duration(pr.LatencySeconds * float64(time.Second))
	if latency < 0 {
		latency = 0
	}
	return PingReply{
		Attempt:        attempt,
		IP:             ipStr,
		NodeIP:         nodeIP,
		NodeName:       nodeName,
		Latency:        latency,
		Endpoint:       pr.Endpoint,
		PeerRelay:      pr.PeerRelay,
		DERPRegionID:   pr.DERPRegionID,
		DERPRegionCode: pr.DERPRegionCode,
		Via:            formatPingVia(pr, pingType),
		Direct:         pr.Endpoint != "",
	}
}

func formatPingVia(pr *ipnstate.PingResult, pingType tailcfg.PingType) string {
	switch {
	case pr.Endpoint != "":
		return "direct " + pr.Endpoint
	case pr.PeerRelay != "":
		return "peer-relay " + pr.PeerRelay
	case pr.DERPRegionCode != "":
		return "DERP(" + pr.DERPRegionCode + ")"
	case pr.DERPRegionID != 0:
		return fmt.Sprintf("DERP(%d)", pr.DERPRegionID)
	default:
		return string(pingType)
	}
}

// FormatPingReply formats a single ping attempt result for CLI display.
func FormatPingReply(r PingReply) string {
	if r.TimedOut {
		target := r.IP
		if target == "" {
			target = r.NodeIP
		}
		return fmt.Sprintf("ping %s timed out", target)
	}
	who := r.NodeIP
	if r.NodeName != "" && r.NodeName != r.NodeIP {
		who = fmt.Sprintf("%s (%s)", r.NodeName, r.NodeIP)
	}
	return fmt.Sprintf("pong from %s via %s in %s", who, r.Via, formatLatency(r.Latency))
}

func formatLatency(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(10 * time.Microsecond).String()
	case d < 10*time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Millisecond).String()
	}
}
