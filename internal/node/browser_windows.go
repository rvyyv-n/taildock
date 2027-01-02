//go:build windows

package node

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func openBrowserPlatform(safeURL string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(safeURL)
	if err != nil {
		return err
	}
	if err := windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return fmt.Errorf("ShellExecute open URL: %w", err)
	}
	return nil
}
