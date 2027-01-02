package node

import (
	"net/netip"
	"testing"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestExtractPeersIncludesExitCapabilityAndRelayMetadata(t *testing.T) {
	kExit := key.NewNode().Public()
	kRegular := key.NewNode().Public()

	status := &ipnstate.Status{
		CurrentTailnet: &ipnstate.TailnetStatus{MagicDNSSuffix: "tail1234.ts.net"},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			kExit: {
				ID:             tailcfg.StableNodeID("nExit1"),
				HostName:       "exit-box",
				DNSName:        "exit-box.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.10")},
				OS:             "linux",
				Online:         true,
				Active:         true,
				Relay:          "nyc",
				ExitNodeOption: true,
				ExitNode:       true,
			},
			kRegular: {
				ID:             tailcfg.StableNodeID("nReg2"),
				HostName:       "workstation",
				DNSName:        "workstation.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.20")},
				OS:             "windows",
				Online:         true,
				Active:         false,
				ExitNodeOption: false,
				ExitNode:       false,
			},
		},
	}

	peers := ExtractPeers(status)
	if len(peers) != 2 {
		t.Fatalf("got %d peers, want 2", len(peers))
	}
	if peers[0].ID != "nExit1" || !peers[0].ExitNodeOption || !peers[0].ExitNode || peers[0].Relay != "nyc" {
		t.Fatalf("unexpected exit peer metadata: %+v", peers[0])
	}
	if peers[1].ID != "nReg2" || peers[1].ExitNodeOption || peers[1].ExitNode {
		t.Fatalf("unexpected regular peer metadata: %+v", peers[1])
	}
}
