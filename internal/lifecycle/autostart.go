// Package lifecycle provides desktop companion lifecycle helpers: per-user
// autostart configuration, private single-instance handoff, and transient-safe
// desktop startup retries.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rvyyv-n/taildock/internal/config"
)

const (
	xdgDesktopName       = "taildock.desktop"
	xdgManagedMarker     = "X-Taildock-Managed=true"
	systemdUnitName      = "taildock.service"
	systemdManagedMarker = "# Managed-By: taildock"
	windowsShortcutName  = "taildock.lnk"
	windowsManagedMarker = "managed-by=taildock"
	windowsShortcutDesc  = "taildock autostart (managed-by=taildock)"

	maxOwnedFileBytes       = 64 * 1024
	autostartCommandTimeout = 15 * time.Second
)

type windowsShortcutSpec struct {
	Path        string
	TargetPath  string
	Arguments   string
	WorkingDir  string
	Description string
}

type autostartDeps struct {
	goos                    string
	getenv                  func(string) string
	userConfigDir           func() (string, error)
	executable              func() (string, error)
	runCommand              func(ctx context.Context, name string, args ...string) error
	windowsStartupDir       func(getenv func(string) string) (string, error)
	writeWindowsShortcut    func(ctx context.Context, spec windowsShortcutSpec) error
	readWindowsShortcutDesc func(ctx context.Context, path string) (string, error)
}

func defaultAutostartDeps() autostartDeps {
	return autostartDeps{
		goos:          runtime.GOOS,
		getenv:        os.Getenv,
		userConfigDir: os.UserConfigDir,
		executable:    os.Executable,
		runCommand: func(ctx context.Context, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				detail := strings.TrimSpace(string(out))
				if detail != "" {
					return fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, detail)
				}
				return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
			}
			return nil
		},
		windowsStartupDir:       platformWindowsStartupDir,
		writeWindowsShortcut:    platformWriteWindowsShortcut,
		readWindowsShortcutDesc: platformReadWindowsShortcutDesc,
	}
}

// ConfigureAutostart applies the user-scope autostart action specified in
// cfg.Autostart ("enable", "disable", or "systemd"). When enabling, it records
// only the running executable's absolute path, the explicit absolute config
// path, and the selected named profile—never CLI overrides or secrets.
// Disabling removes only files owned by taildock and succeeds even when the
// saved config file is missing or corrupt.
func ConfigureAutostart(cfg *config.Config) error {
	return configureAutostart(context.Background(), cfg, defaultAutostartDeps())
}

func configureAutostart(ctx context.Context, cfg *config.Config, deps autostartDeps) error {
	if cfg == nil {
		return errors.New("autostart config is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Autostart))
	switch mode {
	case "enable", "disable", "systemd":
	default:
		return fmt.Errorf("invalid autostart action %q: expected enable, disable, or systemd", cfg.Autostart)
	}

	if mode == "disable" {
		switch deps.goos {
		case "linux":
			return disableLinuxAutostart(ctx, deps)
		case "windows":
			return disableWindowsAutostart(ctx, deps)
		default:
			return fmt.Errorf("autostart is not supported on %s", deps.goos)
		}
	}

	if mode == "systemd" && deps.goos != "linux" {
		return fmt.Errorf("systemd --user autostart is only supported on Linux (not %s)", deps.goos)
	}
	if deps.goos != "linux" && deps.goos != "windows" {
		return fmt.Errorf("autostart is not supported on %s", deps.goos)
	}

	exePath, absConfigPath, profileName, err := resolveAutostartLaunchInputs(cfg, deps)
	if err != nil {
		return err
	}

	args := autostartArgs(absConfigPath, profileName)
	switch deps.goos {
	case "linux":
		if mode == "systemd" {
			return enableLinuxSystemd(ctx, exePath, args, deps)
		}
		return enableLinuxXDG(ctx, exePath, args, deps)
	case "windows":
		return enableWindowsAutostart(ctx, exePath, args, deps)
	default:
		return fmt.Errorf("autostart is not supported on %s", deps.goos)
	}
}

func resolveAutostartLaunchInputs(cfg *config.Config, deps autostartDeps) (exePath, absConfigPath, profileName string, err error) {
	profileName = cfg.ProfileName
	if err := config.ValidateProfileName(profileName); err != nil {
		return "", "", "", fmt.Errorf("autostart requires an explicit valid saved profile: %w", err)
	}

	rawConfig := strings.TrimSpace(cfg.ConfigPath)
	if rawConfig == "" {
		return "", "", "", errors.New("autostart requires an explicit saved config file path")
	}
	absConfigPath, err = filepath.Abs(rawConfig)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve config path: %w", err)
	}
	if err := validateNoControlChars("config path", absConfigPath); err != nil {
		return "", "", "", err
	}

	cf, err := config.LoadConfigFile(absConfigPath)
	if err != nil {
		return "", "", "", fmt.Errorf("load saved config for autostart: %w", err)
	}
	prof, ok := cf.Profiles[profileName]
	if !ok {
		return "", "", "", fmt.Errorf("profile %q not found in %s", profileName, absConfigPath)
	}
	if prof.StateDir != nil && !filepath.IsAbs(strings.TrimSpace(*prof.StateDir)) {
		return "", "", "", errors.New("sign-in requires an absolute profile state directory")
	}
	if err := config.ValidateProfile(prof); err != nil {
		return "", "", "", fmt.Errorf("invalid saved profile %q: %w", profileName, err)
	}

	rawExe, err := deps.executable()
	if err != nil {
		return "", "", "", fmt.Errorf("resolve executable path: %w", err)
	}
	rawExe = strings.TrimSpace(rawExe)
	if rawExe == "" {
		return "", "", "", errors.New("resolve executable path: empty path")
	}
	exePath, err = filepath.Abs(rawExe)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve executable path: %w", err)
	}
	if err := validateNoControlChars("executable path", exePath); err != nil {
		return "", "", "", err
	}

	return exePath, absConfigPath, profileName, nil
}

