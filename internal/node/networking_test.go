package node

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

type fakeTailnetListener struct {
	listenErrOn    string
	listenTLSErrOn string
	opened         []*trackingListener
}

type trackingListener struct {
	net.Listener
	addr   string
	tls    bool
	closed atomic.Bool
}

func (l *trackingListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

func (f *fakeTailnetListener) Listen(network, addr string) (net.Listener, error) {
	if network != "tcp" {
		return nil, errors.New("expected tcp network")
	}
	if f.listenErrOn == addr {
		return nil, errors.New("listen failed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tl := &trackingListener{Listener: ln, addr: addr, tls: false}
	f.opened = append(f.opened, tl)
	return tl, nil
}

func (f *fakeTailnetListener) ListenTLS(network, addr string) (net.Listener, error) {
	if network != "tcp" {
		return nil, errors.New("expected tcp network")
	}
	if f.listenTLSErrOn == addr {
		return nil, errors.New("HTTPS not enabled")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tl := &trackingListener{Listener: ln, addr: addr, tls: true}
	f.opened = append(f.opened, tl)
	return tl, nil
}

func TestBindExposeListenersPartialFailureAndACMEGuard(t *testing.T) {
	t.Run("opens plain TCP and TLS listeners in order", func(t *testing.T) {
		fake := &fakeTailnetListener{}
		specs := []ExposeListenSpec{
			{ListenAddr: ":8080", TLS: false},
			{ListenAddr: ":443", TLS: true},
		}
		lns, err := bindExposeListeners(specs, fake, true)
		if err != nil {
			t.Fatalf("bindExposeListeners unexpected error: %v", err)
		}
		defer func() {
			for _, ln := range lns {
				_ = ln.Close()
			}
		}()
		if len(lns) != 2 || fake.opened[0].tls || !fake.opened[1].tls {
			t.Fatalf("unexpected listeners opened: %+v", fake.opened)
		}
	})

	t.Run("closes earlier listeners when a later ListenTLS fails", func(t *testing.T) {
		fake := &fakeTailnetListener{listenTLSErrOn: ":443"}
		specs := []ExposeListenSpec{
			{ListenAddr: ":8080", TLS: false},
			{ListenAddr: ":443", TLS: true},
		}
		lns, err := bindExposeListeners(specs, fake, true)
		if err == nil || !strings.Contains(err.Error(), "HTTPS not enabled") {
			t.Fatalf("expected HTTPS error, got lns=%v err=%v", lns, err)
		}
		if len(fake.opened) != 1 || !fake.opened[0].closed.Load() {
			t.Fatalf("expected previously opened listener to be closed on partial startup failure")
		}
	})

	t.Run("rejects TLS when ACME support is omitted and cleans up prior listeners", func(t *testing.T) {
		fake := &fakeTailnetListener{}
		specs := []ExposeListenSpec{
			{ListenAddr: ":8080", TLS: false},
			{ListenAddr: ":443", TLS: true},
		}
		_, err := bindExposeListeners(specs, fake, false)
		if err == nil || !strings.Contains(err.Error(), "ts_omit_acme") {
			t.Fatalf("expected ts_omit_acme error, got %v", err)
		}
		if len(fake.opened) != 1 || !fake.opened[0].closed.Load() {
			t.Fatalf("expected earlier listener closed when ACME is unavailable")
		}
	})
}

type fakePrefsClient struct {
	curPrefs  *ipn.Prefs
	getErr    error
	editErr   error
	editCalls []*ipn.MaskedPrefs
}

func (f *fakePrefsClient) GetPrefs(context.Context) (*ipn.Prefs, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.curPrefs == nil {
		return ipn.NewPrefs(), nil
	}
	return f.curPrefs.Clone(), nil
}

func (f *fakePrefsClient) EditPrefs(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
	f.editCalls = append(f.editCalls, mp)
	if f.editErr != nil {
		return nil, f.editErr
	}
	p := ipn.NewPrefs()
	if f.curPrefs != nil {
		p = f.curPrefs.Clone()
	}
	p.ApplyEdits(mp)
	f.curPrefs = p
	return p.Clone(), nil
}

func testStatusWithPeers() *ipnstate.Status {
	k1 := key.NewNode().Public()
	k2 := key.NewNode().Public()
	k3 := key.NewNode().Public()
	k4 := key.NewNode().Public()
	k5 := key.NewNode().Public()
	return &ipnstate.Status{
		BackendState:   "Running",
		MagicDNSSuffix: "tail1234.ts.net",
		TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.10")},
		Self: &ipnstate.PeerStatus{
			ID:           "self-id",
			HostName:     "my-bridge",
			DNSName:      "my-bridge.tail1234.ts.net.",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.10")},
		},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			k1: {
				ID:             "exit-us-id",
				HostName:       "vps-us-host",
				DNSName:        "vps-us.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.1")},
				Online:         true,
				ExitNodeOption: true,
			},
			k2: {
				ID:             "exit-eu-id",
				HostName:       "vps-eu",
				DNSName:        "vps-eu.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.2")},
				Online:         false,
				ExitNodeOption: true,
			},
			k3: {
				ID:             "regular-peer-id",
				HostName:       "laptop",
				DNSName:        "laptop.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.3")},
				Online:         true,
				ExitNodeOption: false,
			},
			k4: {
				ID:             "dup-1",
				HostName:       "shared-box",
				DNSName:        "shared-box-1.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.4")},
				Online:         true,
				ExitNodeOption: true,
			},
			k5: {
				ID:             "dup-2",
				HostName:       "shared-box",
				DNSName:        "shared-box-2.tail1234.ts.net.",
				TailscaleIPs:   []netip.Addr{netip.MustParseAddr("100.64.0.5")},
				Online:         true,
				ExitNodeOption: true,
			},
		},
	}
}

