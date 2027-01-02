package config

import (
	"bytes"
	"net"
	"strings"
	"testing"
)

func TestNormalizeListenAddr(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantAddr    string
		wantNonLoop bool
		wantErr     bool
	}{
		{name: "bare port", input: "3774", wantAddr: "127.0.0.1:3774", wantNonLoop: false},
		{name: "shorthand colon port", input: ":3774", wantAddr: "127.0.0.1:3774", wantNonLoop: false},
		{name: "ephemeral shorthand", input: ":0", wantAddr: "127.0.0.1:0", wantNonLoop: false},
		{name: "explicit loopback ipv4", input: "127.0.0.1:1055", wantAddr: "127.0.0.1:1055", wantNonLoop: false},
		{name: "other loopback ipv4", input: "127.0.0.2:1055", wantAddr: "127.0.0.2:1055", wantNonLoop: false},
		{name: "explicit localhost", input: "localhost:1055", wantAddr: "localhost:1055", wantNonLoop: false},
		{name: "explicit loopback ipv6", input: "[::1]:1055", wantAddr: "[::1]:1055", wantNonLoop: false},
		{name: "ipv4 wildcard warns", input: "0.0.0.0:3774", wantAddr: "0.0.0.0:3774", wantNonLoop: true},
		{name: "ipv6 wildcard warns", input: "[::]:3774", wantAddr: "[::]:3774", wantNonLoop: true},
		{name: "lan ip warns", input: "192.168.1.50:3774", wantAddr: "192.168.1.50:3774", wantNonLoop: true},
		{name: "empty", input: "", wantErr: true},
		{name: "non-numeric bare port", input: "http", wantErr: true},
		{name: "port too high", input: "70000", wantErr: true},
		{name: "negative port", input: "-1", wantErr: true},
		{name: "missing port", input: "127.0.0.1", wantErr: true},
		{name: "empty port after colon", input: "127.0.0.1:", wantErr: true},
		{name: "unbracketed ipv6", input: "::1:3774", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr, nonLoop, err := NormalizeListenAddr(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeListenAddr(%q) succeeded with (%q, %v), want error", tc.input, addr, nonLoop)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeListenAddr(%q) unexpected error: %v", tc.input, err)
			}
			if addr != tc.wantAddr || nonLoop != tc.wantNonLoop {
				t.Fatalf("NormalizeListenAddr(%q) = (%q, %v), want (%q, %v)", tc.input, addr, nonLoop, tc.wantAddr, tc.wantNonLoop)
			}
		})
	}
}

func TestParseHTTPMapping(t *testing.T) {
	tests := []struct {
		name        string
		spec        string
		wantListen  string
		wantTarget  string
		wantNonLoop bool
		wantErr     bool
	}{
		{
			name:       "bare port and http url",
			spec:       "3774=http://friend-host:3773",
			wantListen: "127.0.0.1:3774",
			wantTarget: "http://friend-host:3773",
		},
		{
			name:       "shorthand colon port normalizes to loopback",
			spec:       ":3774=https://friend.tailxxxx.ts.net",
			wantListen: "127.0.0.1:3774",
			wantTarget: "https://friend.tailxxxx.ts.net",
		},
		{
			name:       "url with query string equals without local port prefix",
			spec:       "https://friend.tailxxxx.ts.net/app?token=abc=123&mode=1",
			wantListen: DefaultHTTPListenAddr,
			wantTarget: "https://friend.tailxxxx.ts.net/app?token=abc=123&mode=1",
		},
		{
			name:       "schemeless host path with query equals without prefix",
			spec:       "friend-host:3773/view?id=42",
			wantListen: DefaultHTTPListenAddr,
			wantTarget: "http://friend-host:3773/view?id=42",
		},
		{
			name:       "url with fragment equals without prefix",
			spec:       "http://friend-host:3773#tab=logs",
			wantListen: DefaultHTTPListenAddr,
			wantTarget: "http://friend-host:3773#tab=logs",
		},
		{
			name:       "explicit listen prefix and query string equals",
			spec:       "127.0.0.1:3774=https://friend.ts.net/api?k=v&x=y",
			wantListen: "127.0.0.1:3774",
			wantTarget: "https://friend.ts.net/api?k=v&x=y",
		},
		{
			name:        "explicit wildcard triggers non-loopback",
			spec:        "0.0.0.0:3774=http://friend:3773",
			wantListen:  "0.0.0.0:3774",
			wantTarget:  "http://friend:3773",
			wantNonLoop: true,
		},
		{
			name:    "empty spec",
			spec:    "",
			wantErr: true,
		},
		{
			name:    "leading equals empty listen",
			spec:    "=http://friend:3773",
			wantErr: true,
		},
		{
			name:    "trailing equals empty target",
			spec:    "3774=",
			wantErr: true,
		},
		{
			name:    "invalid listen prefix",
			spec:    "badhost=http://friend:3773",
			wantErr: true,
		},
		{
			name:    "unsupported scheme",
			spec:    "3774=ftp://friend:21",
			wantErr: true,
		},
		{
			name:    "missing target host",
			spec:    "3774=http://",
			wantErr: true,
		},
		{
			name:    "missing host with port only",
			spec:    "3774=http://:8080",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseHTTPMapping(tc.spec, DefaultHTTPListenAddr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseHTTPMapping(%q) succeeded (%+v), want error", tc.spec, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseHTTPMapping(%q) unexpected error: %v", tc.spec, err)
			}
			if got.ListenAddr != tc.wantListen {
				t.Errorf("ListenAddr = %q, want %q", got.ListenAddr, tc.wantListen)
			}
			if got.RawTarget != tc.wantTarget {
				t.Errorf("RawTarget = %q, want %q", got.RawTarget, tc.wantTarget)
			}
			if got.NonLoopback != tc.wantNonLoop {
				t.Errorf("NonLoopback = %v, want %v", got.NonLoopback, tc.wantNonLoop)
			}
		})
	}
}

