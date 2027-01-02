package node

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestValidateBrowserURLAndCommands(t *testing.T) {
	valid := []string{
		"https://login.tailscale.com/a/0123456789abcdef",
		"https://login.tailscale.com/a/abc?foo=1&bar=2",
		"http://127.0.0.1:8080/auth",
	}
	for _, u := range valid {
		got, err := ValidateBrowserURL(u)
		if err != nil || got != u {
			t.Errorf("ValidateBrowserURL(%q) = (%q, %v), want (%q, nil)", u, got, err, u)
		}
	}

	invalid := []string{
		"",
		"   ",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"ms-msdt:/id",
		"cmd://calc",
		"https://",
		"https:login.tailscale.com/a/123",
		"https://login.tailscale.com/a/123 & calc",
		"https://login.tailscale.com/a/123\ncalc",
		"https://login.tailscale.com/a/123\x00",
	}
	for _, u := range invalid {
		if got, err := ValidateBrowserURL(u); err == nil {
			t.Errorf("ValidateBrowserURL(%q) succeeded with %q, want error", u, got)
		}
	}

	name, args, err := browserCommandForOS("darwin", "https://login.tailscale.com/a/1")
	if err != nil || name != "open" || len(args) != 1 || args[0] != "https://login.tailscale.com/a/1" {
		t.Fatalf("darwin command = (%q, %v, %v), want (open, [url], nil)", name, args, err)
	}

	name, args, err = browserCommandForOS("linux", "https://login.tailscale.com/a/1&x=2")
	if err != nil || name != "xdg-open" || len(args) != 1 || args[0] != "https://login.tailscale.com/a/1&x=2" {
		t.Fatalf("linux command = (%q, %v, %v), want (xdg-open, [url], nil)", name, args, err)
	}

	if _, _, err := browserCommandForOS("plan9", "https://login.tailscale.com/a/1"); err == nil {
		t.Fatalf("expected error for unsupported OS")
	}
}

func TestUserLogfDeduplicatesAuthURLAndFiltersStartupNoise(t *testing.T) {
	t.Run("non-verbose deduplicates per distinct auth URL and suppresses tsnet noise", func(t *testing.T) {
		var mu sync.Mutex
		var lines []string
		var opened []string

		logf := NewUserLogf(UserLogOptions{
			Verbose: false,
			Output: func(line string) {
				mu.Lock()
				lines = append(lines, line)
				mu.Unlock()
			},
			OnAuthURL: func(u string) {
				mu.Lock()
				opened = append(opened, u)
				mu.Unlock()
			},
		})

		// Startup plumbing noise suppressed in non-verbose mode.
		logf("tsnet running state path %s", "/tmp/state/tailscaled.state")
		logf("tsnet starting with hostname %q, varRoot %q", "taildock", "/tmp/state")
		logf("LocalBackend state is %v; running StartLoginInteractive...", "NeedsLogin")

		// Same auth URL repeated every 5 seconds -> printed and opened once.
		url1 := "https://login.tailscale.com/a/first111"
		for range 4 {
			logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", url1)
		}

		// New distinct auth URL -> printed and opened once more.
		url2 := "https://login.tailscale.com/a/second222"
		logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", url2)
		logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", url2)

		// A delayed message with the earlier URL must not reopen it.
		logf("To authenticate, visit: %s", url1)

		// Malicious non-http scheme is not opened.
		logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "file:///C:/Windows/cmd.exe")

		// Important warnings/errors still shown; AuthLoop done noise suppressed.
		logf("Authkey is set; but state is Running. Ignoring authkey.")
		logf("AuthLoop: state is Running; done")

		if len(opened) != 2 || opened[0] != url1 || opened[1] != url2 {
			t.Fatalf("opened URLs = %v, want [%s, %s]", opened, url1, url2)
		}
		if len(lines) != 4 {
			t.Fatalf("lines = %#v, want 4 lines (2 auth URLs + invalid-scheme passthrough + authkey warning)", lines)
		}
		if lines[0] != "To authenticate, visit: "+url1 || lines[1] != "To authenticate, visit: "+url2 {
			t.Fatalf("unexpected auth lines: %#v", lines[:2])
		}
		if !strings.Contains(lines[3], "Ignoring authkey") {
			t.Fatalf("expected authkey warning preserved, got %q", lines[3])
		}
	})

	t.Run("verbose preserves lifecycle lines while still deduplicating auth URL spam", func(t *testing.T) {
		var lines []string
		logf := NewUserLogf(UserLogOptions{
			Verbose: true,
			Output:  func(line string) { lines = append(lines, line) },
		})

		logf("tsnet starting with hostname %q, varRoot %q", "taildock", "/tmp/state")
		logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/aaa")
		logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/aaa")
		logf("AuthLoop: state is Running; done")

		if len(lines) != 3 {
			t.Fatalf("expected 3 lines in verbose mode (deduped auth URL + 2 lifecycle lines), got %#v", lines)
		}
	})

	t.Run("concurrent auth URL logs invoke OnAuthURL once per distinct link", func(t *testing.T) {
		var mu sync.Mutex
		opened := 0
		logf := NewUserLogf(UserLogOptions{
			Output: func(string) {},
			OnAuthURL: func(string) {
				mu.Lock()
				opened++
				mu.Unlock()
			},
		})
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				logf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/concurrent")
			}()
		}
		wg.Wait()
		if opened != 1 {
			t.Fatalf("opened = %d, want 1", opened)
		}
	})
}

