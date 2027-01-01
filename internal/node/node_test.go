package node

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"tailscale.com/envknob"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/opt"
)

func TestNewServerVerboseWiring(t *testing.T) {
	t.Run("verbose false leaves Logf nil", func(t *testing.T) {
		srv := NewServer(Options{
			Hostname: "test-node",
			StateDir: t.TempDir(),
			Verbose:  false,
		})
		if srv.Logf != nil {
			t.Fatalf("expected srv.Logf to be nil when Verbose=false")
		}
	})

	t.Run("verbose true wires Logf", func(t *testing.T) {
		called := false
		srv := NewServer(Options{
			Hostname:  "test-node",
			StateDir:  t.TempDir(),
			Verbose:   true,
			DebugLogf: func(string, ...any) { called = true },
		})
		if srv.Logf == nil {
			t.Fatalf("expected srv.Logf to be non-nil when Verbose=true")
		}
		srv.Logf("hello %s", "world")
		if !called {
			t.Fatalf("expected DebugLogf to be invoked")
		}
	})

	t.Run("verbose true falls back to default logger when DebugLogf nil", func(t *testing.T) {
		srv := NewServer(Options{
			Hostname: "test-node",
			StateDir: t.TempDir(),
			Verbose:  true,
		})
		if srv.Logf == nil {
			t.Fatalf("expected srv.Logf to default to non-nil logger when Verbose=true")
		}
	})
}

func TestApplyTelemetryDefaults(t *testing.T) {
	prevVal, hadPrev := os.LookupEnv("TS_NO_LOGS_NO_SUPPORT")
	t.Cleanup(func() {
		if hadPrev {
			envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", prevVal)
		} else {
			envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", "")
			_ = os.Unsetenv("TS_NO_LOGS_NO_SUPPORT")
		}
	})

	t.Run("defaults to true in dev build when unset", func(t *testing.T) {
		envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", "")
		_ = os.Unsetenv("TS_NO_LOGS_NO_SUPPORT")

		applyTelemetryDefaults(true)
		if !envknob.NoLogsNoSupport() {
			t.Fatalf("expected TS_NO_LOGS_NO_SUPPORT to default to true when HasLogTail=true")
		}
	})

	t.Run("treats empty env value as unset in dev build", func(t *testing.T) {
		envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", "")

		applyTelemetryDefaults(true)
		if !envknob.NoLogsNoSupport() {
			t.Fatalf("expected empty TS_NO_LOGS_NO_SUPPORT to be treated as unset")
		}
	})

	t.Run("skips setting knob in slim build without logtail", func(t *testing.T) {
		envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", "")
		_ = os.Unsetenv("TS_NO_LOGS_NO_SUPPORT")

		applyTelemetryDefaults(false)
		if envknob.NoLogsNoSupport() {
			t.Fatalf("expected slim build (HasLogTail=false) to leave TS_NO_LOGS_NO_SUPPORT unset")
		}
	})

	t.Run("preserves explicit user opt-in false", func(t *testing.T) {
		envknob.Setenv("TS_NO_LOGS_NO_SUPPORT", "false")

		applyTelemetryDefaults(true)
		if envknob.NoLogsNoSupport() {
			t.Fatalf("expected explicit TS_NO_LOGS_NO_SUPPORT=false to be preserved")
		}
	})
}

func TestDataPlaneLogWarning(t *testing.T) {
	status := &ipnstate.Status{
		BackendState: "Stopped",
		Health:       []string{"tailnet requires logging to be enabled. Remove --no-logs-no-support from tailscaled command line."},
	}
	warn := DataPlaneLogWarning(status)
	if warn == "" {
		t.Fatalf("expected DataPlaneLogWarning for flow-log tailnet error")
	}

	okStatus := &ipnstate.Status{BackendState: "Running"}
	if got := DataPlaneLogWarning(okStatus); got != "" {
		t.Fatalf("expected empty warning for Running status, got %q", got)
	}
}

