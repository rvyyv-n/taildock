// Package sessionbus locates an existing desktop bus without launching one.
package sessionbus

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
)

// Address also handles systemd user services that inherit only XDG_RUNTIME_DIR.
func Address(getenv func(string) string) string {
	if addr := strings.TrimSpace(getenv("DBUS_SESSION_BUS_ADDRESS")); addr != "" {
		return addr
	}
	if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); filepath.IsAbs(runtimeDir) {
		sock := filepath.Join(runtimeDir, "bus")
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return "unix:path=" + dbus.EscapeBusAddressValue(sock)
		}
	}
	return ""
}