func TestFlushDNSNoiseFilter(t *testing.T) {
	shouldFilter := []string{
		"2027/01/02 05:51:23 error running ipconfig /flushdns after 12ms: exit status 1\n",
		"2027/01/02 05:51:23.123456 error running ipconfig /flushdns after 15ms: Access is denied.\r\n",
		"2027/01/02 05:51:23 ran ipconfig /flushdns in 45ms\n",
		"error running ipconfig /flushdns after 8ms: exit status 1",
		"ran ipconfig /flushdns in 9ms",
	}
	for _, line := range shouldFilter {
		if !IsFlushDNSNoise(line) {
			t.Errorf("IsFlushDNSNoise(%q) = false, want true", line)
		}
	}

	shouldKeep := []string{
		"error running ipconfig /flushdns after 5ms: executable file not found",
		"error running ipconfig /flushdns after 5ms: exit status 3",
		"2027/01/02 05:51:23 release state lock: permission denied\n",
		"2027/01/02 05:51:23 error running ipconfig /registerdns after 10ms: exit status 1\n",
		"2027/01/02 05:51:23 user note mentioning error running ipconfig /flushdns after 1ms\n",
		"2027/01/02 05:51:23 close tsnet server: context canceled\n",
	}
	for _, line := range shouldKeep {
		if IsFlushDNSNoise(line) {
			t.Errorf("IsFlushDNSNoise(%q) = true, want false", line)
		}
	}

	t.Run("writer drops only matching lines across single and multi-line writes", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewFlushDNSFilter(&dst)
		in := "2027/01/02 05:51:23 keep one\n" +
			"2027/01/02 05:51:23 error running ipconfig /flushdns after 12ms: exit status 1\n" +
			"2027/01/02 05:51:23 ran ipconfig /flushdns in 4ms\n" +
			"2027/01/02 05:51:23 keep two\n"
		n, err := w.Write([]byte(in))
		if err != nil || n != len(in) {
			t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(in))
		}
		want := "2027/01/02 05:51:23 keep one\n2027/01/02 05:51:23 keep two\n"
		if dst.String() != want {
			t.Fatalf("dst = %q, want %q", dst.String(), want)
		}
	})

	t.Run("installStdLogFilter activates only on windows in non-verbose mode and restores cleanly", func(t *testing.T) {
		var buf bytes.Buffer
		l := log.New(&buf, "", log.LstdFlags)

		// On linux: no-op.
		restoreLinux := installStdLogFilter(false, "linux", l)
		l.Printf("ran ipconfig /flushdns in 5ms")
		restoreLinux()
		if !strings.Contains(buf.String(), "ipconfig /flushdns") {
			t.Fatalf("expected linux not to filter std log, got %q", buf.String())
		}

		// On windows with verbose=true: no-op.
		buf.Reset()
		restoreWinVerbose := installStdLogFilter(true, "windows", l)
		l.Printf("error running ipconfig /flushdns after 5ms: exit status 1")
		restoreWinVerbose()
		if !strings.Contains(buf.String(), "ipconfig /flushdns") {
			t.Fatalf("expected windows verbose mode not to filter flushdns, got %q", buf.String())
		}

		// On windows with verbose=false: filters flushdns, keeps other logs, restores cleanly.
		buf.Reset()
		restoreWin := installStdLogFilter(false, "windows", l)
		l.Printf("error running ipconfig /flushdns after 5ms: exit status 1")
		l.Printf("ran ipconfig /flushdns in 3ms")
		l.Printf("real warning stays visible")
		restoreWin()
		l.Printf("ran ipconfig /flushdns in 9ms") // after restore, should pass through again
		got := buf.String()
		if strings.Contains(got, "error running ipconfig /flushdns") || strings.Contains(got, "in 3ms") {
			t.Fatalf("expected non-verbose windows filter to drop flushdns lines, got %q", got)
		}
		if !strings.Contains(got, "real warning stays visible") || !strings.Contains(got, "in 9ms") {
			t.Fatalf("expected real warning and post-restore log preserved, got %q", got)
		}
	})
}

