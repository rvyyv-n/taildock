package config

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUIFlagsAndNoImplicitDefaultProxy(t *testing.T) {
	fakeHost := func() string { return "test-taildock" }
	envFn := func(string) string { return "" }

	t.Run("UI mode is opt-in and disables implicit default proxy", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }

		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-ui"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.UI || cfg.UIPort != DefaultUIPort || cfg.UIListenAddr != "127.0.0.1:8282" {
			t.Fatalf("unexpected UI config: ui=%v port=%d addr=%q", cfg.UI, cfg.UIPort, cfg.UIListenAddr)
		}
		if cfg.ProxyAddr != "" || cfg.HasListeners() {
			t.Fatalf("expected no implicit default proxy in UI mode, got proxy=%q hasListeners=%v", cfg.ProxyAddr, cfg.HasListeners())
		}
		// Fresh default config path is preserved for explicit profile saving even when config.json does not exist yet.
		wantSave := filepath.Join(tmp, "taildock", "config.json")
		if cfg.SaveConfigPath != wantSave {
			t.Fatalf("SaveConfigPath = %q, want %q", cfg.SaveConfigPath, wantSave)
		}
		if cfg.ConfigPath != "" {
			t.Fatalf("ConfigPath = %q, want empty when file does not exist", cfg.ConfigPath)
		}
	})

	t.Run("headless mode still gets implicit default proxy", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }

		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv(nil, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.UI || cfg.ProxyAddr != DefaultProxyAddr {
			t.Fatalf("expected headless default proxy %q, got ui=%v proxy=%q", DefaultProxyAddr, cfg.UI, cfg.ProxyAddr)
		}
	})

	t.Run("ui-port allows 0 for ephemeral and rejects out-of-range", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-ui", "-ui-port", "0"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error for -ui-port 0: %v", err)
		}
		if cfg.UIPort != 0 || cfg.UIListenAddr != "127.0.0.1:0" {
			t.Fatalf("got port=%d addr=%q, want 0 / 127.0.0.1:0", cfg.UIPort, cfg.UIListenAddr)
		}

		for _, bad := range []string{"-1", "65536"} {
			if _, err := parseFlagsWithEnv([]string{"-ui", "-ui-port", bad}, &out, envFn, cfgFn, fakeHost); err == nil {
				t.Fatalf("expected error for -ui-port %s", bad)
			}
		}
	})

	t.Run("ui port conflicts with explicit or wildcard forwarders", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		if _, err := parseFlagsWithEnv([]string{"-ui", "-ui-port", "9090", "-http", "9090=http://peer:80"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected duplicate port conflict between -ui and -http")
		}
		if _, err := parseFlagsWithEnv([]string{"-ui", "-ui-port", "9090", "-proxy", "0.0.0.0:9090"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected wildcard conflict between -ui and -proxy")
		}
	})

	t.Run("config disabled clears SaveConfigPath while -profile empty keeps default SaveConfigPath", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfgDisabled, err := parseFlagsWithEnv([]string{"-ui", "-config", ""}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfgDisabled.SaveConfigPath != "" || cfgDisabled.ConfigPath != "" {
			t.Fatalf("expected empty SaveConfigPath when -config \"\", got (%q, %q)", cfgDisabled.ConfigPath, cfgDisabled.SaveConfigPath)
		}

		cfgNoProf, err := parseFlagsWithEnv([]string{"-ui", "-profile", ""}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantSave := filepath.Join(tmp, "taildock", "config.json")
		if cfgNoProf.SaveConfigPath != wantSave {
			t.Fatalf("SaveConfigPath with -profile \"\" = %q, want %q", cfgNoProf.SaveConfigPath, wantSave)
		}
	})
}

func TestPreBindUIListenerStrictIPv4(t *testing.T) {
	cfg := &Config{
		UI:           true,
		UIPort:       0,
		UIListenAddr: "127.0.0.1:0",
	}
	bound, err := PreBind(cfg, nil)
	if err != nil {
		t.Fatalf("PreBind UI ephemeral failed: %v", err)
	}
	defer bound.CloseAll()

	if bound.UI == nil {
		t.Fatalf("expected bound.UI listener")
	}
	tcpAddr, ok := bound.UI.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP.To4() == nil || !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) || tcpAddr.Port == 0 {
		t.Fatalf("expected bound IPv4 127.0.0.1:<nonzero>, got %v", bound.UI.Addr())
	}

	// VerifyIPv4LoopbackBind rejects IPv6 loopback and non-loopback addresses.
	badLn := &stubListener{addr: &net.TCPAddr{IP: net.IPv6loopback, Port: 8282}}
	if err := VerifyIPv4LoopbackBind(badLn, "-ui", "127.0.0.1:8282"); err == nil {
		t.Fatalf("expected IPv6 loopback to be rejected for -ui")
	}
	badLn2 := &stubListener{addr: &net.TCPAddr{IP: net.IPv4(0, 0, 0, 0), Port: 8282}}
	if err := VerifyIPv4LoopbackBind(badLn2, "-ui", "127.0.0.1:8282"); err == nil {
		t.Fatalf("expected wildcard address to be rejected for -ui")
	}
}

