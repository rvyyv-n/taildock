//go:build windows

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	// Constant scripts read all inputs strictly from environment variables to
	// eliminate any possibility of PowerShell command or quote injection.
	psCreateShortcutScript = `$ErrorActionPreference = 'Stop'
$shell = New-Object -ComObject WScript.Shell
$s = $shell.CreateShortcut($env:TAILDOCK_LNK_PATH)
$s.TargetPath = $env:TAILDOCK_LNK_TARGET
$s.Arguments = $env:TAILDOCK_LNK_ARGS
$s.WorkingDirectory = $env:TAILDOCK_LNK_WORKDIR
$s.Description = $env:TAILDOCK_LNK_DESC
$s.Save()`

	psReadShortcutDescScript = `$ErrorActionPreference = 'Stop'
$shell = New-Object -ComObject WScript.Shell
$s = $shell.CreateShortcut($env:TAILDOCK_LNK_PATH)
[Console]::Out.Write($s.Description)`
)

func platformWindowsStartupDir(getenv func(string) string) (string, error) {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Startup, 0); err == nil && filepath.IsAbs(p) {
		return p, nil
	}
	if appData := getenv("APPDATA"); filepath.IsAbs(appData) {
		return filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup"), nil
	}
	return "", errors.New("locate Windows Startup directory: APPDATA unavailable")
}

func windowsPowerShellExe() string {
	if root := os.Getenv("SystemRoot"); filepath.IsAbs(root) {
		return filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	}
	return "powershell.exe"
}

func platformWriteWindowsShortcut(ctx context.Context, spec windowsShortcutSpec) error {
	cmd := exec.CommandContext(ctx, windowsPowerShellExe(),
		"-NoProfile", "-NonInteractive",
		"-Command", psCreateShortcutScript,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(),
		"TAILDOCK_LNK_PATH="+spec.Path,
		"TAILDOCK_LNK_TARGET="+spec.TargetPath,
		"TAILDOCK_LNK_ARGS="+spec.Arguments,
		"TAILDOCK_LNK_WORKDIR="+spec.WorkingDir,
		"TAILDOCK_LNK_DESC="+spec.Description,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return fmt.Errorf("%w (%s)", err, detail)
		}
		return err
	}
	return nil
}

func platformReadWindowsShortcutDesc(ctx context.Context, path string) (string, error) {
	cmd := exec.CommandContext(ctx, windowsPowerShellExe(),
		"-NoProfile", "-NonInteractive",
		"-Command", psReadShortcutDescScript,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(), "TAILDOCK_LNK_PATH="+path)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}