func autostartArgs(absConfigPath, profileName string) []string {
	return []string{"-desktop", "-at-sign-in", "-ui-port", "0", "-config", absConfigPath, "-profile", profileName}
}

func validateNoControlChars(label, s string) error {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid %s: must not contain control characters", label)
		}
	}
	return nil
}

func linuxConfigBaseDir(deps autostartDeps) (string, error) {
	if xdg := deps.getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		return xdg, nil
	}
	base, err := deps.userConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config directory: %w", err)
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("user config directory is not an absolute path")
	}
	return base, nil
}

func enableLinuxXDG(ctx context.Context, exePath string, args []string, deps autostartDeps) error {
	cfgBase, err := linuxConfigBaseDir(deps)
	if err != nil {
		return err
	}
	desktopPath := filepath.Join(cfgBase, "autostart", xdgDesktopName)
	if _, err := readOwnedRegularFile(desktopPath, xdgManagedMarker); err != nil {
		return err
	}

	execLine, err := formatDesktopExec(exePath, args)
	if err != nil {
		return err
	}
	content := strings.Join([]string{
		"[Desktop Entry]",
		"Type=Application",
		"Version=1.0",
		"Name=taildock",
		"Comment=Portable zero-admin userspace client for Tailscale",
		"Exec=" + execLine,
		"Terminal=false",
		"X-GNOME-Autostart-enabled=true",
		xdgManagedMarker,
		"",
	}, "\n")

	if err := writeFileAtomicallyPrivate(desktopPath, []byte(content)); err != nil {
		return fmt.Errorf("write XDG autostart entry: %w", err)
	}

	// Report cleanup failure so users can resolve duplicate startup entries.
	unitPath := filepath.Join(cfgBase, "systemd", "user", systemdUnitName)
	if owned, checkErr := readOwnedRegularFile(unitPath, systemdManagedMarker); checkErr == nil && owned != nil {
		return removeLinuxSystemdUnit(ctx, unitPath, deps)
	}
	return nil
}

func enableLinuxSystemd(ctx context.Context, exePath string, args []string, deps autostartDeps) error {
	cfgBase, err := linuxConfigBaseDir(deps)
	if err != nil {
		return err
	}
	unitPath := filepath.Join(cfgBase, "systemd", "user", systemdUnitName)
	previous, err := readOwnedRegularFile(unitPath, systemdManagedMarker)
	if err != nil {
		return err
	}

	execStart, err := formatSystemdExecStart(exePath, args)
	if err != nil {
		return err
	}
	content := strings.Join([]string{
		systemdManagedMarker,
		"[Unit]",
		"Description=taildock userspace Tailscale companion",
		"After=network-online.target",
		"Wants=network-online.target",
		"",
		"[Service]",
		"Type=simple",
		"ExecStart=" + execStart,
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	}, "\n")

	if err := writeFileAtomicallyPrivate(unitPath, []byte(content)); err != nil {
		return fmt.Errorf("write systemd user unit: %w", err)
	}

	// An already-enabled service can start the replacement profile on the
	// next sign-in even when systemctl reports a failed update.
	rollback := func(cause error) error {
		current, err := readOwnedRegularFile(unitPath, systemdManagedMarker)
		if err != nil {
			return errors.Join(cause, err)
		}
		if string(current) != content {
			return errors.Join(cause, errors.New("startup unit changed during update, leaving the newer version intact"))
		}
		if previous == nil {
			err = os.Remove(unitPath)
		} else {
			err = writeFileAtomicallyPrivate(unitPath, previous)
		}
		if err != nil {
			return errors.Join(cause, fmt.Errorf("restore previous systemd unit: %w", err))
		}
		reloadCtx, cancel := context.WithTimeout(ctx, autostartCommandTimeout)
		defer cancel()
		if err := deps.runCommand(reloadCtx, "systemctl", "--user", "daemon-reload"); err != nil {
			return errors.Join(cause, fmt.Errorf("reload restored systemd configuration: %w", err))
		}
		return cause
	}
	cmdCtx, cancel := context.WithTimeout(ctx, autostartCommandTimeout)
	defer cancel()
	if err := deps.runCommand(cmdCtx, "systemctl", "--user", "daemon-reload"); err != nil {
		return rollback(fmt.Errorf("reload systemd user units: %w", err))
	}
	if err := deps.runCommand(cmdCtx, "systemctl", "--user", "enable", systemdUnitName); err != nil {
		return rollback(fmt.Errorf("enable systemd user unit: %w", err))
	}

	desktopPath := filepath.Join(cfgBase, "autostart", xdgDesktopName)
	if owned, checkErr := readOwnedRegularFile(desktopPath, xdgManagedMarker); checkErr == nil && owned != nil {
		return os.Remove(desktopPath)
	}
	return nil
}