func TestParseTCPMapping(t *testing.T) {
	tests := []struct {
		name        string
		spec        string
		wantListen  string
		wantTarget  string
		wantNonLoop bool
		wantErr     bool
	}{
		{name: "bare port", spec: "2222=100.64.0.1:22", wantListen: "127.0.0.1:2222", wantTarget: "100.64.0.1:22"},
		{name: "shorthand colon port", spec: ":2222=box.ts.net:22", wantListen: "127.0.0.1:2222", wantTarget: "box.ts.net:22"},
		{name: "non-loopback", spec: "0.0.0.0:2222=100.64.0.1:22", wantListen: "0.0.0.0:2222", wantTarget: "100.64.0.1:22", wantNonLoop: true},
		{name: "missing local prefix", spec: "100.64.0.1:22", wantErr: true},
		{name: "missing target port", spec: "2222=100.64.0.1", wantErr: true},
		{name: "zero target port", spec: "2222=100.64.0.1:0", wantErr: true},
		{name: "empty target host", spec: "2222=:22", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTCPMapping(tc.spec)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseTCPMapping(%q) succeeded (%+v), want error", tc.spec, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTCPMapping(%q) unexpected error: %v", tc.spec, err)
			}
			if got.ListenAddr != tc.wantListen || got.TargetAddr != tc.wantTarget || got.NonLoopback != tc.wantNonLoop {
				t.Fatalf("ParseTCPMapping(%q) = %+v, want listen=%q target=%q nonLoop=%v", tc.spec, got, tc.wantListen, tc.wantTarget, tc.wantNonLoop)
			}
		})
	}
}