func TestExtractPeersAndFormatPeers(t *testing.T) {
	kDirect := key.NewNode().Public()
	kDERP := key.NewNode().Public()
	kIdle := key.NewNode().Public()
	kOffline := key.NewNode().Public()
	kSharedDNS := key.NewNode().Public()
	kSharedAlt := key.NewNode().Public()
	kSharee := key.NewNode().Public()
	kSameTailnetOtherUser := key.NewNode().Public()
	kSuffixSpoof := key.NewNode().Public()

	status := &ipnstate.Status{
		CurrentTailnet: &ipnstate.TailnetStatus{
			MagicDNSSuffix: "tail1234.ts.net",
		},
		Self: &ipnstate.PeerStatus{
			UserID:  100,
			DNSName: "my-bridge.tail1234.ts.net.",
		},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			kDirect: {
				HostName:     "alpha",
				DNSName:      "alpha.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")},
				OS:           "linux",
				Online:       true,
				Active:       true,
				CurAddr:      "203.0.113.5:41641",
				Relay:        "nyc",
				UserID:       100,
			},
			kDERP: {
				HostName:     "beta",
				DNSName:      "beta.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
				OS:           "windows",
				Online:       true,
				Active:       true,
				Relay:        "sfo",
				UserID:       100,
			},
			kIdle: {
				HostName:     "gamma",
				DNSName:      "gamma.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.3")},
				OS:           "macOS",
				Online:       true,
				Active:       false,
				Relay:        "fra", // home DERP populated even when idle
				CurAddr:      "198.51.100.9:41641",
				UserID:       100,
			},
			kOffline: {
				HostName:     "delta",
				DNSName:      "delta.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")},
				OS:           "",
				Online:       false,
				Active:       false,
				Relay:        "ord",
				UserID:       100,
			},
			kSharedDNS: {
				HostName:     "friend-pc",
				DNSName:      "friend.tail9999.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.5")},
				OS:           "windows",
				Online:       true,
				Active:       false,
				Relay:        "lhr",
				UserID:       200,
			},
			kSharedAlt: {
				HostName:        "alt-shared",
				DNSName:         "", // no DNSName, detected via AltSharerUserID
				TailscaleIPs:    []netip.Addr{netip.MustParseAddr("100.64.0.6")},
				OS:              "linux",
				Online:          true,
				Active:          true,
				PeerRelay:       "198.51.100.7:41641:vni:1",
				UserID:          300,
				AltSharerUserID: 301,
			},
			kSharee: {
				HostName:     "external-sharee",
				DNSName:      "guest.tail8888.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.7")},
				OS:           "linux",
				Online:       true,
				Active:       false,
				ShareeNode:   true, // ShareeNode alone must NOT be labeled shared-from-another-tailnet
				UserID:       400,
			},
			kSameTailnetOtherUser: {
				HostName:     "colleague",
				DNSName:      "colleague.TAIL1234.TS.NET.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.8")},
				OS:           "macOS",
				Online:       true,
				Active:       false,
				UserID:       500, // different user in same tailnet
			},
			kSuffixSpoof: {
				HostName:     "spoof",
				DNSName:      "evil-tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.9")},
				OS:           "linux",
				Online:       true,
				Active:       false,
				UserID:       600,
			},
		},
	}

	peers := ExtractPeers(status)
	byIP := make(map[string]PeerInfo, len(peers))
	for _, p := range peers {
		byIP[p.IP] = p
	}

	// Direct active peer.
	if p := byIP["100.64.0.1"]; p.OS != "linux" || p.Connection != "direct 203.0.113.5:41641" || p.Shared || p.Sharee {
		t.Errorf("direct peer mismatch: %+v", p)
	}
	// DERP active peer.
	if p := byIP["100.64.0.2"]; p.OS != "windows" || p.Connection != "DERP(sfo)" || p.Shared || p.Sharee {
		t.Errorf("DERP peer mismatch: %+v", p)
	}
	// Idle peer MUST report idle (not DERP or stale direct).
	if p := byIP["100.64.0.3"]; p.OS != "macOS" || p.Connection != "idle" || p.DirectAddr != "" || p.Shared || p.Sharee {
		t.Errorf("idle peer mismatch: %+v", p)
	}
	// Offline peer.
	if p := byIP["100.64.0.4"]; p.Online || p.Connection != "offline" || p.OS != "" || p.Shared {
		t.Errorf("offline peer mismatch: %+v", p)
	}
	// Shared from another tailnet via DNS suffix mismatch.
	if p := byIP["100.64.0.5"]; !p.Shared || p.Sharee || p.Connection != "idle" {
		t.Errorf("shared-by-DNS peer mismatch: %+v", p)
	}
	// Shared from another tailnet via AltSharerUserID + peer relay.
	if p := byIP["100.64.0.6"]; !p.Shared || p.Sharee || p.Connection != "peer-relay 198.51.100.7:41641:vni:1" {
		t.Errorf("shared-by-AltSharerUserID peer mismatch: %+v", p)
	}
	// ShareeNode must NOT be marked Shared (shared-in); marked Sharee instead.
	if p := byIP["100.64.0.7"]; p.Shared || !p.Sharee {
		t.Errorf("ShareeNode mismatch: %+v (want Shared=false, Sharee=true)", p)
	}
	// Same tailnet different user (case-insensitive suffix match).
	if p := byIP["100.64.0.8"]; p.Shared || p.Sharee {
		t.Errorf("same-tailnet colleague falsely marked shared: %+v", p)
	}
	// Suffix boundary check.
	if p := byIP["100.64.0.9"]; !p.Shared {
		t.Errorf("evil-tail1234.ts.net should be treated as external tailnet: %+v", p)
	}

	// Verify formatted output lines.
	formatted := FormatPeers(peers)
	for _, want := range []string{
		"direct 203.0.113.5:41641",
		"DERP(sfo)",
		"peer-relay 198.51.100.7:41641:vni:1",
		"[shared]",
		"[sharee]",
		"windows",
		"macOS",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("FormatPeers missing %q:\n%s", want, formatted)
		}
	}

	// Verify idle peer line does NOT mention DERP, and sharee line has [sharee] not [shared].
	for _, line := range strings.Split(formatted, "\n") {
		if strings.Contains(line, "100.64.0.3") && strings.Contains(line, "DERP") {
			t.Errorf("idle peer line falsely reported DERP: %q", line)
		}
		if strings.Contains(line, "100.64.0.7") && (strings.Contains(line, "[shared]") || !strings.Contains(line, "[sharee]")) {
			t.Errorf("sharee line has wrong badge: %q", line)
		}
	}

	if gotEmpty := FormatPeers(nil); gotEmpty != "  (none)\n" {
		t.Errorf("FormatPeers(nil) = %q, want \"  (none)\\n\"", gotEmpty)
	}

	// Verify Self.DNSName suffix fallback works when CurrentTailnet and legacy MagicDNSSuffix are absent.
	kOwn := key.NewNode().Public()
	kExt := key.NewNode().Public()
	fallbackStatus := &ipnstate.Status{
		Self: &ipnstate.PeerStatus{DNSName: "bridge.tail-abc.ts.net."},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			kOwn: {DNSName: "box.tail-abc.ts.net.", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.1.1")}},
			kExt: {DNSName: "other.tail-xyz.ts.net.", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.1.2")}},
		},
	}
	for _, p := range ExtractPeers(fallbackStatus) {
		if p.IP == "100.64.1.1" && p.Shared {
			t.Errorf("own peer with Self.DNSName fallback falsely marked shared: %+v", p)
		}
		if p.IP == "100.64.1.2" && !p.Shared {
			t.Errorf("external peer with Self.DNSName fallback not marked shared: %+v", p)
		}
	}
}

