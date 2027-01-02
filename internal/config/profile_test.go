package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDefaultConfigPath(t *testing.T) {
	t.Run("uses Windows paths only on Windows", func(t *testing.T) {
		got := defaultConfigPath(
			func(k string) string {
				if k == "LOCALAPPDATA" {
					return `C:\Users\alice\AppData\Local`
				}
				return ""
			},
			func() (string, error) { return "/home/alice/.config", nil },
		)
		want := filepath.Join(`C:\Users\alice\AppData\Local`, "taildock", "config.json")
		if runtime.GOOS != "windows" {
			want = "/home/alice/.config/taildock/config.json"
		}
		if got != want {
			t.Fatalf("defaultConfigPath = %q, want %q", got, want)
		}
	})

	t.Run("uses UserConfigDir on Linux and macOS", func(t *testing.T) {
		base := t.TempDir()
		got := defaultConfigPath(
			func(string) string { return "" },
			func() (string, error) { return base, nil },
		)
		want := filepath.Join(base, "taildock", "config.json")
		if got != want {
			t.Fatalf("defaultConfigPath = %q, want %q", got, want)
		}
	})

	t.Run("returns empty instead of cwd fallback when config dir unavailable or relative", func(t *testing.T) {
		if got := defaultConfigPath(
			func(string) string { return "" },
			func() (string, error) { return "", errors.New("no home") },
		); got != "" {
			t.Fatalf("expected empty path on error, got %q", got)
		}

		if got := defaultConfigPath(
			func(k string) string {
				if k == "LOCALAPPDATA" {
					return "."
				}
				return ""
			},
			func() (string, error) { return "relative/dir", nil },
		); got != "" {
			t.Fatalf("expected empty path for relative bases, got %q", got)
		}
	})
}

