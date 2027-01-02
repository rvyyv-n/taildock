package pac

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type regEntry struct {
	valType uint32
	strVal  string
	intVal  uint64
	isInt   bool
}

type fakeWinRegStore struct {
	entries      map[string]regEntry
	writableErr  error
	readErr      error
	writeErr     error
	deleteErr    error
	policyErrKey string
}

func newFakeWinRegStore() *fakeWinRegStore {
	return &fakeWinRegStore{entries: make(map[string]regEntry)}
}

func regKey(root winRegRoot, subkey, name string) string {
	return root.String() + `\` + subkey + `\` + name
}

func (s *fakeWinRegStore) setString(root winRegRoot, subkey, name, val string, valType uint32) {
	s.entries[regKey(root, subkey, name)] = regEntry{valType: valType, strVal: val}
}

func (s *fakeWinRegStore) setDWORD(root winRegRoot, subkey, name string, val uint64) {
	s.entries[regKey(root, subkey, name)] = regEntry{valType: 4, intVal: val, isInt: true}
}

func (s *fakeWinRegStore) checkWritable(winRegRoot, string) error {
	return s.writableErr
}

func (s *fakeWinRegStore) readDWORD(root winRegRoot, subkey, name string) (uint64, bool, error) {
	k := regKey(root, subkey, name)
	if s.policyErrKey == k {
		return 0, false, errors.New("access denied")
	}
	e, ok := s.entries[k]
	if !ok {
		return 0, false, nil
	}
	if !e.isInt {
		return 0, true, errUnexpectedRegType
	}
	return e.intVal, true, nil
}

func (s *fakeWinRegStore) readString(root winRegRoot, subkey, name string) (string, uint32, bool, error) {
	if s.readErr != nil {
		return "", 0, false, s.readErr
	}
	e, ok := s.entries[regKey(root, subkey, name)]
	if !ok {
		return "", 0, false, nil
	}
	if e.isInt || (e.valType != regSZ && e.valType != regExpandSZ) {
		return "", e.valType, true, errUnexpectedRegType
	}
	return e.strVal, e.valType, true, nil
}

func (s *fakeWinRegStore) writeString(root winRegRoot, subkey, name, val string, valType uint32) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	s.entries[regKey(root, subkey, name)] = regEntry{valType: valType, strVal: val}
	return nil
}

func (s *fakeWinRegStore) deleteValue(root winRegRoot, subkey, name string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.entries, regKey(root, subkey, name))
	return nil
}

func TestWindowsBackendPresenceValueAndTypePreservation(t *testing.T) {
	const pacURL = "http://127.0.0.1:8300/proxy.pac"

	t.Run("absent_to_deleted", func(t *testing.T) {
		store := newFakeWinRegStore()
		notifies := 0
		b := &windowsBackend{store: store, notifyFn: func() error { notifies++; return nil }}
		c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		got, ok := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
		if !ok || got.strVal != pacURL || got.valType != regSZ {
			t.Fatalf("unexpected enabled registry entry: ok=%v %+v", ok, got)
		}
		if notifies != 1 {
			t.Fatalf("notifies = %d, want 1", notifies)
		}

		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if _, ok := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]; ok {
			t.Fatal("AutoConfigURL should have been deleted on Disable")
		}
		if notifies != 2 {
			t.Fatalf("notifies = %d, want 2", notifies)
		}
	})

	t.Run("preserves_REG_SZ", func(t *testing.T) {
		store := newFakeWinRegStore()
		store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, "https://corp.example/wpad.dat", regSZ)
		b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
		c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		got, ok := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
		if !ok || got.strVal != "https://corp.example/wpad.dat" || got.valType != regSZ {
			t.Fatalf("failed to preserve REG_SZ: ok=%v %+v", ok, got)
		}
	})

	t.Run("preserves_REG_EXPAND_SZ", func(t *testing.T) {
		store := newFakeWinRegStore()
		store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, "%CORP_PAC_URL%/proxy.pac", regExpandSZ)
		b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
		c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		got, ok := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
		if !ok || got.strVal != "%CORP_PAC_URL%/proxy.pac" || got.valType != regExpandSZ {
			t.Fatalf("failed to preserve REG_EXPAND_SZ: ok=%v %+v", ok, got)
		}
	})

	t.Run("rejects_unexpected_type_without_leaking", func(t *testing.T) {
		store := newFakeWinRegStore()
		store.setDWORD(winHKCU, winInternetSettingsKey, winAutoConfigURLName, 12345)
		b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
		c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

		if err := c.Enable(pacURL); err == nil {
			t.Fatal("expected Enable to reject non-string AutoConfigURL")
		}
	})
}

func TestWindowsBackendGPOPolicies(t *testing.T) {
	const secretPolicyURL = "https://policy.secret.corp/pac?key=SECRET_GPO_123"

	cases := []struct {
		name  string
		setup func(*fakeWinRegStore)
	}{
		{
			name: "HKLM_ProxySettingsPerUser_0",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKLM, winPoliciesInternetKey, "ProxySettingsPerUser", 0)
			},
		},
		{
			name: "HKCU_ProxySettingsPerUser_0",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKCU, winPoliciesInternetKey, "ProxySettingsPerUser", 0)
			},
		},
		{
			name: "HKLM_Policy_AutoConfigURL",
			setup: func(s *fakeWinRegStore) {
				s.setString(winHKLM, winPoliciesInternetKey, winAutoConfigURLName, secretPolicyURL, regSZ)
			},
		},
		{
			name: "HKCU_Policy_empty_AutoConfigURL",
			setup: func(s *fakeWinRegStore) {
				s.setString(winHKCU, winPoliciesInternetKey, winAutoConfigURLName, "", regSZ)
			},
		},
		{
			name: "HKCU_Policy_AutoConfigURL",
			setup: func(s *fakeWinRegStore) {
				s.setString(winHKCU, winPoliciesInternetKey, winAutoConfigURLName, secretPolicyURL, regSZ)
			},
		},
		{
			name: "HKLM_IE_Autoconfig_Lock",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKLM, winPoliciesIEPanelKey, "Autoconfig", 1)
			},
		},
		{
			name: "HKCU_IE_Proxy_Lock",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKCU, winPoliciesIEPanelKey, "Proxy", 1)
			},
		},
		{
			name: "HKLM_IE_Connection_Settings_Lock",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKLM, winPoliciesIEPanelKey, "Connection Settings", 1)
			},
		},
		{
			name: "HKLM_IE_Connwiz_Admin_Lock",
			setup: func(s *fakeWinRegStore) {
				s.setDWORD(winHKLM, winPoliciesIEPanelKey, "Connwiz Admin Lock", 1)
			},
		},
		{
			name: "HKCU_not_writable",
			setup: func(s *fakeWinRegStore) {
				s.writableErr = errors.New("access denied")
			},
		},
		{
			name: "Policy_read_error_fail_closed",
			setup: func(s *fakeWinRegStore) {
				s.policyErrKey = regKey(winHKLM, winPoliciesInternetKey, "ProxySettingsPerUser")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeWinRegStore()
			tc.setup(store)
			b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
			c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

			err := c.Enable("http://127.0.0.1:8310/proxy.pac")
			if err == nil {
				t.Fatalf("expected GPO check %s to block Enable", tc.name)
			}
			if strings.Contains(err.Error(), secretPolicyURL) {
				t.Fatalf("policy error leaked secret URL: %v", err)
			}
			if c.Active() {
				t.Fatal("controller must not become active when blocked by GPO")
			}
		})
	}

	// Permissive policy values (ProxySettingsPerUser=1, locks=0) must be allowed.
	store := newFakeWinRegStore()
	store.setDWORD(winHKLM, winPoliciesInternetKey, "ProxySettingsPerUser", 1)
	store.setDWORD(winHKLM, winPoliciesIEPanelKey, "Autoconfig", 0)
	store.setDWORD(winHKLM, winPoliciesIEPanelKey, "Proxy", 0)
	b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
	c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})
	if err := c.Enable("http://127.0.0.1:8311/proxy.pac"); err != nil {
		t.Fatalf("Enable with permissive policy values failed: %v", err)
	}
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
}

func TestWindowsBackendForeignEditsPreservedAndNoSecretLeaks(t *testing.T) {
	const priorSecret = "https://corp.internal/pac?token=WIN_SECRET_999"
	const userEdit = "https://user-new.example/custom.pac"
	const pacURL = "http://127.0.0.1:8320/proxy.pac"

	store := newFakeWinRegStore()
	store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, priorSecret, regSZ)
	notifies := 0
	b := &windowsBackend{store: store, notifyFn: func() error { notifies++; return nil }}
	c := newTestController(t, t.TempDir(), "windows", b, map[backendID]backend{backendWindows: b})

	if err := c.Enable(pacURL); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}

	// User manually edits AutoConfigURL while taildock is running.
	store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, userEdit, regSZ)
	notifies = 0
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
	got := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
	if got.strVal != userEdit {
		t.Fatalf("foreign edit clobbered: got %q, want %q", got.strVal, userEdit)
	}
	if notifies != 0 {
		t.Fatalf("expected 0 notifies when no field was changed, got %d", notifies)
	}

	// Verify restore failure never leaks priorSecret.
	store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, priorSecret, regSZ)
	if err := c.Enable(pacURL); err != nil {
		t.Fatalf("second Enable failed: %v", err)
	}
	store.writeErr = errors.New("registry write denied")
	err := c.Disable()
	if err == nil {
		t.Fatal("expected Disable to fail on registry write error")
	}
	if strings.Contains(err.Error(), priorSecret) {
		t.Fatalf("Disable error leaked previous setting: %v", err)
	}
	store.writeErr = nil
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable retry failed: %v", err)
	}
}

func TestWindowsBackendRespectsChangedPolicyBeforeRestore(t *testing.T) {
	const pacURL = "http://127.0.0.1:8325/proxy.pac"
	const priorURL = "https://corp.example/prior.pac"

	baseDir := t.TempDir()
	store := newFakeWinRegStore()
	store.setString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, priorURL, regSZ)
	b := &windowsBackend{store: store, notifyFn: func() error { return nil }}
	c := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})

	if err := c.Enable(pacURL); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}

	// Simulate GPO applied while PAC is active.
	store.setDWORD(winHKLM, winPoliciesIEPanelKey, "Autoconfig", 1)
	if err := c.Disable(); err == nil {
		t.Fatal("expected Disable to respect newly enforced GPO before restoring")
	}
	if !c.Active() {
		t.Fatal("controller must retain ownership when policy blocks restore")
	}
	got := store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
	if got.strVal != pacURL {
		t.Fatalf("registry should not have been modified while GPO blocked restore: got %q", got.strVal)
	}

	// Once GPO is lifted, Disable retry succeeds and restores prior setting.
	delete(store.entries, regKey(winHKLM, winPoliciesIEPanelKey, "Autoconfig"))
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable retry after GPO cleared failed: %v", err)
	}
	got = store.entries[regKey(winHKCU, winInternetSettingsKey, winAutoConfigURLName)]
	if got.strVal != priorURL {
		t.Fatalf("prior URL not restored on retry: got %q, want %q", got.strVal, priorURL)
	}
}

func TestWindowsResolvePACDirUsesLocalAppData(t *testing.T) {
	base := filepath.Join(t.TempDir(), "LocalAppData")
	dir, err := resolvePACDir(
		"windows",
		func(k string) string {
			if k == "LOCALAPPDATA" {
				return base
			}
			return ""
		},
		func() (string, error) { return "", errors.New("should prefer LOCALAPPDATA") },
	)
	if err != nil {
		t.Fatalf("resolvePACDir failed: %v", err)
	}
	want := filepath.Join(base, "taildock", "pac")
	if dir != want {
		t.Fatalf("resolvePACDir = %q, want %q", dir, want)
	}
}