func TestParseFlagsDefaultsAndPrivateHostname(t *testing.T) {
	fakeEnv := func(k string) string {
		if k == "LOCALAPPDATA" {
			return `E:\fake-appdata`
		}
		return ""
	}
	fakeCfgDir := func() (string, error) { return `E:\fake-cfg`, nil }
	fakeHost := func() string { return "workstation-taildock" }

	t.Run("default mode enables loopback proxy", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv(nil, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProxyAddr != DefaultProxyAddr {
			t.Errorf("ProxyAddr = %q, want %q", cfg.ProxyAddr, DefaultProxyAddr)
		}
		if cfg.Hostname != "workstation-taildock" || cfg.HostnameExplicit {
			t.Errorf("Hostname = (%q, explicit=%v), want workstation-taildock/false", cfg.Hostname, cfg.HostnameExplicit)
		}
		if cfg.Private {
			t.Errorf("Private = true, want false by default")
		}
		if len(cfg.Warnings) != 0 {
			t.Errorf("unexpected warnings: %v", cfg.Warnings)
		}
	})

	t.Run("private mode defaults to generic hostname without os.Hostname", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-private", "-peers"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.Private {
			t.Errorf("Private = false, want true")
		}
		if cfg.Hostname != DefaultPrivateHostname {
			t.Errorf("Hostname = %q, want %q", cfg.Hostname, DefaultPrivateHostname)
		}
		if cfg.ProxyAddr != "" {
			t.Errorf("ProxyAddr = %q, want empty when -peers only", cfg.ProxyAddr)
		}
	})

	t.Run("private mode respects explicit -hostname", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-private", "-hostname", "custom-node", "-peers"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Hostname != "custom-node" || !cfg.HostnameExplicit {
			t.Errorf("Hostname = (%q, explicit=%v), want custom-node/true", cfg.Hostname, cfg.HostnameExplicit)
		}
	})

	t.Run("non-loopback proxy emits warning", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-proxy", "0.0.0.0:1055"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.ProxyNonLoopback {
			t.Errorf("ProxyNonLoopback = false, want true")
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "0.0.0.0:1055") {
			t.Errorf("Warnings = %v, want warning mentioning 0.0.0.0:1055", cfg.Warnings)
		}
	})

	t.Run("shorthand proxy normalizes to loopback without warning", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-proxy", ":1055"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProxyAddr != "127.0.0.1:1055" || cfg.ProxyNonLoopback || len(cfg.Warnings) != 0 {
			t.Errorf("got proxy=%q nonLoop=%v warnings=%v, want 127.0.0.1:1055/false/none", cfg.ProxyAddr, cfg.ProxyNonLoopback, cfg.Warnings)
		}
	})

	t.Run("duplicate listen address rejected", func(t *testing.T) {
		var out bytes.Buffer
		_, err := parseFlagsWithEnv([]string{"-http", "3774=http://a:80", "-tcp", ":3774=100.64.0.1:22"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err == nil || !strings.Contains(err.Error(), "duplicate listen address") {
			t.Fatalf("expected duplicate listen address error, got %v", err)
		}
	})

	t.Run("localhost and 127.0.0.1 duplicate rejected", func(t *testing.T) {
		var out bytes.Buffer
		_, err := parseFlagsWithEnv([]string{"-http", "localhost:3774=http://a:80", "-tcp", "127.0.0.1:03774=100.64.0.1:22"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err == nil || !strings.Contains(err.Error(), "duplicate listen address") {
			t.Fatalf("expected duplicate listen address error, got %v", err)
		}
	})

	t.Run("wildcard and loopback bind on same port rejected", func(t *testing.T) {
		var out bytes.Buffer
		_, err := parseFlagsWithEnv([]string{"-proxy", "0.0.0.0:3774", "-http", "3774=http://a:80"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err == nil || !strings.Contains(err.Error(), "conflicts with") {
			t.Fatalf("expected wildcard port conflict error, got %v", err)
		}
	})

	t.Run("unexpected positional arguments rejected", func(t *testing.T) {
		var out bytes.Buffer
		_, err := parseFlagsWithEnv([]string{"extra-arg"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err == nil {
			t.Fatalf("expected error for positional argument")
		}
	})
}

func TestPreBindFailsFastAndCleansUp(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied port: %v", err)
	}
	defer occupied.Close()

	cfg := &Config{
		HTTPForwards: []HTTPForward{
			{ListenAddr: "127.0.0.1:0"},
		},
		TCPForwards: []TCPForward{
			{ListenAddr: occupied.Addr().String(), TargetAddr: "100.64.0.1:22"},
		},
	}

	var opened []net.Listener
	wrappedListen := func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if err == nil {
			opened = append(opened, ln)
		}
		return ln, err
	}

	bound, err := PreBind(cfg, wrappedListen)
	if err == nil {
		bound.CloseAll()
		t.Fatalf("expected PreBind to fail on occupied port %s", occupied.Addr())
	}
	if len(opened) != 1 {
		t.Fatalf("expected 1 listener opened before failure, got %d", len(opened))
	}
	// Verify the previously opened listener was closed on failure.
	if _, acceptErr := opened[0].Accept(); acceptErr == nil {
		t.Fatalf("expected earlier listener to be closed after PreBind failure")
	}
}

func TestParseExposeMapping(t *testing.T) {
	tests := []struct {
		name              string
		spec              string
		useTLS            bool
		wantRemotePort    string
		wantListen        string
		wantTarget        string
		wantNonLoopTarget bool
		wantErr           bool
	}{
		{
			name:           "bare port defaults target to loopback and reuses port",
			spec:           "3000",
			wantRemotePort: "3000",
			wantListen:     ":3000",
			wantTarget:     "127.0.0.1:3000",
		},
		{
			name:           "shorthand colon port defaults target to loopback",
			spec:           ":3000",
			wantRemotePort: "3000",
			wantListen:     ":3000",
			wantTarget:     "127.0.0.1:3000",
		},
		{
			name:           "explicit loopback target without remote port",
			spec:           "127.0.0.1:3000",
			wantRemotePort: "3000",
			wantListen:     ":3000",
			wantTarget:     "127.0.0.1:3000",
		},
		{
			name:           "explicit remote port and loopback target",
			spec:           "8080=127.0.0.1:3000",
			wantRemotePort: "8080",
			wantListen:     ":8080",
			wantTarget:     "127.0.0.1:3000",
		},
		{
			name:           "tls remote port and bare local port",
			spec:           "443=3000",
			useTLS:         true,
			wantRemotePort: "443",
			wantListen:     ":443",
			wantTarget:     "127.0.0.1:3000",
		},
		{
			name:           "colon remote port and ipv6 loopback target",
			spec:           ":8443=[::1]:03000",
			useTLS:         true,
			wantRemotePort: "8443",
			wantListen:     ":8443",
			wantTarget:     "[::1]:3000",
		},
		{
			name:              "explicit non-loopback target flags warning",
			spec:              "8080=192.168.1.25:3000",
			wantRemotePort:    "8080",
			wantListen:        ":8080",
			wantTarget:        "192.168.1.25:3000",
			wantNonLoopTarget: true,
		},
		{name: "empty spec", spec: "", wantErr: true},
		{name: "missing remote port", spec: "=127.0.0.1:3000", wantErr: true},
		{name: "missing target", spec: "8080=", wantErr: true},
		{name: "remote port with host rejected", spec: "0.0.0.0:8080=127.0.0.1:3000", wantErr: true},
		{name: "zero remote port rejected", spec: "0=127.0.0.1:3000", wantErr: true},
		{name: "zero target port rejected", spec: "8080=127.0.0.1:0", wantErr: true},
		{name: "unspecified ipv4 target rejected", spec: "8080=0.0.0.0:3000", wantErr: true},
		{name: "unspecified mapped ipv4 target rejected", spec: "8080=[::ffff:0.0.0.0]:3000", wantErr: true},
		{name: "unspecified ipv6 target rejected", spec: "8080=[::]:3000", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseExposeMapping(tc.spec, tc.useTLS)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseExposeMapping(%q, %v) succeeded (%+v), want error", tc.spec, tc.useTLS, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseExposeMapping(%q, %v) unexpected error: %v", tc.spec, tc.useTLS, err)
			}
			if got.RemotePort != tc.wantRemotePort || got.ListenAddr != tc.wantListen || got.TargetAddr != tc.wantTarget ||
				got.TLS != tc.useTLS || got.TargetNonLoopback != tc.wantNonLoopTarget {
				t.Fatalf("ParseExposeMapping(%q, %v) = %+v, want remotePort=%q listen=%q target=%q tls=%v nonLoop=%v",
					tc.spec, tc.useTLS, got, tc.wantRemotePort, tc.wantListen, tc.wantTarget, tc.useTLS, tc.wantNonLoopTarget)
			}
		})
	}
}

func TestParseNetworkingFlags(t *testing.T) {
	fakeEnv := func(string) string { return "" }
	fakeCfgDir := func() (string, error) { return "/tmp/taildock-test", nil }
	fakeHost := func() string { return "dev-taildock" }

	t.Run("proxy auth requires both user and pass and never leaks password in error", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-proxy", "127.0.0.1:1055", "-proxy-user", "alice", "-proxy-pass", "s3cr:et"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProxyUser != "alice" || cfg.ProxyPass != "s3cr:et" {
			t.Fatalf("got auth (%q, %q), want (alice, s3cr:et)", cfg.ProxyUser, cfg.ProxyPass)
		}

		if _, err := parseFlagsWithEnv([]string{"-proxy-user", "alice"}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil {
			t.Fatalf("expected error when -proxy-pass is omitted")
		}
		if _, err := parseFlagsWithEnv([]string{"-proxy-pass", "secret-val"}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil || strings.Contains(err.Error(), "secret-val") {
			t.Fatalf("expected error without leaking password, got %v", err)
		}
		if _, err := parseFlagsWithEnv([]string{"-http", "3774=http://peer:80", "-proxy-user", "alice", "-proxy-pass", "secret-val"}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil || strings.Contains(err.Error(), "secret-val") {
			t.Fatalf("expected error when proxy is inactive without leaking password, got %v", err)
		}
		if _, err := parseFlagsWithEnv([]string{"-proxy-user", "bad:user", "-proxy-pass", "secret"}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil {
			t.Fatalf("expected error for colon in -proxy-user")
		}
		tooLong := strings.Repeat("p", 256)
		if _, err := parseFlagsWithEnv([]string{"-proxy-user", "alice", "-proxy-pass", tooLong}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil || strings.Contains(err.Error(), tooLong) {
			t.Fatalf("expected error for >255 byte password without echoing secret, got %v", err)
		}
	})

	t.Run("expose disables default proxy and rejects duplicate tailnet ports", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-expose", "8080=3000", "-expose-tls", "443=127.0.0.1:3001"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProxyAddr != "" {
			t.Errorf("ProxyAddr = %q, want empty when -expose is configured", cfg.ProxyAddr)
		}
		if !cfg.HasListeners() || len(cfg.ExposeForwards) != 2 {
			t.Fatalf("expected 2 expose rules and HasListeners=true, got %+v", cfg.ExposeForwards)
		}
		if cfg.ExposeForwards[0].TLS || !cfg.ExposeForwards[1].TLS {
			t.Errorf("unexpected TLS flags: %+v", cfg.ExposeForwards)
		}

		if _, err := parseFlagsWithEnv([]string{"-expose", "443=3000", "-expose-tls", "0443=3001"}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil || !strings.Contains(err.Error(), "duplicate tailnet expose port") {
			t.Fatalf("expected duplicate tailnet expose port error, got %v", err)
		}
	})

	t.Run("expose non-loopback target emits warning", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-expose", "8080=192.168.1.10:3000"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "192.168.1.10:3000") {
			t.Fatalf("Warnings = %v, want warning for non-loopback target", cfg.Warnings)
		}
	})

	t.Run("exit-node explicit value, explicit empty reset, and whitespace rejection", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-exit-node", "home-exit"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ExitNode != "home-exit" || !cfg.ExitNodeExplicit {
			t.Fatalf("got exit=(%q, explicit=%v), want (home-exit, true)", cfg.ExitNode, cfg.ExitNodeExplicit)
		}
		if cfg.ProxyAddr != DefaultProxyAddr {
			t.Fatalf("expected default proxy with -exit-node alone, got %q", cfg.ProxyAddr)
		}

		cfgReset, err := parseFlagsWithEnv([]string{"-exit-node", "", "-peers"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error on explicit empty reset: %v", err)
		}
		if cfgReset.ExitNode != "" || !cfgReset.ExitNodeExplicit {
			t.Fatalf("got reset=(%q, explicit=%v), want (\"\", true)", cfgReset.ExitNode, cfgReset.ExitNodeExplicit)
		}

		if _, err := parseFlagsWithEnv([]string{"-exit-node", "   "}, &out, fakeEnv, fakeCfgDir, fakeHost); err == nil {
			t.Fatalf("expected error for whitespace-only -exit-node")
		}
	})

	t.Run("preserve-host flag toggles option", func(t *testing.T) {
		var out bytes.Buffer
		cfg, err := parseFlagsWithEnv([]string{"-preserve-host", "-http", "3774=https://peer.ts.net"}, &out, fakeEnv, fakeCfgDir, fakeHost)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.PreserveHost {
			t.Fatalf("PreserveHost = false, want true")
		}
	})
}