type fakePingClient struct {
	fn    func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error)
	calls int
}

func (f *fakePingClient) Ping(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
	f.calls++
	return f.fn(ctx, ip, pingType)
}

func TestResolvePeerTargetAndPingPeer(t *testing.T) {
	status := testStatusWithPeers()

	t.Run("resolves peer by IP, DNS FQDN, short DNS name, hostname, ID, and subnet IP", func(t *testing.T) {
		for _, tc := range []struct {
			target    string
			wantIP    string
			wantLabel string
		}{
			{target: "100.64.0.1", wantIP: "100.64.0.1", wantLabel: "vps-us.tail1234.ts.net"},
			{target: "vps-us", wantIP: "100.64.0.1", wantLabel: "vps-us.tail1234.ts.net"},
			{target: "vps-us.tail1234.ts.net", wantIP: "100.64.0.1", wantLabel: "vps-us.tail1234.ts.net"},
			{target: "vps-us-host", wantIP: "100.64.0.1", wantLabel: "vps-us.tail1234.ts.net"},
			{target: "exit-us-id", wantIP: "100.64.0.1", wantLabel: "vps-us.tail1234.ts.net"},
			{target: "10.0.0.5", wantIP: "10.0.0.5", wantLabel: "10.0.0.5"},
		} {
			ip, label, err := ResolvePeerTarget(tc.target, status)
			if err != nil {
				t.Fatalf("ResolvePeerTarget(%q) unexpected error: %v", tc.target, err)
			}
			if ip.String() != tc.wantIP || label != tc.wantLabel {
				t.Errorf("ResolvePeerTarget(%q) = (%s, %q), want (%s, %q)", tc.target, ip, label, tc.wantIP, tc.wantLabel)
			}
		}
	})

	t.Run("rejects self, unknown, ambiguous, and empty targets", func(t *testing.T) {
		for _, tc := range []struct {
			target  string
			wantSub string
		}{
			{target: "", wantSub: "empty"},
			{target: "100.64.0.10", wantSub: "own Tailscale IP"},
			{target: "my-bridge", wantSub: "this node itself"},
			{target: "nonexistent", wantSub: "not found"},
			{target: "shared-box", wantSub: "ambiguous"},
		} {
			if _, _, err := ResolvePeerTarget(tc.target, status); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("ResolvePeerTarget(%q) err = %v, want substring %q", tc.target, err, tc.wantSub)
			}
		}
	})

	t.Run("upgrades from DERP to direct and stops early with UntilDirect", func(t *testing.T) {
		var streamed []string
		fc := &fakePingClient{
			fn: func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
				if pingType != tailcfg.PingDisco {
					t.Errorf("pingType = %q, want disco", pingType)
				}
				if _, hasDeadline := ctx.Deadline(); !hasDeadline {
					t.Errorf("expected bounded deadline on Ping context")
				}
				if ip.String() != "100.64.0.1" {
					t.Errorf("ip = %s, want 100.64.0.1", ip)
				}
				if len(streamed) == 0 {
					return &ipnstate.PingResult{
						IP:             "100.64.0.1",
						NodeIP:         "100.64.0.1",
						NodeName:       "vps-us",
						DERPRegionID:   1,
						DERPRegionCode: "nyc",
						LatencySeconds: 0.042,
					}, nil
				}
				return &ipnstate.PingResult{
					IP:             "100.64.0.1",
					NodeIP:         "100.64.0.1",
					NodeName:       "vps-us",
					Endpoint:       "203.0.113.5:41641",
					LatencySeconds: 0.0085,
				}, nil
			},
		}

		summary, err := PingPeer(context.Background(), fc, status, "vps-us", PingOptions{
			Count:       5,
			UntilDirect: true,
			Interval:    -1,
			OnResult: func(r PingReply) {
				streamed = append(streamed, FormatPingReply(r))
			},
		})
		if err != nil {
			t.Fatalf("PingPeer unexpected error: %v", err)
		}
		if fc.calls != 2 || summary.SuccessCount != 2 || !summary.Direct {
			t.Fatalf("unexpected summary: calls=%d summary=%+v", fc.calls, summary)
		}
		if !strings.Contains(streamed[0], "via DERP(nyc) in 42ms") {
			t.Errorf("attempt 1 output = %q, want DERP(nyc) in 42ms", streamed[0])
		}
		if !strings.Contains(streamed[1], "via direct 203.0.113.5:41641 in 8.5ms") {
			t.Errorf("attempt 2 output = %q, want direct in 8.5ms", streamed[1])
		}
	})

	t.Run("succeeds when peer stays on DERP without failing", func(t *testing.T) {
		fc := &fakePingClient{
			fn: func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
				return &ipnstate.PingResult{
					IP:             ip.String(),
					NodeIP:         ip.String(),
					NodeName:       "vps-us",
					DERPRegionID:   2,
					DERPRegionCode: "sfo",
					LatencySeconds: 0.055,
				}, nil
			},
		}
		summary, err := PingPeer(context.Background(), fc, status, "100.64.0.1", PingOptions{
			Count:       2,
			UntilDirect: true,
			Interval:    -1,
		})
		if err != nil {
			t.Fatalf("DERP-only ping should succeed, got error: %v", err)
		}
		if summary.SuccessCount != 2 || summary.Direct {
			t.Fatalf("unexpected summary: %+v", summary)
		}
	})

	t.Run("enforces bounded attempt and total timeouts on hung peer", func(t *testing.T) {
		fc := &fakePingClient{
			fn: func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		start := time.Now()
		summary, err := PingPeer(context.Background(), fc, status, "vps-us", PingOptions{
			Count:          5,
			AttemptTimeout: 25 * time.Millisecond,
			TotalTimeout:   60 * time.Millisecond,
			Interval:       -1,
		})
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got summary=%+v err=%v", summary, err)
		}
		if elapsed > time.Second {
			t.Fatalf("PingPeer exceeded bounded timeout: %v", elapsed)
		}
		if fc.calls == 0 || fc.calls >= 5 {
			t.Fatalf("expected total timeout to bound retries (<5), got %d calls", fc.calls)
		}
	})

	t.Run("surfaces PingResult.Err and respects parent cancellation", func(t *testing.T) {
		fcErr := &fakePingClient{
			fn: func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
				return &ipnstate.PingResult{Err: "peer is unreachable"}, nil
			},
		}
		if _, err := PingPeer(context.Background(), fcErr, status, "vps-us", PingOptions{Interval: -1}); err == nil || !strings.Contains(err.Error(), "peer is unreachable") {
			t.Fatalf("expected peer is unreachable error, got %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fcCancel := &fakePingClient{
			fn: func(ctx context.Context, ip netip.Addr, pingType tailcfg.PingType) (*ipnstate.PingResult, error) {
				return nil, ctx.Err()
			},
		}
		if _, err := PingPeer(ctx, fcCancel, status, "vps-us", PingOptions{Interval: -1}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}