func disableLinuxAutostart(ctx context.Context, deps autostartDeps) error {
	cfgBase, err := linuxConfigBaseDir(deps)
	if err != nil {
		return err
	}

	desktopPath := filepath.Join(cfgBase, "autostart", xdgDesktopName)
	if _, err := removeOwnedFile(desktopPath, xdgManagedMarker); err != nil {
		return err
	}

	unitPath := filepath.Join(cfgBase, "systemd", "user", systemdUnitName)
	unit, err := readOwnedRegularFile(unitPath, systemdManagedMarker)
	if err != nil {
		return err
	}
	if unit != nil {
		return removeLinuxSystemdUnit(ctx, unitPath, deps)
	}
	return nil
}

func removeLinuxSystemdUnit(ctx context.Context, unitPath string, deps autostartDeps) error {
	cmdCtx, cancel := context.WithTimeout(ctx, autostartCommandTimeout)
	defer cancel()

	var disableErr error
	if err := deps.runCommand(cmdCtx, "systemctl", "--user", "disable", systemdUnitName); err != nil && !errors.Is(err, exec.ErrNotFound) {
		disableErr = fmt.Errorf("disable systemd user unit: %w", err)
	}
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove systemd user unit: %w", err)
	}
	if err := deps.runCommand(cmdCtx, "systemctl", "--user", "daemon-reload"); err != nil && !errors.Is(err, exec.ErrNotFound) && disableErr == nil {
		return fmt.Errorf("reload systemd user units: %w", err)
	}
	return disableErr
}

func enableWindowsAutostart(ctx context.Context, exePath string, args []string, deps autostartDeps) error {
	startupDir, err := deps.windowsStartupDir(deps.getenv)
	if err != nil {
		return err
	}
	startupDir = strings.TrimSpace(startupDir)
	if !filepath.IsAbs(startupDir) {
		return errors.New("Windows Startup directory is not an absolute path")
	}

	lnkPath := filepath.Join(startupDir, windowsShortcutName)
	if _, err := checkOwnedWindowsShortcut(ctx, lnkPath, deps); err != nil {
		return err
	}

	argStr, err := formatWindowsArgs(args)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(startupDir, 0o700); err != nil {
		return fmt.Errorf("create Windows Startup directory: %w", err)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, autostartCommandTimeout)
	defer cancel()
	if err := deps.writeWindowsShortcut(cmdCtx, windowsShortcutSpec{
		Path:        lnkPath,
		TargetPath:  exePath,
		Arguments:   argStr,
		WorkingDir:  filepath.Dir(exePath),
		Description: windowsShortcutDesc,
	}); err != nil {
		return fmt.Errorf("create Windows Startup shortcut: %w", err)
	}
	return nil
}

func disableWindowsAutostart(ctx context.Context, deps autostartDeps) error {
	startupDir, err := deps.windowsStartupDir(deps.getenv)
	if err != nil {
		return err
	}
	startupDir = strings.TrimSpace(startupDir)
	if !filepath.IsAbs(startupDir) {
		return errors.New("Windows Startup directory is not an absolute path")
	}

	lnkPath := filepath.Join(startupDir, windowsShortcutName)
	exists, err := checkOwnedWindowsShortcut(ctx, lnkPath, deps)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := os.Remove(lnkPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove Windows Startup shortcut: %w", err)
	}
	return nil
}

