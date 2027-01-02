package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"

	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/manager"
)

func writeValidConfigFile(t *testing.T, dir, profileName string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	raw := fmt.Sprintf(`{
  "profiles": {
    %q: {
      "proxy": "127.0.0.1:1055",
      "proxy-user": "alice",
      "proxy-pass": "SUPER_SECRET_PASS_123",
      "http": ["3774=http://peer:3773"],
      "private": true,
      "exit-node": "home-exit"
    }
  }
}`, profileName)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestConfigureAutostartLinuxXDGAndSystemd(t *testing.T) {
	tmp := t.TempDir()
	xdgBase := filepath.Join(tmp, "xdg")
	exeDir := filepath.Join(tmp, "bin dir")
	exePath := filepath.Join(exeDir, "taildock")
	cfgDir := filepath.Join(tmp, "cfg dir")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	profileName := `work "team" $1 %u`
	cfgPath := writeValidConfigFile(t, cfgDir, profileName)

	var cmds [][]string
	deps := autostartDeps{
		goos: "linux",
		getenv: func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdgBase
			}
			return ""
		},
		userConfigDir: func() (string, error) { return xdgBase, nil },
		executable:    func() (string, error) { return exePath, nil },
		runCommand: func(_ context.Context, name string, args ...string) error {
			cmds = append(cmds, append([]string{name}, args...))
			return nil
		},
	}

	// Populate overrides & secrets on cfg to prove ConfigureAutostart ignores them.
	cfg := &config.Config{
		ConfigPath:  cfgPath,
		ProfileName: profileName,
		Autostart:   "enable",
		ProxyAddr:   "127.0.0.1:1055",
		ProxyUser:   "alice",
		ProxyPass:   "SUPER_SECRET_PASS_123",
		ExitNode:    "home-exit",
		Private:     true,
		HTTPForwards: []config.HTTPForward{
			{ListenAddr: "127.0.0.1:3774", RawTarget: "http://peer:3773"},
		},
	}

	if err := configureAutostart(context.Background(), cfg, deps); err != nil {
		t.Fatalf("XDG enable failed: %v", err)
	}

	desktopPath := filepath.Join(xdgBase, "autostart", xdgDesktopName)
	data, err := os.ReadFile(desktopPath)
	if err != nil {
		t.Fatalf("read desktop entry: %v", err)
	}
	text := string(data)
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(desktopPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("desktop entry mode = %o, want 0600", info.Mode().Perm())
		}
	}
	if !strings.Contains(text, xdgManagedMarker) {
		t.Fatalf("missing managed marker in desktop entry:\n%s", text)
	}
	wantExec, err := formatDesktopExec(exePath, autostartArgs(cfgPath, profileName))
	if err != nil {
		t.Fatalf("formatDesktopExec: %v", err)
	}
	if !strings.Contains(text, "Exec="+wantExec+"\n") {
		t.Fatalf("desktop Exec mismatch:\ngot:\n%s\nwant line: Exec=%s", text, wantExec)
	}
	for _, forbidden := range []string{"SUPER_SECRET_PASS_123", "alice", "-proxy", "-http", "-private", "home-exit"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("desktop entry leaked override/secret %q:\n%s", forbidden, text)
		}
	}

	// Switch to systemd --user: writes unit, calls daemon-reload + enable, removes owned XDG file.
	cfg.Autostart = "systemd"
	if err := configureAutostart(context.Background(), cfg, deps); err != nil {
		t.Fatalf("systemd enable failed: %v", err)
	}

	unitPath := filepath.Join(xdgBase, "systemd", "user", systemdUnitName)
	unitData, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read systemd unit: %v", err)
	}
	unitText := string(unitData)
	if !strings.Contains(unitText, systemdManagedMarker) {
		t.Fatalf("missing systemd managed marker:\n%s", unitText)
	}
	wantExecStart, err := formatSystemdExecStart(exePath, autostartArgs(cfgPath, profileName))
	if err != nil {
		t.Fatalf("formatSystemdExecStart: %v", err)
	}
	if !strings.Contains(unitText, "ExecStart="+wantExecStart+"\n") {
		t.Fatalf("systemd ExecStart mismatch:\ngot:\n%s\nwant line: ExecStart=%s", unitText, wantExecStart)
	}
	for _, forbidden := range []string{"SUPER_SECRET_PASS_123", "alice", "-proxy", "-http", "-private", "home-exit"} {
		if strings.Contains(unitText, forbidden) {
			t.Fatalf("systemd unit leaked override/secret %q:\n%s", forbidden, unitText)
		}
	}
	if _, err := os.Stat(desktopPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected owned XDG desktop file to be removed when switching to systemd, err=%v", err)
	}
	wantCmds := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", systemdUnitName},
	}
	if !reflect.DeepEqual(cmds, wantCmds) {
		t.Fatalf("systemctl cmds = %v, want %v", cmds, wantCmds)
	}

	// Disable works even when ConfigPath points to a broken/missing file.
	cmds = nil
	disableCfg := &config.Config{
		Autostart:  "disable",
		ConfigPath: filepath.Join(tmp, "broken-missing.json"),
	}
	if err := configureAutostart(context.Background(), disableCfg, deps); err != nil {
		t.Fatalf("disable failed: %v", err)
	}
	if _, err := os.Stat(unitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected systemd unit removed, err=%v", err)
	}
	wantDisableCmds := [][]string{
		{"systemctl", "--user", "disable", systemdUnitName},
		{"systemctl", "--user", "daemon-reload"},
	}
	if !reflect.DeepEqual(cmds, wantDisableCmds) {
		t.Fatalf("disable systemctl cmds = %v, want %v", cmds, wantDisableCmds)
	}

	// Disabling again when nothing exists is idempotent.
	if err := configureAutostart(context.Background(), disableCfg, deps); err != nil {
		t.Fatalf("second disable failed: %v", err)
	}
}