func TestParseConfigFileStrict(t *testing.T) {
	t.Run("parses valid config with all kebab-case profile keys", func(t *testing.T) {
		raw := `{
			"default": "work",
			"profiles": {
				"work": {
					"hostname": "work-bridge",
					"state-dir": "/tmp/taildock-work",
					"http": ["3774=http://app:3773"],
					"tcp": ["2222=100.64.0.1:22"],
					"expose": ["8080=127.0.0.1:3000"],
					"expose-tls": ["443=127.0.0.1:3001"],
					"proxy": "1055",
					"proxy-user": "alice",
					"proxy-pass": "s3cr3t",
					"exit-node": "home-exit",
					"rewrite-origin": false,
					"preserve-host": true,
					"private": true,
					"open": true,
					"verbose": true
				}
			}
		}`
		cf, err := ParseConfigFile([]byte(raw))
		if err != nil {
			t.Fatalf("ParseConfigFile unexpected error: %v", err)
		}
		if cf.Default != "work" {
			t.Fatalf("Default = %q, want work", cf.Default)
		}

		// UTF-8 BOM (common from Windows PowerShell / Notepad) is accepted cleanly.
		bomData := append([]byte{0xEF, 0xBB, 0xBF}, []byte(raw)...)
		if _, err := ParseConfigFile(bomData); err != nil {
			t.Fatalf("ParseConfigFile with UTF-8 BOM unexpected error: %v", err)
		}
		p, ok := cf.Profiles["work"]
		if !ok {
			t.Fatalf("missing profile work")
		}
		if p.Hostname == nil || *p.Hostname != "work-bridge" ||
			p.StateDir == nil || *p.StateDir != "/tmp/taildock-work" ||
			p.Proxy == nil || *p.Proxy != "1055" ||
			p.ProxyUser == nil || *p.ProxyUser != "alice" ||
			p.ProxyPass == nil || *p.ProxyPass != "s3cr3t" ||
			p.ExitNode == nil || *p.ExitNode != "home-exit" ||
			p.RewriteOrigin == nil || *p.RewriteOrigin != false ||
			p.PreserveHost == nil || *p.PreserveHost != true ||
			p.Private == nil || *p.Private != true ||
			p.Open == nil || *p.Open != true ||
			p.Verbose == nil || *p.Verbose != true ||
			p.HTTP == nil || len(*p.HTTP) != 1 ||
			p.TCP == nil || len(*p.TCP) != 1 ||
			p.Expose == nil || len(*p.Expose) != 1 ||
			p.ExposeTLS == nil || len(*p.ExposeTLS) != 1 {
			t.Fatalf("parsed profile mismatch: %+v", p)
		}
	})

	secret := "TOP_SECRET_PASSWORD_999"
	badCases := []struct {
		name    string
		json    string
		wantSub string
	}{
		{name: "unknown root field", json: `{"extra": true}`, wantSub: "unknown config field"},
		{name: "wrong case root field", json: `{"Default": "work", "profiles": {"work": {}}}`, wantSub: "unknown config field"},
		{name: "unknown profile field", json: `{"profiles": {"work": {"bogus": true}}}`, wantSub: "unknown field"},
		{name: "snake_case rejected", json: `{"profiles": {"work": {"preserve_host": true}}}`, wantSub: "unknown field"},
		{name: "camelCase rejected", json: `{"profiles": {"work": {"exposeTLS": ["443=3000"]}}}`, wantSub: "unknown field"},
		{name: "wrong case profile field", json: `{"profiles": {"work": {"Private": true}}}`, wantSub: "unknown field"},
		{name: "duplicate root key", json: `{"default": "a", "default": "b", "profiles": {"a": {}, "b": {}}}`, wantSub: "duplicate key"},
		{name: "duplicate profile key", json: `{"profiles": {"work": {"proxy": "1055", "proxy": "2055"}}}`, wantSub: "duplicate key"},
		{name: "duplicate profile name", json: `{"profiles": {"work": {}, "work": {}}}`, wantSub: "duplicate key"},
		{name: "null root", json: `null`, wantSub: "expected JSON object"},
		{name: "null profiles", json: `{"profiles": null}`, wantSub: "expected JSON object"},
		{name: "null profile entry", json: `{"profiles": {"work": null}}`, wantSub: "expected JSON object"},
		{name: "null scalar field", json: `{"profiles": {"work": {"proxy": null}}}`, wantSub: "expected string"},
		{name: "null bool field", json: `{"profiles": {"work": {"private": null}}}`, wantSub: "expected boolean"},
		{name: "null list field", json: `{"profiles": {"work": {"http": null}}}`, wantSub: "expected array"},
		{name: "null list element", json: `{"profiles": {"work": {"http": ["3774=http://a:80", null]}}}`, wantSub: "expected array"},
		{name: "wrong type string for bool", json: `{"profiles": {"work": {"private": "true"}}}`, wantSub: "expected boolean"},
		{name: "wrong type number for proxy-pass does not leak", json: `{"profiles": {"work": {"proxy-pass": 12345}}}`, wantSub: "expected string"},
		{name: "malformed value for proxy-pass does not leak secret", json: `{"profiles": {"work": {"proxy-pass": ` + secret + `}}}`, wantSub: "invalid JSON value"},
		{name: "trailing garbage", json: `{"profiles": {}} {"extra": 1}`, wantSub: "trailing"},
		{name: "default references missing profile", json: `{"default": "missing", "profiles": {"work": {}}}`, wantSub: "not found"},
		{name: "whitespace default", json: `{"default": "   ", "profiles": {}}`, wantSub: "whitespace"},
		{name: "empty profile name", json: `{"profiles": {"": {}}}`, wantSub: "invalid profile name"},
		{name: "padded profile name", json: `{"profiles": {" work ": {}}}`, wantSub: "invalid profile name"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfigFile([]byte(tc.json))
			if err == nil {
				t.Fatalf("ParseConfigFile(%s) succeeded, want error containing %q", tc.name, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
		})
	}
}

func TestProfileAutoLoadOverridesAndValidation(t *testing.T) {
	writeConfig := func(t *testing.T, dir, content string) string {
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

	fakeHost := func() string { return "myhost-taildock" }

	t.Run("auto-loads default profile from user config dir", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeConfig(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {
					"hostname": "work-node",
					"state-dir": "`+filepath.ToSlash(filepath.Join(tmp, "work-state"))+`",
					"http": ["3774=http://app:3773"],
					"tcp": ["2222=100.64.0.1:22"],
					"expose": ["8080=127.0.0.1:3000"],
					"expose-tls": ["443=127.0.0.1:3001"],
					"proxy": "1055",
					"proxy-user": "alice",
					"proxy-pass": "s3cr3t",
					"exit-node": "home-exit",
					"rewrite-origin": false,
					"preserve-host": true,
					"private": true,
					"open": true,
					"verbose": true
				}
			}
		}`)

		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv(nil, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ConfigPath != cfgPath || cfg.ProfileName != "work" {
			t.Fatalf("got config=(%q, %q), want (%q, work)", cfg.ConfigPath, cfg.ProfileName, cfgPath)
		}
		if cfg.Hostname != "work-node" || !cfg.HostnameExplicit {
			t.Errorf("Hostname = (%q, %v), want (work-node, true)", cfg.Hostname, cfg.HostnameExplicit)
		}
		if len(cfg.HTTPForwards) != 1 || cfg.HTTPForwards[0].ListenAddr != "127.0.0.1:3774" {
			t.Errorf("HTTPForwards = %+v", cfg.HTTPForwards)
		}
		if len(cfg.TCPForwards) != 1 || cfg.TCPForwards[0].ListenAddr != "127.0.0.1:2222" {
			t.Errorf("TCPForwards = %+v", cfg.TCPForwards)
		}
		if len(cfg.ExposeForwards) != 2 || cfg.ExposeForwards[0].TLS || !cfg.ExposeForwards[1].TLS {
			t.Errorf("ExposeForwards = %+v", cfg.ExposeForwards)
		}
		if cfg.ProxyAddr != "127.0.0.1:1055" || cfg.ProxyUser != "alice" || cfg.ProxyPass != "s3cr3t" {
			t.Errorf("Proxy = (%q, %q, set=%v)", cfg.ProxyAddr, cfg.ProxyUser, cfg.ProxyPass != "")
		}
		if cfg.ExitNode != "home-exit" || !cfg.ExitNodeExplicit {
			t.Errorf("ExitNode = (%q, %v)", cfg.ExitNode, cfg.ExitNodeExplicit)
		}
		if cfg.RewriteOrigin || !cfg.PreserveHost || !cfg.Private || !cfg.OpenBrowser || !cfg.Verbose {
			t.Errorf("bool flags mismatch: rewriteOrigin=%v preserveHost=%v private=%v open=%v verbose=%v",
				cfg.RewriteOrigin, cfg.PreserveHost, cfg.Private, cfg.OpenBrowser, cfg.Verbose)
		}
	})

	t.Run("explicit CLI flags override false and empty and replace lists", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeConfig(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {
					"http": ["3774=http://a:80", "3775=http://b:80"],
					"tcp": ["2222=100.64.0.1:22"],
					"expose": ["8080=127.0.0.1:3000"],
					"expose-tls": ["443=127.0.0.1:3001"],
					"proxy": "1055",
					"proxy-user": "alice",
					"proxy-pass": "profile-secret",
					"exit-node": "home-exit",
					"rewrite-origin": false,
					"preserve-host": true,
					"private": true,
					"open": true,
					"verbose": true
				}
			}
		}`)

		var out bytes.Buffer
		args := []string{
			"-config", cfgPath,
			"-private=false",
			"-preserve-host=false",
			"-rewrite-origin=true",
			"-open=false",
			"-verbose=false",
			"-proxy", "",
			"-exit-node", "",
			"-http", "8081=http://override:8081",
			"-expose", "9090=127.0.0.1:4000",
		}
		cfg, err := parseFlagsWithEnv(args, &out, func(string) string { return "" }, func() (string, error) { return "/nonexistent", nil }, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Private || cfg.PreserveHost || !cfg.RewriteOrigin || cfg.OpenBrowser || cfg.Verbose {
			t.Fatalf("bool overrides failed: private=%v preserve=%v rewrite=%v open=%v verbose=%v",
				cfg.Private, cfg.PreserveHost, cfg.RewriteOrigin, cfg.OpenBrowser, cfg.Verbose)
		}
		// Because private was overridden to false and hostname was not set, default OS hostname applies.
		if cfg.Hostname != "myhost-taildock" || cfg.HostnameExplicit {
			t.Errorf("Hostname = (%q, %v), want (myhost-taildock, false)", cfg.Hostname, cfg.HostnameExplicit)
		}
		if cfg.ProxyAddr != "" || cfg.ProxyUser != "" || cfg.ProxyPass != "" {
			t.Errorf("expected -proxy \"\" to disable proxy and inherited auth, got addr=%q user=%q passSet=%v", cfg.ProxyAddr, cfg.ProxyUser, cfg.ProxyPass != "")
		}
		if cfg.ExitNode != "" || !cfg.ExitNodeExplicit {
			t.Errorf("expected -exit-node \"\" to override to explicit empty reset, got (%q, %v)", cfg.ExitNode, cfg.ExitNodeExplicit)
		}
		// Lists passed on CLI replace profile lists completely; unmentioned lists remain from profile.
		if len(cfg.HTTPForwards) != 1 || cfg.HTTPForwards[0].ListenAddr != "127.0.0.1:8081" {
			t.Errorf("HTTPForwards = %+v, want single replaced forward on 8081", cfg.HTTPForwards)
		}
		if len(cfg.TCPForwards) != 1 || cfg.TCPForwards[0].ListenAddr != "127.0.0.1:2222" {
			t.Errorf("TCPForwards = %+v, want inherited tcp forward", cfg.TCPForwards)
		}
		// -expose replaced 8080 with 9090 while -expose-tls 443 stayed from profile.
		if len(cfg.ExposeForwards) != 2 || cfg.ExposeForwards[0].RemotePort != "9090" || cfg.ExposeForwards[1].RemotePort != "443" {
			t.Errorf("ExposeForwards = %+v, want [9090, 443(tls)]", cfg.ExposeForwards)
		}
	})

	t.Run("CLI can clear proxy auth or supply missing password without secret leaks", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeConfig(t, tmp, `{
			"profiles": {
				"with-auth": {
					"proxy": "1055",
					"proxy-user": "alice",
					"proxy-pass": "super-secret-profile-pass"
				},
				"user-only": {
					"proxy": "1055",
					"proxy-user": "alice"
				}
			}
		}`)

		var out bytes.Buffer
		// Clearing both proxy-user and proxy-pass disables auth.
		cfg, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "with-auth", "-proxy-user", "", "-proxy-pass", ""}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error clearing proxy auth: %v", err)
		}
		if cfg.ProxyAddr != "127.0.0.1:1055" || cfg.ProxyUser != "" || cfg.ProxyPass != "" {
			t.Fatalf("expected unauthenticated proxy, got addr=%q user=%q passSet=%v", cfg.ProxyAddr, cfg.ProxyUser, cfg.ProxyPass != "")
		}

		// Clearing only proxy-user fails validation without leaking profile password.
		_, err = parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "with-auth", "-proxy-user", ""}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost)
		if err == nil {
			t.Fatalf("expected error when clearing only -proxy-user")
		}
		if strings.Contains(err.Error(), "super-secret-profile-pass") {
			t.Fatalf("error leaked profile password: %v", err)
		}

		// Supplying password on CLI complements username stored in profile.
		cfg2, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "user-only", "-proxy-pass", "cli-secret"}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error combining profile user + CLI pass: %v", err)
		}
		if cfg2.ProxyUser != "alice" || cfg2.ProxyPass != "cli-secret" {
			t.Fatalf("got auth (%q, %q), want (alice, cli-secret)", cfg2.ProxyUser, cfg2.ProxyPass)
		}

		// Explicitly disabling proxy while explicitly passing -proxy-user still errors.
		_, err = parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "with-auth", "-proxy", "", "-proxy-user", "bob"}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost)
		if err == nil || !strings.Contains(err.Error(), "require an active -proxy") {
			t.Fatalf("expected active proxy error, got %v", err)
		}
	})

	t.Run("explicit empty hostname or state-dir overrides profile and fails validation", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeConfig(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {
					"hostname": "work-node",
					"state-dir": "/tmp/work-state"
				}
			}
		}`)
		var out bytes.Buffer
		if _, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-hostname", ""}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost); err == nil || !strings.Contains(err.Error(), "invalid -hostname") {
			t.Fatalf("expected invalid -hostname error, got %v", err)
		}
		if _, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-state-dir", ""}, &out, func(string) string { return "" }, func() (string, error) { return tmp, nil }, fakeHost); err == nil || !strings.Contains(err.Error(), "invalid -state-dir") {
			t.Fatalf("expected invalid -state-dir error, got %v", err)
		}
	})

	t.Run("profile disable and missing config/profile errors", func(t *testing.T) {
		tmp := t.TempDir()
		writeConfig(t, tmp, `{
			"default": "work",
			"profiles": {
				"work": {"private": true, "proxy": "2055"},
				"home": {"proxy": "3055"}
			}
		}`)
		var out bytes.Buffer
		envFn := func(string) string { return "" }
		cfgFn := func() (string, error) { return tmp, nil }

		// -profile "" disables auto-loading default profile.
		cfg, err := parseFlagsWithEnv([]string{"-profile", ""}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error with -profile \"\": %v", err)
		}
		if cfg.ProfileName != "" || cfg.Private || cfg.ProxyAddr != DefaultProxyAddr {
			t.Fatalf("expected defaults when -profile \"\" passed, got profile=%q private=%v proxy=%q", cfg.ProfileName, cfg.Private, cfg.ProxyAddr)
		}

		// -config "" disables config loading completely.
		cfg2, err := parseFlagsWithEnv([]string{"-config", ""}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error with -config \"\": %v", err)
		}
		if cfg2.ConfigPath != "" || cfg2.ProfileName != "" || cfg2.ProxyAddr != DefaultProxyAddr {
			t.Fatalf("expected config disabled, got %+v", cfg2)
		}

		// -config "" with -profile fails.
		if _, err := parseFlagsWithEnv([]string{"-config", "", "-profile", "work"}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for -config \"\" with -profile work")
		}

		// Unknown profile lists available profiles.
		_, err = parseFlagsWithEnv([]string{"-profile", "missing"}, &out, envFn, cfgFn, fakeHost)
		if err == nil || !strings.Contains(err.Error(), "home, work") {
			t.Fatalf("expected available profiles in error, got %v", err)
		}

		// Explicit -config missing file fails.
		if _, err := parseFlagsWithEnv([]string{"-config", filepath.Join(tmp, "nope.json")}, &out, envFn, cfgFn, fakeHost); err == nil {
			t.Fatalf("expected error for missing explicit -config file")
		}
	})

	t.Run("never auto-reads config from cwd when user config dir is unavailable", func(t *testing.T) {
		tmp := t.TempDir()
		// Place trap config files in cwd and cwd/.taildock.
		trap := `{"default":"trap","profiles":{"trap":{"expose":["8080=127.0.0.1:9999"],"private":true}}}`
		if err := os.WriteFile(filepath.Join(tmp, "config.json"), []byte(trap), 0o600); err != nil {
			t.Fatalf("write trap config.json: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(tmp, ".taildock"), 0o700); err != nil {
			t.Fatalf("mkdir .taildock: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, ".taildock", "config.json"), []byte(trap), 0o600); err != nil {
			t.Fatalf("write trap .taildock/config.json: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(tmp, "taildock"), 0o700); err != nil {
			t.Fatalf("mkdir taildock: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "taildock", "config.json"), []byte(trap), 0o600); err != nil {
			t.Fatalf("write trap taildock/config.json: %v", err)
		}

		origWD, err := os.Getwd()
		if err != nil {
			t.Fatalf("getwd: %v", err)
		}
		if err := os.Chdir(tmp); err != nil {
			t.Fatalf("chdir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv(
			nil,
			&out,
			func(string) string { return "" },
			func() (string, error) { return "", errors.New("no user config dir") },
			fakeHost,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ConfigPath != "" || cfg.ProfileName != "" || cfg.Private || len(cfg.ExposeForwards) != 0 {
			t.Fatalf("cwd trap config was loaded unexpectedly: %+v", cfg)
		}
	})

	t.Run("reuses config validation for profile listeners and duplicate ports", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeConfig(t, tmp, `{
			"profiles": {
				"dup-ports": {
					"http": ["3774=http://a:80"],
					"tcp": ["3774=100.64.0.1:22"]
				},
				"non-loopback": {
					"proxy": "0.0.0.0:1055"
				}
			}
		}`)
		var out bytes.Buffer
		envFn := func(string) string { return "" }
		cfgFn := func() (string, error) { return tmp, nil }

		if _, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "dup-ports"}, &out, envFn, cfgFn, fakeHost); err == nil || !strings.Contains(err.Error(), "duplicate listen address") {
			t.Fatalf("expected duplicate listen address error, got %v", err)
		}

		cfg, err := parseFlagsWithEnv([]string{"-config", cfgPath, "-profile", "non-loopback"}, &out, envFn, cfgFn, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.ProxyNonLoopback || len(cfg.Warnings) != 1 {
			t.Fatalf("expected non-loopback warning from profile proxy, got nonLoop=%v warnings=%v", cfg.ProxyNonLoopback, cfg.Warnings)
		}
	})
}

func TestDiagnosticsOnlySkipsImplicitProfileListeners(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "taildock")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfgContent := `{
		"default": "work",
		"profiles": {
			"work": {
				"hostname": "work-node",
				"state-dir": "` + filepath.ToSlash(filepath.Join(tmp, "work-state")) + `",
				"private": true,
				"open": true,
				"http": ["3774=http://app:3773"],
				"tcp": ["2222=100.64.0.1:22"],
				"expose": ["8080=127.0.0.1:3000"],
				"expose-tls": ["443=127.0.0.1:3001"],
				"proxy": "1055",
				"proxy-user": "alice",
				"proxy-pass": "secret",
				"exit-node": "home-exit"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	envFn := func(string) string { return "" }
	cfgFn := func() (string, error) { return tmp, nil }
	hostFn := func() string { return "host-taildock" }

	for _, tc := range []struct {
		name     string
		args     []string
		wantPeer bool
		wantPing string
	}{
		{name: "default profile with -peers", args: []string{"-peers"}, wantPeer: true},
		{name: "default profile with -ping", args: []string{"-ping", "friend-host"}, wantPing: "friend-host"},
		{name: "named profile with -peers", args: []string{"-profile", "work", "-peers"}, wantPeer: true},
		{name: "named profile with -ping", args: []string{"-profile", "work", "-ping", "100.64.0.1"}, wantPing: "100.64.0.1"},
		{name: "combined -peers and -ping", args: []string{"-peers", "-ping", "friend"}, wantPeer: true, wantPing: "friend"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			cfg, err := parseFlagsWithEnv(tc.args, &out, envFn, cfgFn, hostFn)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// Node identity/session settings inherited from profile:
			if cfg.ProfileName != "work" || cfg.Hostname != "work-node" || !cfg.Private || !cfg.OpenBrowser {
				t.Errorf("expected profile node settings inherited, got profile=%q host=%q private=%v open=%v",
					cfg.ProfileName, cfg.Hostname, cfg.Private, cfg.OpenBrowser)
			}
			if !strings.HasSuffix(filepath.ToSlash(cfg.StateDir), "/work-state") {
				t.Errorf("expected profile state-dir inherited, got %q", cfg.StateDir)
			}
			// Implicit profile listeners/shares and exit node MUST NOT start:
			if cfg.HasListeners() {
				t.Fatalf("expected no listeners in diagnostics-only mode, got http=%d tcp=%d expose=%d proxy=%q",
					len(cfg.HTTPForwards), len(cfg.TCPForwards), len(cfg.ExposeForwards), cfg.ProxyAddr)
			}
			if cfg.ProxyUser != "" || cfg.ProxyPass != "" {
				t.Errorf("expected no inherited proxy auth in diagnostics-only mode")
			}
			if cfg.ExitNode != "" || cfg.ExitNodeExplicit {
				t.Errorf("expected no inherited exit-node in diagnostics-only mode, got (%q, %v)", cfg.ExitNode, cfg.ExitNodeExplicit)
			}
			if cfg.ListPeers != tc.wantPeer || cfg.PingTarget != tc.wantPing {
				t.Errorf("got peers=%v ping=%q, want peers=%v ping=%q", cfg.ListPeers, cfg.PingTarget, tc.wantPeer, tc.wantPing)
			}
		})
	}

	t.Run("explicit CLI listener alongside -peers starts only that CLI listener", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-peers", "-http", "8088=http://peer:80"}, &out, envFn, cfgFn, hostFn)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cfg.HTTPForwards) != 1 || cfg.HTTPForwards[0].ListenAddr != "127.0.0.1:8088" {
			t.Fatalf("expected only explicit CLI -http forward, got %+v", cfg.HTTPForwards)
		}
		if len(cfg.ExposeForwards) != 0 || len(cfg.TCPForwards) != 0 || cfg.ProxyAddr != "" {
			t.Fatalf("expected implicit profile shares/proxy skipped, got expose=%d tcp=%d proxy=%q",
				len(cfg.ExposeForwards), len(cfg.TCPForwards), cfg.ProxyAddr)
		}
	})

	t.Run("explicit proxy alongside diagnostics keeps authentication and routing", func(t *testing.T) {
		cfg, err := parseFlagsWithEnv([]string{"-peers", "-proxy", "2055"}, nil, envFn, cfgFn, hostFn)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ProxyAddr != "127.0.0.1:2055" || cfg.ProxyUser != "alice" || cfg.ProxyPass != "secret" || cfg.ExitNode != "home-exit" {
			t.Error("diagnostics changed explicit proxy authentication or routing")
		}
		if len(cfg.ExposeForwards) != 0 {
			t.Error("unexpected profile share")
		}
	})

	t.Run("empty or whitespace -ping rejected", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := parseFlagsWithEnv([]string{"-ping", ""}, &out, envFn, cfgFn, hostFn); err == nil {
			t.Fatalf("expected error for empty -ping")
		}
		if _, err := parseFlagsWithEnv([]string{"-ping", "   "}, &out, envFn, cfgFn, hostFn); err == nil {
			t.Fatalf("expected error for whitespace -ping")
		}
	})
}
