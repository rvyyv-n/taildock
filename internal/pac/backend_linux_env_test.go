//go:build linux

package pac

import (
	"errors"
	"testing"
)

func TestCheckGNOMESettingsStoreEnv(t *testing.T) {
	if err := checkGNOMESettingsStoreEnv(func(k string) string {
		if k == "DBUS_SESSION_BUS_ADDRESS" {
			return "unix:path=/tmp/fake-bus"
		}
		return ""
	}); err != nil {
		t.Fatalf("valid session bus should pass: %v", err)
	}

	if err := checkGNOMESettingsStoreEnv(func(k string) string {
		switch k {
		case "DBUS_SESSION_BUS_ADDRESS":
			return "unix:path=/tmp/fake-bus"
		case "GSETTINGS_BACKEND":
			return "memory"
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("GSETTINGS_BACKEND=memory should be rejected")
	}

	err := checkGNOMESettingsStoreEnv(func(string) string { return "" })
	if !errors.Is(err, errNoSessionBus) {
		t.Fatalf("empty session bus env err = %v, want errNoSessionBus", err)
	}
}
