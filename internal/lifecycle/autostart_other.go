//go:build !windows

package lifecycle

import (
	"context"
	"errors"
)

func platformWindowsStartupDir(func(string) string) (string, error) {
	return "", errors.New("Windows Startup shortcut is only supported on Windows")
}

func platformWriteWindowsShortcut(context.Context, windowsShortcutSpec) error {
	return errors.New("Windows Startup shortcut is only supported on Windows")
}

func platformReadWindowsShortcutDesc(context.Context, string) (string, error) {
	return "", errors.New("Windows Startup shortcut is only supported on Windows")
}