func checkOwnedWindowsShortcut(ctx context.Context, lnkPath string, deps autostartDeps) (bool, error) {
	info, err := os.Lstat(lnkPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat shortcut %s: %w", lnkPath, err)
	}
	if !info.Mode().IsRegular() {
		return true, fmt.Errorf("refusing to modify non-regular shortcut path %s", lnkPath)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, autostartCommandTimeout)
	defer cancel()
	desc, err := deps.readWindowsShortcutDesc(cmdCtx, lnkPath)
	if err != nil {
		return true, fmt.Errorf("verify shortcut ownership %s: %w", lnkPath, err)
	}
	if desc != windowsShortcutDesc {
		return true, fmt.Errorf("refusing to modify unmanaged shortcut %s", lnkPath)
	}
	return true, nil
}

func readOwnedRegularFile(path, marker string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to modify non-regular file %s", path)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxOwnedFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxOwnedFileBytes || !slices.Contains(strings.Split(string(data), "\n"), marker) {
		return nil, fmt.Errorf("refusing to modify unmanaged file %s", path)
	}
	return data, nil
}

func removeOwnedFile(path, marker string) (bool, error) {
	data, err := readOwnedRegularFile(path, marker)
	if err != nil || data == nil {
		return false, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove %s: %w", path, err)
	}
	return true, nil
}

// formatDesktopExec encodes argv for a freedesktop Desktop Entry Exec= value:
// 1) field code '%' -> "%%",
// 2) Exec-level double-quoting for reserved characters with \, ", `, $ escaped,
// 3) Desktop Entry string-value escaping ('\' -> '\\').
func formatDesktopExec(exe string, args []string) (string, error) {
	tokens := make([]string, 0, 1+len(args))
	tokens = append(tokens, exe)
	tokens = append(tokens, args...)

	encoded := make([]string, len(tokens))
	for i, tok := range tokens {
		if err := validateNoControlChars("autostart argument", tok); err != nil {
			return "", err
		}
		tok = strings.ReplaceAll(tok, "%", "%%")
		needsQuote := tok == "" || strings.ContainsAny(tok, " \t\"'\\><~|&;$*?()#`=")
		if needsQuote {
			var b strings.Builder
			b.WriteByte('"')
			for j := 0; j < len(tok); j++ {
				switch tok[j] {
				case '\\', '"', '`', '$':
					b.WriteByte('\\')
				}
				b.WriteByte(tok[j])
			}
			b.WriteByte('"')
			tok = b.String()
		}
		// Apply Desktop Entry string-value escaping before Exec parsing.
		encoded[i] = strings.ReplaceAll(tok, `\`, `\\`)
	}
	return strings.Join(encoded, " "), nil
}

// formatSystemdExecStart encodes argv for a systemd service ExecStart= line:
// escapes '%' specifiers as '%%', '$' environment expansion as '$$', and
// double-quotes tokens containing whitespace or special syntax.
func formatSystemdExecStart(exe string, args []string) (string, error) {
	tokens := make([]string, 0, 1+len(args))
	tokens = append(tokens, exe)
	tokens = append(tokens, args...)

	encoded := make([]string, len(tokens))
	for i, tok := range tokens {
		if err := validateNoControlChars("autostart argument", tok); err != nil {
			return "", err
		}
		tok = strings.ReplaceAll(tok, "%", "%%")
		tok = strings.ReplaceAll(tok, "$", "$$")

		needsQuote := tok == "" || strings.ContainsAny(tok, " \t\"'\\;")
		if i == 0 && len(tok) > 0 && strings.ContainsRune("-@+!:", rune(tok[0])) {
			needsQuote = true
		}
		if needsQuote {
			var b strings.Builder
			b.WriteByte('"')
			for j := 0; j < len(tok); j++ {
				if tok[j] == '\\' || tok[j] == '"' {
					b.WriteByte('\\')
				}
				b.WriteByte(tok[j])
			}
			b.WriteByte('"')
			tok = b.String()
		}
		encoded[i] = tok
	}
	return strings.Join(encoded, " "), nil
}

// formatWindowsArgs formats arguments using exact Windows CommandLineToArgvW
// quoting rules so the target process receives identical os.Args.
func formatWindowsArgs(args []string) (string, error) {
	encoded := make([]string, len(args))
	for i, arg := range args {
		if err := validateNoControlChars("autostart argument", arg); err != nil {
			return "", err
		}
		encoded[i] = escapeWindowsArg(arg)
	}
	return strings.Join(encoded, " "), nil
}

func escapeWindowsArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\"") {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			backslashes++
		case '"':
			for j := 0; j < backslashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
		default:
			for j := 0; j < backslashes; j++ {
				b.WriteByte('\\')
			}
			backslashes = 0
			b.WriteByte(arg[i])
		}
	}
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func writeFileAtomicallyPrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".taildock-lifecycle-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	cleanup = false
	return nil
}