type stubListener struct {
	addr net.Addr
}

func (l *stubListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l *stubListener) Close() error              { return nil }
func (l *stubListener) Addr() net.Addr            { return l.addr }

func TestSaveProfilePersistenceInvariants(t *testing.T) {
	t.Run("creates fresh default config file with private permissions and explicit empty proxy", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "taildock", "config.json")

		res, err := SaveProfile(SaveProfileOptions{
			Path:          cfgPath,
			TargetProfile: "work",
			Snapshot: ProfileSnapshot{
				HTTP:      []string{"127.0.0.1:3774=http://peer:3773"},
				TCP:       []string{"127.0.0.1:2222=100.64.0.1:22"},
				Expose:    []string{"8080=127.0.0.1:3000"},
				ExposeTLS: []string{"443=127.0.0.1:3001"},
				Proxy:     "", // explicitly disabled
				ExitNode:  "home-exit",
			},
		})
		if err != nil {
			t.Fatalf("SaveProfile failed: %v", err)
		}
		if res.Profile != "work" || !res.Created {
			t.Fatalf("unexpected result: %+v", res)
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat saved config: %v", err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("config file mode = %o, want 0600", info.Mode().Perm())
		}

		// Ensure no temp files were left behind.
		entries, err := os.ReadDir(filepath.Dir(cfgPath))
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "config.json" {
			t.Fatalf("unexpected files in config dir: %v", entries)
		}

		// Reloading via ParseFlags keeps proxy disabled (does not re-enable DefaultProxyAddr)
		// and does not auto-set default profile.
		cf, err := LoadConfigFile(cfgPath)
		if err != nil {
			t.Fatalf("LoadConfigFile failed: %v", err)
		}
		if cf.Default != "" {
			t.Fatalf("expected Default unchanged (empty), got %q", cf.Default)
		}
		p := cf.Profiles["work"]
		if p.Proxy == nil || *p.Proxy != "" {
			t.Fatalf("expected explicit empty proxy in saved profile, got %#v", p.Proxy)
		}

		var out bytes.Buffer
		parsed, err := parseFlagsWithEnv(
			[]string{"-config", cfgPath, "-profile", "work"},
			&out,
			func(string) string { return "" },
			func() (string, error) { return tmp, nil },
			func() string { return "host-taildock" },
		)
		if err != nil {
			t.Fatalf("reloading saved profile failed: %v", err)
		}
		if parsed.ProxyAddr != "" {
			t.Fatalf("reloaded profile re-enabled proxy %q, want empty", parsed.ProxyAddr)
		}
		if len(parsed.HTTPForwards) != 1 || len(parsed.TCPForwards) != 1 || len(parsed.ExposeForwards) != 2 || parsed.ExitNode != "home-exit" {
			t.Fatalf("reloaded profile mismatch: %+v", parsed)
		}
	})

	t.Run("updating active profile preserves unrelated settings, other profiles, and default", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		initial := `{
  "default": "other",
  "profiles": {
    "work": {
      "hostname": "work-bridge",
      "state-dir": "/tmp/work-state",
      "private": true,
      "preserve-host": true,
      "rewrite-origin": false,
      "open": true,
      "verbose": true,
      "http": ["3774=http://old:80"],
      "proxy": "1055",
      "proxy-user": "alice",
      "proxy-pass": "oldsecret",
      "exit-node": "old-exit"
    },
    "other": {
      "proxy": "1066"
    }
  }
}`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatalf("write initial config: %v", err)
		}

		res, err := SaveProfile(SaveProfileOptions{
			Path:          cfgPath,
			ActiveProfile: "work",
			TargetProfile: "", // save to active
			Snapshot: ProfileSnapshot{
				TCP:      []string{"127.0.0.1:2222=100.64.0.1:22"},
				Proxy:    "", // proxy disabled now -> must clear stale proxy-user & proxy-pass too
				ExitNode: "", // exit cleared
			},
		})
		if err != nil {
			t.Fatalf("SaveProfile update failed: %v", err)
		}
		if res.Profile != "work" || res.Created {
			t.Fatalf("unexpected save result: %+v", res)
		}

		cf, err := LoadConfigFile(cfgPath)
		if err != nil {
			t.Fatalf("LoadConfigFile: %v", err)
		}
		if cf.Default != "other" {
			t.Fatalf("Default changed to %q, want other", cf.Default)
		}
		if other, ok := cf.Profiles["other"]; !ok || other.Proxy == nil || *other.Proxy != "1066" {
			t.Fatalf("other profile was modified: %+v", other)
		}
		work := cf.Profiles["work"]
		if work.Hostname == nil || *work.Hostname != "work-bridge" ||
			work.StateDir == nil || *work.StateDir != "/tmp/work-state" ||
			work.Private == nil || !*work.Private ||
			work.PreserveHost == nil || !*work.PreserveHost ||
			work.RewriteOrigin == nil || *work.RewriteOrigin ||
			work.Open == nil || !*work.Open ||
			work.Verbose == nil || !*work.Verbose {
			t.Fatalf("unrelated profile settings were not preserved: %+v", work)
		}
		if work.HTTP != nil || work.ProxyUser != nil || work.ProxyPass != nil || work.ExitNode != nil {
			t.Fatalf("stale live fields not cleared: http=%v user=%v pass=%v exit=%v", work.HTTP, work.ProxyUser, work.ProxyPass, work.ExitNode)
		}
		if work.Proxy == nil || *work.Proxy != "" {
			t.Fatalf("expected explicit empty proxy, got %#v", work.Proxy)
		}
		if work.TCP == nil || len(*work.TCP) != 1 || (*work.TCP)[0] != "127.0.0.1:2222=100.64.0.1:22" {
			t.Fatalf("unexpected saved tcp rules: %#v", work.TCP)
		}
	})

	t.Run("refuses to silently overwrite another existing profile", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		initial := `{"profiles":{"work":{"proxy":"1055"},"home":{"proxy":"1066"}}}`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		_, err := SaveProfile(SaveProfileOptions{
			Path:          cfgPath,
			ActiveProfile: "work",
			TargetProfile: "home",
			Snapshot:      ProfileSnapshot{Proxy: "127.0.0.1:1099"},
		})
		if !errors.Is(err, ErrProfileExists) {
			t.Fatalf("expected ErrProfileExists, got %v", err)
		}

		// Verify "home" was untouched on disk.
		cf, err := LoadConfigFile(cfgPath)
		if err != nil {
			t.Fatalf("LoadConfigFile: %v", err)
		}
		if cf.Profiles["home"].Proxy == nil || *cf.Profiles["home"].Proxy != "1066" {
			t.Fatalf("home profile was overwritten: %+v", cf.Profiles["home"])
		}
	})

	t.Run("rejects empty target without active profile, invalid names, disabled path, and corrupt disk file", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")

		if _, err := SaveProfile(SaveProfileOptions{Path: "", TargetProfile: "work"}); err == nil {
			t.Fatalf("expected error for empty path")
		}
		if _, err := SaveProfile(SaveProfileOptions{Path: cfgPath, ActiveProfile: "", TargetProfile: ""}); err == nil {
			t.Fatalf("expected error when no active profile and no target name")
		}
		for _, bad := range []string{" ", " work", "work ", "bad\nname"} {
			if _, err := SaveProfile(SaveProfileOptions{Path: cfgPath, TargetProfile: bad}); err == nil {
				t.Fatalf("expected error for invalid profile name %q", bad)
			}
		}

		// Corrupt existing file must not be clobbered.
		corrupt := "{not valid json"
		if err := os.WriteFile(cfgPath, []byte(corrupt), 0o600); err != nil {
			t.Fatalf("write corrupt file: %v", err)
		}
		if _, err := SaveProfile(SaveProfileOptions{Path: cfgPath, TargetProfile: "work"}); err == nil {
			t.Fatalf("expected error loading corrupt config file")
		}
		got, err := os.ReadFile(cfgPath)
		if err != nil || !strings.EqualFold(string(got), corrupt) {
			t.Fatalf("corrupt config file was modified: %q (%v)", string(got), err)
		}
	})
}