func TestConfigureAutostartLinuxOwnedFileProtectionAndRollback(t *testing.T) {
	tmp := t.TempDir()
	xdgBase := filepath.Join(tmp, "xdg")
	cfgPath := writeValidConfigFile(t, tmp, "work")
	exePath := filepath.Join(tmp, "taildock")

	deps := autostartDeps{
		goos:          "linux",
		getenv:        func(string) string { return "" },
		userConfigDir: func() (string, error) { return xdgBase, nil },
		executable:    func() (string, error) { return exePath, nil },
		runCommand:    func(context.Context, string, ...string) error { return nil },
	}

	// Unmanaged .desktop file must not be overwritten or deleted.
	desktopPath := filepath.Join(xdgBase, "autostart", xdgDesktopName)
	if err := os.MkdirAll(filepath.Dir(desktopPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	unmanaged := "[Desktop Entry]\nName=Custom User Entry\nExec=/bin/true\n"
	if err := os.WriteFile(desktopPath, []byte(unmanaged), 0o600); err != nil {
		t.Fatalf("write unmanaged: %v", err)
	}

	if err := configureAutostart(context.Background(), &config.Config{
		Autostart: "enable", ConfigPath: cfgPath, ProfileName: "work",
	}, deps); err == nil {
		t.Fatalf("expected error overwriting unmanaged .desktop file")
	}
	if err := configureAutostart(context.Background(), &config.Config{
		Autostart: "disable",
	}, deps); err == nil {
		t.Fatalf("expected error removing unmanaged .desktop file")
	}
	got, err := os.ReadFile(desktopPath)
	if err != nil || string(got) != unmanaged {
		t.Fatalf("unmanaged .desktop file was modified: %q (%v)", string(got), err)
	}
	_ = os.Remove(desktopPath)

	// Symlink at target path must be refused.
	if runtime.GOOS != "windows" {
		target := filepath.Join(tmp, "victim.txt")
		if err := os.WriteFile(target, []byte(xdgManagedMarker+"\n"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		if err := os.Symlink(target, desktopPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := configureAutostart(context.Background(), &config.Config{
			Autostart: "disable",
		}, deps); err == nil {
			t.Fatalf("expected symlink refusal on disable")
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("symlink target was touched: %v", err)
		}
		_ = os.Remove(desktopPath)
	}

	// Rollback removes newly created systemd unit when systemctl enable fails.
	failDeps := deps
	failDeps.runCommand = func(_ context.Context, _ string, args ...string) error {
		if len(args) >= 2 && args[1] == "enable" {
			return errors.New("dbus unavailable")
		}
		return nil
	}
	if err := configureAutostart(context.Background(), &config.Config{
		Autostart: "systemd", ConfigPath: cfgPath, ProfileName: "work",
	}, failDeps); err == nil {
		t.Fatalf("expected error when systemctl enable fails")
	}
	unitPath := filepath.Join(xdgBase, "systemd", "user", systemdUnitName)
	if _, err := os.Stat(unitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected failed systemd enable to roll back newly created unit, err=%v", err)
	}
}

func TestFailedSystemdProfileSwitch(t *testing.T) {
	for _, failure := range []string{"daemon-reload", "enable"} {
		t.Run(failure, func(t *testing.T) {
			base := t.TempDir()
			unit := filepath.Join(base, "systemd", "user", systemdUnitName)
			previous := systemdManagedMarker + "\n[Service]\nExecStart=/bin/taildock -desktop -at-sign-in -profile office\n"
			if err := writeFileAtomicallyPrivate(unit, []byte(previous)); err != nil {
				t.Fatal(err)
			}
			failed, reloaded := false, false
			deps := autostartDeps{
				getenv: func(string) string { return base },
				runCommand: func(_ context.Context, _ string, args ...string) error {
					if !failed && args[1] == failure {
						failed = true
						return errors.New("systemctl failed")
					}
					if failed && args[1] == "daemon-reload" {
						data, err := os.ReadFile(unit)
						reloaded = err == nil && string(data) == previous
					}
					return nil
				},
			}
			if err := enableLinuxSystemd(t.Context(), "/bin/taildock", autostartArgs("/cfg", "personal"), deps); err == nil {
				t.Fatal("profile switch unexpectedly succeeded")
			}
			if data, err := os.ReadFile(unit); err != nil || string(data) != previous || !reloaded {
				t.Fatalf("failed change did not restore and reload previous unit: %q, %v", data, err)
			}
		})
	}
}

func TestConfigureAutostartWindowsShortcutMock(t *testing.T) {
	tmp := t.TempDir()
	startupDir := filepath.Join(tmp, "Startup")
	exePath := filepath.Join(tmp, "Program Files", "taildock.exe")
	cfgPath := writeValidConfigFile(t, tmp, "my work")

	var savedSpec *windowsShortcutSpec
	descs := make(map[string]string)

	deps := autostartDeps{
		goos:       "windows",
		getenv:     func(string) string { return "" },
		executable: func() (string, error) { return exePath, nil },
		windowsStartupDir: func(func(string) string) (string, error) {
			return startupDir, nil
		},
		writeWindowsShortcut: func(_ context.Context, spec windowsShortcutSpec) error {
			cp := spec
			savedSpec = &cp
			descs[spec.Path] = spec.Description
			return os.WriteFile(spec.Path, []byte("mock-lnk"), 0o600)
		},
		readWindowsShortcutDesc: func(_ context.Context, path string) (string, error) {
			return descs[path], nil
		},
	}

	// systemd option is Linux-only.
	if err := configureAutostart(context.Background(), &config.Config{
		Autostart: "systemd", ConfigPath: cfgPath, ProfileName: "my work",
	}, deps); err == nil {
		t.Fatalf("expected error for systemd on Windows")
	}

	// Enable creates shortcut with abs exe, abs config, profile, no secrets.
	cfg := &config.Config{
		Autostart:   "enable",
		ConfigPath:  cfgPath,
		ProfileName: "my work",
		ProxyPass:   "SUPER_SECRET_PASS_123",
		Private:     true,
	}
	if err := configureAutostart(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Windows enable failed: %v", err)
	}
	if savedSpec == nil {
		t.Fatalf("writeWindowsShortcut was not called")
	}
	wantLnk := filepath.Join(startupDir, windowsShortcutName)
	if savedSpec.Path != wantLnk || savedSpec.TargetPath != exePath {
		t.Fatalf("unexpected shortcut paths: %+v", savedSpec)
	}
	if !strings.Contains(savedSpec.Description, windowsManagedMarker) {
		t.Fatalf("shortcut missing managed marker: %q", savedSpec.Description)
	}
	wantArgs, _ := formatWindowsArgs(autostartArgs(cfgPath, "my work"))
	if savedSpec.Arguments != wantArgs {
		t.Fatalf("shortcut args = %q, want %q", savedSpec.Arguments, wantArgs)
	}
	if strings.Contains(savedSpec.Arguments, "SUPER_SECRET_PASS_123") || strings.Contains(savedSpec.Arguments, "-private") {
		t.Fatalf("shortcut args leaked override/secret: %q", savedSpec.Arguments)
	}

	// Disable removes owned shortcut even when config is broken.
	if err := configureAutostart(context.Background(), &config.Config{
		Autostart: "disable",
	}, deps); err != nil {
		t.Fatalf("Windows disable failed: %v", err)
	}
	if _, err := os.Stat(wantLnk); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected owned shortcut removed, err=%v", err)
	}

	// Unmanaged shortcut is refused on overwrite and disable.
	if err := os.WriteFile(wantLnk, []byte("custom-lnk"), 0o600); err != nil {
		t.Fatalf("write custom lnk: %v", err)
	}
	descs[wantLnk] = "User custom shortcut"
	if err := configureAutostart(context.Background(), cfg, deps); err == nil {
		t.Fatalf("expected error overwriting unmanaged Windows shortcut")
	}
	if err := configureAutostart(context.Background(), &config.Config{Autostart: "disable"}, deps); err == nil {
		t.Fatalf("expected error removing unmanaged Windows shortcut")
	}
	if _, err := os.Stat(wantLnk); err != nil {
		t.Fatalf("unmanaged shortcut was removed: %v", err)
	}
}

func TestConfigureAutostartValidationAndUnsupportedOS(t *testing.T) {
	tmp := t.TempDir()
	badCfg := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{"profiles":{"broken":{"tcp":["invalid"]}}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	deps := autostartDeps{
		goos:          "linux",
		getenv:        func(string) string { return "" },
		userConfigDir: func() (string, error) { return tmp, nil },
		executable:    func() (string, error) { return filepath.Join(tmp, "taildock"), nil },
		runCommand:    func(context.Context, string, ...string) error { return nil },
	}

	if err := configureAutostart(context.Background(), nil, deps); err == nil {
		t.Fatalf("expected error for nil config")
	}
	if err := configureAutostart(context.Background(), &config.Config{Autostart: "enable", ConfigPath: badCfg, ProfileName: "broken"}, deps); err == nil {
		t.Fatalf("expected error for invalid saved profile")
	}
	if err := configureAutostart(context.Background(), &config.Config{Autostart: "enable", ConfigPath: badCfg, ProfileName: "missing"}, deps); err == nil {
		t.Fatalf("expected error for missing profile")
	}
	if err := configureAutostart(context.Background(), &config.Config{Autostart: "enable", ConfigPath: "", ProfileName: "work"}, deps); err == nil {
		t.Fatalf("expected error for empty config path")
	}

	darwinDeps := deps
	darwinDeps.goos = "darwin"
	if err := configureAutostart(context.Background(), &config.Config{Autostart: "disable"}, darwinDeps); err == nil {
		t.Fatalf("expected unsupported OS error on darwin")
	}
}

func TestAutostartEscaping(t *testing.T) {
	t.Run("Desktop Entry Exec escaping", func(t *testing.T) {
		got, err := formatDesktopExec(`/opt/my app/taildock`, []string{
			"-desktop", "-at-sign-in",
			"-config", `/home/a "b"/c%d/$e/config.json`,
			"-profile", `p\q` + "`r`",
		})
		if err != nil {
			t.Fatalf("formatDesktopExec: %v", err)
		}
		want := `"/opt/my app/taildock" -desktop -at-sign-in -config "/home/a \\"b\\"/c%%d/\\$e/config.json" -profile "p\\\\q\\` + "`r\\\\`" + `"`
		if got != want {
			t.Fatalf("formatDesktopExec =\n  %s\nwant:\n  %s", got, want)
		}
		if _, err := formatDesktopExec("/bin/taildock", []string{"bad\narg"}); err == nil {
			t.Fatalf("expected error on newline in desktop arg")
		}
	})

	t.Run("systemd ExecStart escaping", func(t *testing.T) {
		got, err := formatSystemdExecStart(`/opt/my app/taildock`, []string{
			"-desktop", "-at-sign-in",
			"-config", `/home/user/$HOME/%u/config.json`,
			"-profile", `work "1" \x;y`,
		})
		if err != nil {
			t.Fatalf("formatSystemdExecStart: %v", err)
		}
		want := `"/opt/my app/taildock" -desktop -at-sign-in -config /home/user/$$HOME/%%u/config.json -profile "work \"1\" \\x;y"`
		if got != want {
			t.Fatalf("formatSystemdExecStart =\n  %s\nwant:\n  %s", got, want)
		}
		if _, err := formatSystemdExecStart("/bin/taildock", []string{"bad\rarg"}); err == nil {
			t.Fatalf("expected error on CR in systemd arg")
		}
	})

	t.Run("Windows CommandLineToArgvW escaping", func(t *testing.T) {
		got, err := formatWindowsArgs([]string{
			"-desktop", "-at-sign-in",
			"-config", `C:\Users\Alice Smith\AppData\Local\taildock\config.json`,
			"-profile", `work "quoted" trailing\`,
		})
		if err != nil {
			t.Fatalf("formatWindowsArgs: %v", err)
		}
		want := `-desktop -at-sign-in -config "C:\Users\Alice Smith\AppData\Local\taildock\config.json" -profile "work \"quoted\" trailing\\"`
		if got != want {
			t.Fatalf("formatWindowsArgs =\n  %s\nwant:\n  %s", got, want)
		}
		if _, err := formatWindowsArgs([]string{"bad\x00arg"}); err == nil {
			t.Fatalf("expected error on NUL in windows arg")
		}
	})
}

func TestHandoffServeRequestSecurityAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	var opens atomic.Int32
	var openErr atomic.Pointer[error]

	closer, err := ServeHandoff(dir, func() error {
		opens.Add(1)
		if p := openErr.Load(); p != nil {
			return *p
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ServeHandoff: %v", err)
	}
	defer closer.Close()

	// Inspect rendezvous file permissions and contents: strictly addr + nonce, NO URL/token.
	handoffPath := filepath.Join(dir, handoffFileName)
	info, err := os.Stat(handoffPath)
	if err != nil {
		t.Fatalf("stat handoff file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("handoff file mode = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(handoffPath)
	if err != nil {
		t.Fatalf("read handoff file: %v", err)
	}
	if strings.Contains(string(raw), "http://") || strings.Contains(string(raw), "token") {
		t.Fatalf("handoff file must not contain URL or token: %s", string(raw))
	}
	var rec handoffRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal handoff file: %v", err)
	}
	if !strings.HasPrefix(rec.Addr, "127.0.0.1:") || len(rec.Nonce) != handoffNonceBytes*2 {
		t.Fatalf("unexpected handoff record: %+v", rec)
	}

	// Happy path invokes owner open callback.
	if err := RequestHandoff(context.Background(), dir); err != nil {
		t.Fatalf("RequestHandoff: %v", err)
	}
	if opens.Load() != 1 {
		t.Fatalf("opens = %d, want 1", opens.Load())
	}

	// Wrong nonce and malformed commands must be rejected without calling open.
	for _, msg := range []string{
		"open " + strings.Repeat("0", 64) + "\n",
		"bogus " + rec.Nonce + "\n",
		"open\n",
	} {
		conn, err := net.DialTimeout("tcp4", rec.Addr, time.Second)
		if err != nil {
			t.Fatalf("dial handoff: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(conn, msg)
		reply, _ := readBoundedLine(conn, maxHandoffLineBytes)
		_ = conn.Close()
		if reply == "ok" {
			t.Fatalf("request %q unexpectedly accepted", msg)
		}
	}
	if opens.Load() != 1 {
		t.Fatalf("rejected requests invoked open: count=%d", opens.Load())
	}

	// Errors from open() do not leak dashboard URL/token over the wire.
	secretErr := errors.New("failed to launch http://127.0.0.1:8282/#token=SECRET_TOKEN")
	openErr.Store(&secretErr)
	err = RequestHandoff(context.Background(), dir)
	if err == nil {
		t.Fatalf("expected error when open callback fails")
	}
	if strings.Contains(err.Error(), "SECRET_TOKEN") || strings.Contains(err.Error(), "8282") {
		t.Fatalf("handoff error leaked open callback secret: %v", err)
	}
	openErr.Store(nil)

	// Close is idempotent and cleans up the rendezvous file.
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(handoffPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected handoff file removed on Close, err=%v", err)
	}

	// RequestHandoff after Close fails cleanly (missing file).
	if err := RequestHandoff(context.Background(), dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist after Close, got %v", err)
	}
}

func TestRequestHandoffRejectsNonLoopbackAndRespectsDeadlines(t *testing.T) {
	t.Run("rejects non-loopback, unknown fields, and symlinks without dialing", func(t *testing.T) {
		badPayloads := []string{
			`{"addr":"0.0.0.0:12345","nonce":"` + strings.Repeat("a", 64) + `"}`,
			`{"addr":"192.168.1.20:12345","nonce":"` + strings.Repeat("a", 64) + `"}`,
			`{"addr":"[::1]:12345","nonce":"` + strings.Repeat("a", 64) + `"}`,
			`{"addr":"localhost:12345","nonce":"` + strings.Repeat("a", 64) + `"}`,
			`{"addr":"127.0.0.1:0","nonce":"` + strings.Repeat("a", 64) + `"}`,
			`{"addr":"127.0.0.1:12345","nonce":"short"}`,
			`{"addr":"127.0.0.1:12345","nonce":"` + strings.Repeat("a", 64) + `","url":"http://127.0.0.1:8282/#token=x"}`,
		}
		for _, payload := range badPayloads {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, handoffFileName), []byte(payload), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := RequestHandoff(context.Background(), dir); err == nil {
				t.Fatalf("expected error for payload %s", payload)
			}
		}

		if runtime.GOOS != "windows" {
			dir := t.TempDir()
			target := filepath.Join(dir, "real.json")
			_ = os.WriteFile(target, []byte(`{"addr":"127.0.0.1:12345","nonce":"`+strings.Repeat("a", 64)+`"}`), 0o600)
			if err := os.Symlink(target, filepath.Join(dir, handoffFileName)); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			if err := RequestHandoff(context.Background(), dir); err == nil {
				t.Fatalf("expected symlink handoff file to be rejected")
			}
		}
	})

	t.Run("bounded deadline unblocks on hung server", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				accepted <- c
			}
		}()

		dir := t.TempDir()
		rec := fmt.Sprintf(`{"addr":%q,"nonce":%q}`, ln.Addr().String(), strings.Repeat("b", 64))
		if err := os.WriteFile(filepath.Join(dir, handoffFileName), []byte(rec), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		err = RequestHandoff(ctx, dir)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("expected timeout error from hung server")
		}
		if elapsed > 2*time.Second {
			t.Fatalf("RequestHandoff took too long (%v)", elapsed)
		}
		select {
		case c := <-accepted:
			_ = c.Close()
		default:
		}
	})

	t.Run("canceled context fails immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := RequestHandoff(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

type stubUpServer struct {
	mu       sync.Mutex
	calls    int
	behavior func(attempt int, ctx context.Context) (*ipnstate.Status, error)
}

func (s *stubUpServer) Up(ctx context.Context) (*ipnstate.Status, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	fn := s.behavior
	s.mu.Unlock()
	return fn(n, ctx)
}

type tempNetErr struct{ msg string }

func (e tempNetErr) Error() string   { return e.msg }
func (e tempNetErr) Timeout() bool   { return false }
func (e tempNetErr) Temporary() bool { return true }

func TestUpTransientBackoffCancellationAndPermanentFailFast(t *testing.T) {
	t.Run("retries transient errors with capped exponential backoff and keeps one server", func(t *testing.T) {
		wantStatus := &ipnstate.Status{
			BackendState: "Running",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.10")},
		}
		transientErrs := []error{
			errors.New("tsnet.Up: running, but no ip"),
			errors.New("tsnet.Up: backend: IPN bus consumer fell behind; closing watch"),
			errors.New("tsnet.Up: backend: node registration rate limited; will retry after 2s"),
			fmt.Errorf("tsnet.Up: %w", io.EOF),
			&net.DNSError{Err: "no such host", Name: "controlplane.tailscale.com"},
			tempNetErr{msg: "temporary offline"},
		}

		srv := &stubUpServer{
			behavior: func(attempt int, _ context.Context) (*ipnstate.Status, error) {
				if attempt <= len(transientErrs) {
					return nil, transientErrs[attempt-1]
				}
				return wantStatus, nil
			},
		}

		var delays []time.Duration
		st, err := upWithBackoff(context.Background(), srv, 5*time.Millisecond, 20*time.Millisecond, func(_ int, d time.Duration, _ error) {
			delays = append(delays, d)
		})
		if err != nil {
			t.Fatalf("upWithBackoff failed: %v", err)
		}
		if st != wantStatus {
			t.Fatalf("status = %+v, want %+v", st, wantStatus)
		}
		wantDelays := []time.Duration{
			5 * time.Millisecond,
			10 * time.Millisecond,
			20 * time.Millisecond,
			20 * time.Millisecond,
			20 * time.Millisecond,
			20 * time.Millisecond,
		}
		if !reflect.DeepEqual(delays, wantDelays) {
			t.Fatalf("backoff delays = %v, want %v", delays, wantDelays)
		}
		if srv.calls != len(transientErrs)+1 {
			t.Fatalf("calls = %d, want %d", srv.calls, len(transientErrs)+1)
		}
	})

	t.Run("permanent errors fail fast without retrying", func(t *testing.T) {
		permanentErrs := []struct {
			name string
			err  error
		}{
			{"cached tsnet.Start failure", errors.New("tsnet.Up: tsnet: permission denied")},
			{"cached tsnet.Start wrapping EOF", fmt.Errorf("tsnet.Up: tsnet: %w", io.EOF)},
			{"data plane audit logs stop", errors.New("tsnet.Up: backend: tailnet requires logging to be enabled. Remove --no-logs-no-support")},
			{"tailnet mismatch", errors.New("tsnet.Up: node is in tailnet \"T1\"; want tailnet \"T2\"")},
			{"closed server", fmt.Errorf("tsnet.Up: %w", net.ErrClosed)},
			{"permission error", fmt.Errorf("open state: %w", os.ErrPermission)},
			{"unknown backend error", errors.New("tsnet.Up: backend: invalid authkey")},
		}

		for _, tc := range permanentErrs {
			t.Run(tc.name, func(t *testing.T) {
				srv := &stubUpServer{
					behavior: func(int, context.Context) (*ipnstate.Status, error) {
						return nil, tc.err
					},
				}
				_, err := upWithBackoff(context.Background(), srv, 5*time.Millisecond, 20*time.Millisecond, nil)
				if !errors.Is(err, tc.err) {
					t.Fatalf("got err=%v, want %v", err, tc.err)
				}
				if srv.calls != 1 {
					t.Fatalf("permanent error retried: calls=%d, want 1", srv.calls)
				}
			})
		}

		if _, err := Up(context.Background(), nil); err == nil {
			t.Fatalf("expected error for nil server")
		}
	})

	t.Run("cancels promptly during backoff wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		srv := &stubUpServer{
			behavior: func(int, context.Context) (*ipnstate.Status, error) {
				return nil, fmt.Errorf("tsnet.Up: %w", io.EOF)
			},
		}

		start := time.Now()
		_, err := upWithBackoff(ctx, srv, 5*time.Second, 30*time.Second, func(int, time.Duration, error) {
			go func() {
				time.Sleep(25 * time.Millisecond)
				cancel()
			}()
		})
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("backoff cancel took too long: %v", elapsed)
		}
	})
}

type simulatedDesktopNode struct {
	mu      sync.Mutex
	online  atomic.Bool
	upCalls atomic.Int32
	status  *ipnstate.Status
	prefs   *ipn.Prefs
}

func newSimulatedDesktopNode(initiallyOnline bool) *simulatedDesktopNode {
	n := &simulatedDesktopNode{
		status: &ipnstate.Status{
			BackendState: "Running",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.42")},
			Self: &ipnstate.PeerStatus{
				ID:           tailcfg.StableNodeID("nSelf"),
				HostName:     "desktop-companion",
				DNSName:      "desktop-companion.tail1234.ts.net.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.42")},
				Online:       initiallyOnline,
				OS:           runtime.GOOS,
			},
		},
		prefs: &ipn.Prefs{},
	}
	n.online.Store(initiallyOnline)
	return n
}

func (n *simulatedDesktopNode) Up(ctx context.Context) (*ipnstate.Status, error) {
	n.upCalls.Add(1)
	if !n.online.Load() {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network is unreachable")}
	}
	return n.Status(ctx)
}

func (n *simulatedDesktopNode) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	if !n.online.Load() {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("network is unreachable")}
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

func (n *simulatedDesktopNode) Listen(network, addr string) (net.Listener, error) {
	return net.Listen(network, "127.0.0.1:0")
}

func (n *simulatedDesktopNode) ListenTLS(network, addr string) (net.Listener, error) {
	return net.Listen(network, "127.0.0.1:0")
}

func (n *simulatedDesktopNode) Status(context.Context) (*ipnstate.Status, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cp := *n.status
	selfCp := *n.status.Self
	selfCp.Online = n.online.Load()
	cp.Self = &selfCp
	return &cp, nil
}

func (n *simulatedDesktopNode) GetPrefs(context.Context) (*ipn.Prefs, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cp := *n.prefs
	return &cp, nil
}

func (n *simulatedDesktopNode) EditPrefs(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cp := *n.prefs
	return &cp, nil
}

func (n *simulatedDesktopNode) Ping(context.Context, netip.Addr, tailcfg.PingType) (*ipnstate.PingResult, error) {
	return &ipnstate.PingResult{}, nil
}

// TestOfflineStartupAndNetworkRecoveryWithManager exercises the Pass 7
// acceptance scenario: start offline, come online via lifecycle.Up, serve real
// TCP listeners on one node, manually stop one tunnel, drop and restore the
// network, and verify the active tunnel recovers without duplicate listeners
// while the manually stopped tunnel remains stopped.
func TestOfflineStartupAndNetworkRecoveryWithManager(t *testing.T) {
	echo1 := startEcho(t, "svc1:")
	defer echo1.Close()
	echo2 := startEcho(t, "svc2:")
	defer echo2.Close()

	simNode := newSimulatedDesktopNode(false)

	// Bring network online after two failed offline startup attempts.
	st, err := upWithBackoff(context.Background(), simNode, 5*time.Millisecond, 20*time.Millisecond, func(attempt int, _ time.Duration, _ error) {
		if attempt == 2 {
			simNode.online.Store(true)
		}
	})
	if err != nil {
		t.Fatalf("offline-to-online Up failed: %v", err)
	}
	if simNode.upCalls.Load() != 3 {
		t.Fatalf("upCalls = %d, want 3", simNode.upCalls.Load())
	}

	mgr := manager.New(manager.Options{Hostname: "desktop-companion"})
	defer mgr.Shutdown()

	cfg := &config.Config{
		TCPForwards: []config.TCPForward{
			{ListenAddr: "127.0.0.1:0", TargetAddr: echo1.Addr().String()},
			{ListenAddr: "127.0.0.1:0", TargetAddr: echo2.Addr().String()},
		},
	}
	if err := mgr.AttachNodeAndStartInitial(context.Background(), simNode, nil, st, cfg, nil); err != nil {
		t.Fatalf("AttachNodeAndStartInitial: %v", err)
	}

	rules := mgr.ListRules()
	if len(rules) != 2 {
		t.Fatalf("rules = %d, want 2", len(rules))
	}
	addr1, addr2 := rules[0].BoundAddr, rules[1].BoundAddr

	if got := echoRoundTrip(t, addr1, "hello"); got != "svc1:hello" {
		t.Fatalf("tunnel 1 before drop = %q, want svc1:hello", got)
	}
	if got := echoRoundTrip(t, addr2, "hello"); got != "svc2:hello" {
		t.Fatalf("tunnel 2 before stop = %q, want svc2:hello", got)
	}

	// Manually stop tunnel 2.
	if _, err := mgr.StopRule(rules[1].ID); err != nil {
		t.Fatalf("StopRule: %v", err)
	}

	// Drop network, check reconnecting status, then restore network.
	simNode.online.Store(false)
	if snap := mgr.Status(context.Background()); snap.State != "reconnecting" {
		t.Fatalf("status while offline = %q, want reconnecting", snap.State)
	}

	simNode.online.Store(true)
	if snap := mgr.Status(context.Background()); snap.State != "running" {
		t.Fatalf("status after reconnect = %q, want running", snap.State)
	}

	// Tunnel 1 accepts new connections on the same listener; tunnel 2 remains off.
	after := mgr.ListRules()
	if len(after) != 2 || after[0].BoundAddr != addr1 || after[0].State != manager.StateRunning {
		t.Fatalf("tunnel 1 altered across drop/recovery: %+v", after[0])
	}
	if got := echoRoundTrip(t, addr1, "back"); got != "svc1:back" {
		t.Fatalf("tunnel 1 after recovery = %q, want svc1:back", got)
	}
	if after[1].State != manager.StateStopped || after[1].BoundAddr != "" {
		t.Fatalf("manually stopped tunnel 2 did not stay stopped: %+v", after[1])
	}
	if c, err := net.DialTimeout("tcp", addr2, 200*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("stopped tunnel 2 unexpectedly accepted connection on %s", addr2)
	}
}

func startEcho(t *testing.T, prefix string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 256)
				n, err := conn.Read(buf)
				if err != nil || n == 0 {
					return
				}
				_, _ = conn.Write(append([]byte(prefix), buf[:n]...))
			}(c)
		}
	}()
	return ln
}

func echoRoundTrip(t *testing.T, addr, payload string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(got)
}
