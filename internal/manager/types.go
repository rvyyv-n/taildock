package manager

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"

	"github.com/rvyyv-n/taildock/internal/node"
)

// Sentinel errors returned by Manager operations so callers (such as the HTTP
// control API) can map failures to accurate status codes.
var (
	ErrNotReady            = errors.New("node is not ready yet")
	ErrShuttingDown        = errors.New("manager is shutting down")
	ErrNotFound            = errors.New("tunnel not found")
	ErrValidation          = errors.New("invalid configuration")
	ErrConflict            = errors.New("resource conflict")
	ErrProfileSaveDisabled = errors.New("config persistence is disabled or unavailable")
	ErrRestoreFailed       = errors.New("failed to restore previous listener")
)

// NodeBackend abstracts the live tsnet server + LocalClient operations needed
// by the runtime manager.
type NodeBackend interface {
	node.Dialer
	node.TailnetListener
	Status(ctx context.Context) (*ipnstate.Status, error)
	GetPrefs(ctx context.Context) (*ipn.Prefs, error)
	EditPrefs(ctx context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error)
	Ping(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error)
}

// RuleType identifies the protocol/direction of a managed tunnel rule.
type RuleType string

const (
	RuleHTTP   RuleType = "http"
	RuleTCP    RuleType = "tcp"
	RuleExpose RuleType = "expose"
	RuleProxy  RuleType = "proxy"
)

// RuleState describes whether a rule currently owns an active listener.
type RuleState string

const (
	StateRunning RuleState = "running"
	StateStopped RuleState = "stopped"
)

// RuleSpec is the input payload for creating or updating a live rule.
type RuleSpec struct {
	Type           string  `json:"type"`
	ListenAddr     string  `json:"listen_addr,omitempty"`
	Target         string  `json:"target,omitempty"`
	RemotePort     string  `json:"remote_port,omitempty"`
	TLS            *bool   `json:"tls,omitempty"`
	PreserveHost   *bool   `json:"preserve_host,omitempty"`
	RewriteOrigin  *bool   `json:"rewrite_origin,omitempty"`
	ProxyUser      *string `json:"proxy_user,omitempty"`
	ProxyPass      *string `json:"proxy_pass,omitempty"`
	ClearProxyAuth bool    `json:"clear_proxy_auth,omitempty"`
	Enabled        *bool   `json:"enabled,omitempty"`
}

// RuleStats holds a point-in-time copy of a rule's atomic counters.
type RuleStats struct {
	ActiveConns int64 `json:"active_conns"`
	TotalConns  int64 `json:"total_conns"`
	BytesIn     int64 `json:"bytes_in"`
	BytesOut    int64 `json:"bytes_out"`
	ErrorCount  int64 `json:"error_count"`
}