func TestApplyPrivacyModeKnobsAndHostinfoScrubbing(t *testing.T) {
	knobs := []string{
		"TS_DEBUG_ALWAYS_USE_DERP",
		"TS_DEBUG_OMIT_LOCAL_ADDRS",
		"TS_DISABLE_PORTMAPPER",
	}
	prev := make(map[string]struct {
		val string
		ok  bool
	}, len(knobs))
	for _, k := range knobs {
		v, ok := os.LookupEnv(k)
		prev[k] = struct {
			val string
			ok  bool
		}{val: v, ok: ok}
	}
	t.Cleanup(func() {
		ApplyPrivacyMode(false, "")
		for _, k := range knobs {
			if p := prev[k]; p.ok {
				envknob.Setenv(k, p.val)
			} else {
				envknob.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	})

	// Register bool getters before ApplyPrivacyMode to mirror magicsock/portmapper init-time registration.
	alwaysDERP := envknob.RegisterBool("TS_DEBUG_ALWAYS_USE_DERP")
	omitLocal := envknob.RegisterBool("TS_DEBUG_OMIT_LOCAL_ADDRS")
	disablePM := envknob.RegisterBool("TS_DISABLE_PORTMAPPER")

	ApplyPrivacyMode(true, "taildock")

	if !alwaysDERP() {
		t.Errorf("expected registered TS_DEBUG_ALWAYS_USE_DERP to be true")
	}
	if !omitLocal() {
		t.Errorf("expected registered TS_DEBUG_OMIT_LOCAL_ADDRS to be true")
	}
	if !disablePM() {
		t.Errorf("expected registered TS_DISABLE_PORTMAPPER to be true")
	}

	// Verify hostinfo.New() runs our registered hook and scrubs machine details.
	hi := hostinfo.New()
	if hi.Hostname != "taildock" {
		t.Errorf("Hostinfo.Hostname = %q, want %q", hi.Hostname, "taildock")
	}
	if hi.OSVersion != "" || hi.Distro != "" || hi.DistroVersion != "" || hi.DistroCodeName != "" ||
		hi.DeviceModel != "" || hi.Machine != "" || hi.Package != "" || hi.GoVersion != "" || hi.Desktop != "" {
		t.Errorf("Hostinfo not scrubbed: %+v", hi)
	}
}

func TestScrubHostinfoClearsAllMetadata(t *testing.T) {
	var desktop, container opt.Bool
	desktop.Set(true)
	container.Set(true)
	hi := &tailcfg.Hostinfo{
		Hostname:       "real-laptop-name",
		OSVersion:      "10.0.22631",
		Distro:         "windows",
		DistroVersion:  "11",
		DistroCodeName: "23H2",
		DeviceModel:    "ThinkPad X1",
		Machine:        "x86_64",
		Package:        "tsnet",
		GoVersion:      "go1.27.4",
		GoArchVar:      "v3",
		Desktop:        desktop,
		Cloud:          "aws",
		Env:            "k8s",
		Container:      container,
		App:            "taildock",
	}

	ScrubHostinfo(hi, "taildock")

	if hi.Hostname != "taildock" {
		t.Errorf("Hostname = %q, want taildock", hi.Hostname)
	}
	if hi.OSVersion != "" || hi.Distro != "" || hi.DistroVersion != "" || hi.DistroCodeName != "" ||
		hi.DeviceModel != "" || hi.Machine != "" || hi.Package != "" || hi.GoVersion != "" ||
		hi.GoArchVar != "" || hi.Desktop != "" || hi.Cloud != "" || hi.Env != "" ||
		hi.Container != "" || hi.App != "" {
		t.Errorf("expected all identifying hostinfo fields to be empty, got %+v", hi)
	}
}

func TestNewHTTPTransportSettingsAndDialTimeout(t *testing.T) {
	tr := NewHTTPTransport(DialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("unused")
	}))

	if tr.MaxIdleConns != 100 {
		t.Errorf("MaxIdleConns = %d, want 100", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 32 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 32", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want 10s", tr.TLSHandshakeTimeout)
	}
	if tr.ExpectContinueTimeout != time.Second {
		t.Errorf("ExpectContinueTimeout = %v, want 1s", tr.ExpectContinueTimeout)
	}
	if tr.ForceAttemptHTTP2 {
		t.Errorf("ForceAttemptHTTP2 = true, want false")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Errorf("TLSNextProto = %v, want empty non-nil map", tr.TLSNextProto)
	}

	// Verify DialContext enforces the dial timeout against a hung peer.
	timedTr := NewHTTPTransportWithDialTimeout(DialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}), 50*time.Millisecond)

	start := time.Now()
	req, _ := http.NewRequest(http.MethodGet, "http://offline-peer.ts.net/", nil)
	_, err := timedTr.RoundTrip(req)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RoundTrip error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RoundTrip took too long to time out: %v", elapsed)
	}
}
