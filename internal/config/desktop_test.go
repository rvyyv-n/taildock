package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopNoTrayAtSignInAndAutostartFlags(t *testing.T) {
	fakeHost := func() string { return "workstation-taildock" }
	envFn := func(string) string { return "" }

	writeCfg := func(t *testing.T, dir, content string) string {
		t.Helper()
		cfgDir := filepath.Join(dir, "taildock")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		path := filepath.Join(cfgDir, "config.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return path
	}

	t.Run("desktop implies UI and disables implicit default proxy", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-desktop"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.Desktop || !cfg.UI || cfg.NoTray || cfg.AtSignIn || cfg.Autostart != "" {
			t.Fatalf("unexpected desktop flags: desktop=%v ui=%v noTray=%v atSignIn=%v autostart=%q",
				cfg.Desktop, cfg.UI, cfg.NoTray, cfg.AtSignIn, cfg.Autostart)
		}
		if cfg.UIListenAddr != "127.0.0.1:8282" {
			t.Fatalf("UIListenAddr = %q, want 127.0.0.1:8282", cfg.UIListenAddr)
		}
		if cfg.ProxyAddr != "" || cfg.HasListeners() {
			t.Fatalf("expected no implicit default proxy in desktop mode, got proxy=%q", cfg.ProxyAddr)
		}
	})

	t.Run("desktop with no-tray and custom ui-port", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-desktop", "-no-tray", "-ui-port", "9191"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.Desktop || !cfg.UI || !cfg.NoTray || cfg.UIListenAddr != "127.0.0.1:9191" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("no-tray alone preserves terminal defaults", func(t *testing.T) {
		tmp := t.TempDir()
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-no-tray"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Desktop || cfg.UI || !cfg.NoTray || cfg.ProxyAddr != DefaultProxyAddr {
			t.Fatalf("terminal defaults changed: desktop=%v ui=%v noTray=%v proxy=%q",
				cfg.Desktop, cfg.UI, cfg.NoTray, cfg.ProxyAddr)
		}
	})

	t.Run("diagnostic defaults remain unchanged", func(t *testing.T) {
		tmp := t.TempDir()
		writeCfg(t, tmp, `{"default":"work","profiles":{"work":{"tcp":["2222=100.64.0.1:22"]}}}`)
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-peers"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Desktop || cfg.UI || cfg.AtSignIn || cfg.Autostart != "" || cfg.HasListeners() {
			t.Fatalf("diagnostic defaults changed: %+v", cfg)
		}
	})

	t.Run("at-sign-in requires explicit valid profile and never falls back to default", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeCfg(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {"tcp": ["2222=100.64.0.1:22"]},
				"empty": {},
				"broken": {"tcp": ["not-a-valid-mapping"]}
			}
		}`)
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		// Missing -profile must fail even though config has "default": "work".
		if _, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in without explicit -profile")
		}
		// Empty -profile must fail.
		if _, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in", "-profile", ""}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in with empty -profile")
		}
		// Missing profile name must fail.
		if _, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in", "-profile", "missing"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in with missing profile")
		}
		// Broken saved profile must fail even with CLI override.
		if _, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in", "-profile", "broken", "-tcp", "2222=100.64.0.1:22"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in with broken saved profile")
		}
		// -config "" must fail.
		if _, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in", "-config", "", "-profile", "work"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in with -config \"\"")
		}
		// Diagnostic combination must fail.
		if _, err := parseFlagsWithEnv([]string{"-at-sign-in", "-profile", "work", "-peers"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -at-sign-in with -peers")
		}

		// Valid explicit profile succeeds.
		cfg, err := parseFlagsWithEnv([]string{"-desktop", "-at-sign-in", "-config", cfgPath, "-profile", "work"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error for valid -at-sign-in: %v", err)
		}
		if !cfg.Desktop || !cfg.UI || !cfg.AtSignIn || cfg.ProfileName != "work" || cfg.ConfigPath != cfgPath {
			t.Fatalf("unexpected config: %+v", cfg)
		}
		if len(cfg.TCPForwards) != 1 || cfg.TCPForwards[0].ListenAddr != "127.0.0.1:2222" {
			t.Fatalf("unexpected TCPForwards: %+v", cfg.TCPForwards)
		}

		// Empty saved profile with -at-sign-in does not implicitly expose default proxy.
		cfgEmpty, err := parseFlagsWithEnv([]string{"-at-sign-in", "-profile", "empty"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error for empty profile with -at-sign-in: %v", err)
		}
		if cfgEmpty.ProxyAddr != "" || cfgEmpty.HasListeners() {
			t.Fatalf("expected no implicit proxy for -at-sign-in empty profile, got %q", cfgEmpty.ProxyAddr)
		}
	})

	t.Run("autostart enable and systemd require explicit valid saved profile", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeCfg(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {"proxy": "1055", "proxy-user": "alice", "proxy-pass": "secret"},
				"broken": {"proxy": "1055", "proxy-user": "alice"}
			}
		}`)
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		for _, mode := range []string{"enable", "systemd", " ENABLE ", "SystemD"} {
			cfg, err := parseFlagsWithEnv([]string{"-autostart", mode, "-profile", "work"}, &out, envFn, cfgFn, fakeHost)
			if err != nil {
				t.Fatalf("autostart %q with valid profile failed: %v", mode, err)
			}
			wantMode := strings.ToLower(strings.TrimSpace(mode))
			if cfg.Autostart != wantMode || cfg.ProfileName != "work" || cfg.ConfigPath != cfgPath {
				t.Fatalf("got autostart=%q profile=%q config=%q, want %q/work/%q",
					cfg.Autostart, cfg.ProfileName, cfg.ConfigPath, wantMode, cfgPath)
			}
		}

		// Reject missing -profile even with config "default".
		if _, err := parseFlagsWithEnv([]string{"-autostart", "enable"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -autostart enable without -profile")
		}
		if _, err := parseFlagsWithEnv([]string{"-autostart", "systemd"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -autostart systemd without -profile")
		}
		// Reject invalid saved profile even if CLI passes valid -proxy-pass override.
		if _, err := parseFlagsWithEnv([]string{"-autostart", "enable", "-profile", "broken", "-proxy-pass", "override"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -autostart enable on invalid saved profile")
		}
		// Reject missing profile.
		if _, err := parseFlagsWithEnv([]string{"-autostart", "enable", "-profile", "nope"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for missing profile")
		}
		// Reject invalid action values.
		for _, bad := range []string{"", "   ", "on", "off", "launchd"} {
			if _, err := parseFlagsWithEnv([]string{"-autostart", bad}, &out, envFn, cfgFn, fakeHost); err == nil {
				t.Fatalf("expected error for -autostart %q", bad)
			}
		}
		// Reject conflicting action flags.
		for _, args := range [][]string{
			{"-autostart", "enable", "-profile", "work", "-at-sign-in"},
			{"-autostart", "enable", "-profile", "work", "-peers"},
			{"-autostart", "enable", "-profile", "work", "-ping", "peer1"},
			{"-autostart", "disable", "-peers"},
			{"-autostart", "disable", "-at-sign-in"},
		} {
			if _, err := parseFlagsWithEnv(args, &out, envFn, cfgFn, fakeHost); err == nil {
				t.Fatalf("expected error for conflicting args %v", args)
			}
		}
	})

	t.Run("autostart disable succeeds even when config is corrupt or missing", func(t *testing.T) {
		tmp := t.TempDir()
		corruptPath := writeCfg(t, tmp, `{not valid json`)
		cfgFn := func() (string, error) { return tmp, nil }
		var out bytes.Buffer

		cfg, err := parseFlagsWithEnv([]string{"-autostart", "disable"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("expected -autostart disable to succeed with corrupt default config, got: %v", err)
		}
		if cfg.Autostart != "disable" || cfg.HasListeners() {
			t.Fatalf("unexpected disable config: %+v", cfg)
		}

		// Also succeeds if caller passed a broken explicit -config and nonexistent -profile.
		cfg2, err := parseFlagsWithEnv([]string{"-autostart", "disable", "-config", corruptPath, "-profile", "missing"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("expected -autostart disable to ignore broken explicit config/profile, got: %v", err)
		}
		if cfg2.Autostart != "disable" {
			t.Fatalf("Autostart = %q, want disable", cfg2.Autostart)
		}
	})
}