// RuleSnapshot is a public, JSON-safe snapshot of a managed rule.
// Proxy passwords are never stored in or serialized by RuleSnapshot.
type RuleSnapshot struct {
	ID               string     `json:"id"`
	Type             RuleType   `json:"type"`
	State            RuleState  `json:"state"`
	ListenAddr       string     `json:"listen_addr,omitempty"`
	BoundAddr        string     `json:"bound_addr,omitempty"`
	Target           string     `json:"target,omitempty"`
	RemotePort       string     `json:"remote_port,omitempty"`
	TLS              bool       `json:"tls,omitempty"`
	PreserveHost     bool       `json:"preserve_host,omitempty"`
	RewriteOrigin    bool       `json:"rewrite_origin,omitempty"`
	ProxyUser        string     `json:"proxy_user,omitempty"`
	ProxyAuthEnabled bool       `json:"proxy_auth_enabled,omitempty"`
	NonLoopback      bool       `json:"non_loopback,omitempty"`
	Warnings         []string   `json:"warnings,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	Stats            RuleStats  `json:"stats"`
}

// SelfSnapshot describes this node's Tailscale identity once connected.
type SelfSnapshot struct {
	Name         string   `json:"name"`
	DNSName      string   `json:"dns_name"`
	TailscaleIPs []string `json:"tailscale_ips"`
	Online       bool     `json:"online"`
	OS           string   `json:"os,omitempty"`
}

// TailnetSnapshot describes the current tailnet metadata.
type TailnetSnapshot struct {
	Name           string `json:"name,omitempty"`
	MagicDNSSuffix string `json:"magic_dns_suffix,omitempty"`
}

// ExitNodeSnapshot describes the currently configured exit node.
type ExitNodeSnapshot struct {
	Target     string `json:"target"`
	Cleared    bool   `json:"cleared,omitempty"`
	Auto       string `json:"auto,omitempty"`
	PeerName   string `json:"peer_name,omitempty"`
	PeerDNS    string `json:"peer_dns,omitempty"`
	PeerIP     string `json:"peer_ip,omitempty"`
	PeerOnline bool   `json:"peer_online,omitempty"`
	Warning    string `json:"warning,omitempty"`
}

// ProfileStatusSnapshot summarizes persistence state for the current session.
type ProfileStatusSnapshot struct {
	Active  string `json:"active"`
	CanSave bool   `json:"can_save"`
}

// TunnelSummarySnapshot summarizes rule counts for status polling.
type TunnelSummarySnapshot struct {
	Total   int `json:"total"`
	Running int `json:"running"`
	Stopped int `json:"stopped"`
}

// StatusSnapshot is returned by GET /api/v1/status both during sign-in and
// after the Tailscale node is live.
type StatusSnapshot struct {
	PAC           *PACStatus            `json:"pac,omitempty"`
	PreserveHost  bool                  `json:"preserve_host"`
	RewriteOrigin bool                  `json:"rewrite_origin"`
	State         string                `json:"state"`
	Ready         bool                  `json:"ready"`
	BackendState  string                `json:"backend_state,omitempty"`
	AuthURL       string                `json:"auth_url,omitempty"`
	Hostname      string                `json:"hostname"`
	Private       bool                  `json:"private"`
	Self          *SelfSnapshot         `json:"self,omitempty"`
	Tailnet       *TailnetSnapshot      `json:"tailnet,omitempty"`
	ExitNode      *ExitNodeSnapshot     `json:"exit_node,omitempty"`
	Profile       ProfileStatusSnapshot `json:"profile"`
	Tunnels       TunnelSummarySnapshot `json:"tunnels"`
	Health        []string              `json:"health,omitempty"`
	Warning       string                `json:"warning,omitempty"`
}

// PeerSnapshot is the JSON representation of a tailnet peer with exit capability.
type PeerSnapshot struct {
	ID             string `json:"id,omitempty"`
	Name           string `json:"name"`
	DNS            string `json:"dns"`
	IP             string `json:"ip"`
	OS             string `json:"os"`
	Online         bool   `json:"online"`
	Active         bool   `json:"active"`
	DirectAddr     string `json:"direct_addr,omitempty"`
	Relay          string `json:"relay,omitempty"`
	PeerRelay      string `json:"peer_relay,omitempty"`
	Connection     string `json:"connection"`
	Shared         bool   `json:"shared"`
	Sharee         bool   `json:"sharee"`
	ExitNodeOption bool   `json:"exit_node_option"`
	ExitNode       bool   `json:"exit_node"`
}

// PingRequest configures a peer ping probe via the control API.
type PingRequest struct {
	Target      string `json:"target"`
	Count       int    `json:"count,omitempty"`
	UntilDirect *bool  `json:"until_direct,omitempty"`
}

// PingReplySnapshot represents a single ping probe reply.
type PingReplySnapshot struct {
	Attempt        int     `json:"attempt"`
	IP             string  `json:"ip"`
	NodeIP         string  `json:"node_ip"`
	NodeName       string  `json:"node_name"`
	LatencyMS      float64 `json:"latency_ms"`
	Endpoint       string  `json:"endpoint,omitempty"`
	PeerRelay      string  `json:"peer_relay,omitempty"`
	DERPRegionID   int     `json:"derp_region_id,omitempty"`
	DERPRegionCode string  `json:"derp_region_code,omitempty"`
	Via            string  `json:"via"`
	Direct         bool    `json:"direct"`
	TimedOut       bool    `json:"timed_out"`
}

// PingResultSnapshot summarizes a completed peer ping operation.
type PingResultSnapshot struct {
	TargetLabel  string              `json:"target_label"`
	TargetIP     string              `json:"target_ip"`
	Direct       bool                `json:"direct"`
	SuccessCount int                 `json:"success_count"`
	Replies      []PingReplySnapshot `json:"replies"`
}

// ProfileListSnapshot lists profile metadata without secrets.
type ProfileListSnapshot struct {
	Active   string   `json:"active"`
	Default  string   `json:"default"`
	CanSave  bool     `json:"can_save"`
	Profiles []string `json:"profiles"`
}

// SavedRuleCounts summarizes how many running rules were saved to a profile.
type SavedRuleCounts struct {
	HTTP      int  `json:"http"`
	TCP       int  `json:"tcp"`
	Expose    int  `json:"expose"`
	ExposeTLS int  `json:"expose_tls"`
	Proxy     bool `json:"proxy"`
}

// SaveProfileResultSnapshot summarizes a profile save operation.
type SaveProfileResultSnapshot struct {
	Profile    string          `json:"profile"`
	Created    bool            `json:"created"`
	RulesSaved SavedRuleCounts `json:"rules_saved"`
	ExitNode   string          `json:"exit_node,omitempty"`
}