func TestConfigureExitNodeSelectionValidationAndReset(t *testing.T) {
	status := testStatusWithPeers()
	ctx := context.Background()

	t.Run("selects approved exit node by IP, base DNS name, FQDN, and HostName", func(t *testing.T) {
		for _, target := range []string{"100.64.0.1", "vps-us", "vps-us.tail1234.ts.net", "vps-us.tail1234.ts.net.", "vps-us-host", "exit-us-id"} {
			fc := &fakePrefsClient{}
			res, err := configureExitNode(ctx, fc, status, ExitNodeConfig{Target: target, Explicit: true}, true)
			if err != nil {
				t.Fatalf("target %q unexpected error: %v", target, err)
			}
			if len(fc.editCalls) != 1 {
				t.Fatalf("target %q: got %d EditPrefs calls, want 1", target, len(fc.editCalls))
			}
			mp := fc.editCalls[0]
			if !mp.ExitNodeIDSet || mp.ExitNodeID != "exit-us-id" || !mp.ExitNodeIPSet || mp.ExitNodeIP.IsValid() || mp.AutoExitNodeSet {
				t.Fatalf("target %q: unexpected MaskedPrefs %+v", target, mp)
			}
			if res.PeerIP != "100.64.0.1" || res.PeerDNS != "vps-us.tail1234.ts.net" || !res.PeerOnline || res.Warning != "" {
				t.Fatalf("target %q: unexpected result %+v", target, res)
			}
		}
	})

	t.Run("warns when selected exit node is offline", func(t *testing.T) {
		fc := &fakePrefsClient{}
		res, err := configureExitNode(ctx, fc, status, ExitNodeConfig{Target: "vps-eu", Explicit: true}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.PeerOnline || !strings.Contains(res.Warning, "offline") {
			t.Fatalf("expected offline warning, got %+v", res)
		}
	})

	t.Run("supports auto:any and rejects unknown auto expression", func(t *testing.T) {
		fc := &fakePrefsClient{}
		res, err := configureExitNode(ctx, fc, status, ExitNodeConfig{Target: "auto:any", Explicit: true}, true)
		if err != nil {
			t.Fatalf("auto:any unexpected error: %v", err)
		}
		if res.Auto != "auto:any" || len(fc.editCalls) != 1 || !fc.editCalls[0].AutoExitNodeSet || fc.editCalls[0].AutoExitNode != ipn.AnyExitNode {
			t.Fatalf("unexpected auto:any state: res=%+v calls=%+v", res, fc.editCalls)
		}

		if _, err := configureExitNode(ctx, &fakePrefsClient{}, status, ExitNodeConfig{Target: "auto:mars", Explicit: true}, true); err == nil {
			t.Fatalf("expected error for unsupported auto expression")
		}
	})

	t.Run("rejects self, non-exit peer, missing peer, ambiguous peer, and omitted feature", func(t *testing.T) {
		cases := []struct {
			name    string
			target  string
			hasFeat bool
			wantSub string
		}{
			{name: "self IP", target: "100.64.0.10", hasFeat: true, wantSub: "own Tailscale IP"},
			{name: "self hostname", target: "my-bridge", hasFeat: true, wantSub: "this node itself"},
			{name: "peer not advertising exit node", target: "laptop", hasFeat: true, wantSub: "not advertising"},
			{name: "peer IP not advertising exit node", target: "100.64.0.3", hasFeat: true, wantSub: "not advertising"},
			{name: "unknown peer lists available exit nodes", target: "nonexistent", hasFeat: true, wantSub: "vps-us.tail1234.ts.net"},
			{name: "ambiguous hostname", target: "shared-box", hasFeat: true, wantSub: "ambiguous"},
			{name: "feature omitted", target: "vps-us", hasFeat: false, wantSub: "ts_omit_useexitnode"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fc := &fakePrefsClient{}
				_, err := configureExitNode(ctx, fc, status, ExitNodeConfig{Target: tc.target, Explicit: true}, tc.hasFeat)
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("target %q: err = %v, want substring %q", tc.target, err, tc.wantSub)
				}
				if len(fc.editCalls) != 0 {
					t.Fatalf("target %q: EditPrefs should not be called on validation failure", tc.target)
				}
			})
		}
	})

	t.Run("explicit empty reset always clears exit node prefs", func(t *testing.T) {
		fc := &fakePrefsClient{}
		res, err := configureExitNode(ctx, fc, status, ExitNodeConfig{Target: "", Explicit: true}, true)
		if err != nil {
			t.Fatalf("explicit reset unexpected error: %v", err)
		}
		if !res.Cleared || len(fc.editCalls) != 1 {
			t.Fatalf("expected Cleared=true and 1 EditPrefs call, got res=%+v calls=%d", res, len(fc.editCalls))
		}
		mp := fc.editCalls[0]
		if !mp.ExitNodeIDSet || !mp.ExitNodeIPSet || !mp.AutoExitNodeSet || mp.ExitNodeID != "" || mp.ExitNodeIP.IsValid() || mp.AutoExitNode != "" {
			t.Fatalf("unexpected clear MaskedPrefs: %+v", mp)
		}
	})

	t.Run("omitted exit-node clears stale persisted exit node and skips clean state", func(t *testing.T) {
		// Clean state: no EditPrefs call.
		cleanClient := &fakePrefsClient{curPrefs: ipn.NewPrefs()}
		resClean, err := configureExitNode(ctx, cleanClient, status, ExitNodeConfig{Target: "", Explicit: false}, true)
		if err != nil {
			t.Fatalf("clean state unexpected error: %v", err)
		}
		if resClean.Cleared || len(cleanClient.editCalls) != 0 {
			t.Fatalf("expected no-op for clean state, got res=%+v calls=%d", resClean, len(cleanClient.editCalls))
		}

		// Persisted stale exit node: cleared automatically.
		stalePrefs := ipn.NewPrefs()
		stalePrefs.ExitNodeID = "exit-us-id"
		staleClient := &fakePrefsClient{curPrefs: stalePrefs}
		resStale, err := configureExitNode(ctx, staleClient, status, ExitNodeConfig{Target: "", Explicit: false}, true)
		if err != nil {
			t.Fatalf("stale state unexpected error: %v", err)
		}
		if !resStale.Cleared || len(staleClient.editCalls) != 1 {
			t.Fatalf("expected stale exit node to be cleared, got res=%+v calls=%d", resStale, len(staleClient.editCalls))
		}
		if !staleClient.curPrefs.ExitNodeID.IsZero() {
			t.Fatalf("expected curPrefs.ExitNodeID cleared, got %q", staleClient.curPrefs.ExitNodeID)
		}
	})
}
