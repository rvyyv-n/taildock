package pac

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectLinuxDesktop(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want backendID
	}{
		{"ubuntu_gnome", map[string]string{"XDG_CURRENT_DESKTOP": "ubuntu:GNOME"}, backendGNOME},
		{"gnome", map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}, backendGNOME},
		{"kde", map[string]string{"XDG_CURRENT_DESKTOP": "KDE"}, backendKDE},
		{"plasma", map[string]string{"XDG_CURRENT_DESKTOP": "KDE:Plasma"}, backendKDE},
		{"kde_full_session", map[string]string{"KDE_FULL_SESSION": "true"}, backendKDE},
		{"desktop_session_plasma", map[string]string{"DESKTOP_SESSION": "plasmawayland"}, backendKDE},
		{"desktop_session_gnome", map[string]string{"DESKTOP_SESSION": "gnome"}, backendGNOME},
		{"unsupported_xfce", map[string]string{"XDG_CURRENT_DESKTOP": "XFCE"}, ""},
		{"headless_empty", map[string]string{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectLinuxDesktop(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("detectLinuxDesktop = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGVariantStringRoundTrip(t *testing.T) {
	inputs := []string{
		"",
		"none",
		"auto",
		"http://127.0.0.1:8080/proxy.pac",
		"https://corp.example/pac?a=1&b='quoted'",
		`path\with\backslashes`,
		"-leading-dash",
		"spaces and\ttabs\nnewlines",
		"unicode-✓-é",
		"\x01\x1f\x7f",
	}
	for _, in := range inputs {
		q := quoteGVariantString(in)
		if !strings.HasPrefix(q, "'") || !strings.HasSuffix(q, "'") {
			t.Fatalf("quoteGVariantString(%q) = %q not single-quoted", in, q)
		}
		got, err := parseGVariantString(q + "\n")
		if err != nil {
			t.Fatalf("parseGVariantString(%q) failed: %v", q, err)
		}
		if got != in {
			t.Fatalf("round-trip mismatch: got %q, want %q", got, in)
		}
	}

	// Double-quoted and @s prefixed forms returned by gsettings get.
	if got, err := parseGVariantString("@s ''\n"); err != nil || got != "" {
		t.Fatalf("parse @s '' = (%q, %v)", got, err)
	}
	if got, err := parseGVariantString(`"it's ok"` + "\n"); err != nil || got != "it's ok" {
		t.Fatalf(`parse "it's ok" = (%q, %v)`, got, err)
	}
	if _, err := parseGVariantString("unquoted"); err == nil {
		t.Fatal("expected error for unquoted GVariant string")
	}
}

// --- Fake gsettings runner for isolated GNOME tests ---

type fakeGSettings struct {
	missingBin   bool
	writable     map[string]string
	values       map[string]string
	failSetKey   string
	failGetKey   string
	dropWriteKey string
	writeOrder   []string
	invocations  [][]string
}

func newFakeGSettings(mode, url string) *fakeGSettings {
	return &fakeGSettings{
		writable: map[string]string{
			gnomeKeyMode: "true",
			gnomeKeyURL:  "true",
		},
		values: map[string]string{
			gnomeKeyMode: mode,
			gnomeKeyURL:  url,
		},
	}
}

func (f *fakeGSettings) lookPath(name string) (string, error) {
	if name != "gsettings" || f.missingBin {
		return "", errors.New("not found")
	}
	return "/usr/bin/gsettings", nil
}

func (f *fakeGSettings) run(_ context.Context, path string, args ...string) ([]byte, error) {
	if path != "/usr/bin/gsettings" {
		return nil, errors.New("unexpected binary")
	}
	f.invocations = append(f.invocations, append([]string(nil), args...))
	if len(args) < 3 || args[1] != gnomeProxySchema {
		return nil, errors.New("invalid args")
	}
	op, key := args[0], args[2]
	switch op {
	case "writable":
		w, ok := f.writable[key]
		if !ok {
			return nil, errors.New("schema missing")
		}
		return []byte(w + "\n"), nil
	case "get":
		if f.failGetKey == key {
			return nil, errors.New("get failed")
		}
		return []byte(quoteGVariantString(f.values[key]) + "\n"), nil
	case "set":
		if len(args) != 4 {
			return nil, errors.New("missing value")
		}
		if f.failSetKey == key {
			return nil, errors.New("set failed")
		}
		v, err := parseGVariantString(args[3])
		if err != nil {
			return nil, err
		}
		f.writeOrder = append(f.writeOrder, key)
		if f.dropWriteKey == key {
			// Simulate gsettings exiting 0 without persisting the value.
			return nil, nil
		}
		f.values[key] = v
		return nil, nil
	default:
		return nil, errors.New("unknown op")
	}
}

func TestGNOMEBackendLifecyclePolicyRollbackAndForeignEdits(t *testing.T) {
	const pacURL = "http://127.0.0.1:8400/proxy.pac"
	const secretPrev = "https://corp.internal/gnome?token=GNOME_SECRET_456"

	t.Run("fresh_enable_disable_write_order", func(t *testing.T) {
		gs := newFakeGSettings("none", "")
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if gs.values[gnomeKeyURL] != pacURL || gs.values[gnomeKeyMode] != "auto" {
			t.Fatalf("unexpected enabled state: %+v", gs.values)
		}
		// Must write URL first, mode second on Enable.
		if len(gs.writeOrder) != 2 || gs.writeOrder[0] != gnomeKeyURL || gs.writeOrder[1] != gnomeKeyMode {
			t.Fatalf("unexpected enable write order: %v", gs.writeOrder)
		}

		gs.writeOrder = nil
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if gs.values[gnomeKeyMode] != "none" || gs.values[gnomeKeyURL] != "" {
			t.Fatalf("unexpected disabled state: %+v", gs.values)
		}
		// Must restore mode=none first, URL second on Disable.
		if len(gs.writeOrder) != 2 || gs.writeOrder[0] != gnomeKeyMode || gs.writeOrder[1] != gnomeKeyURL {
			t.Fatalf("unexpected disable write order: %v", gs.writeOrder)
		}
	})

	t.Run("preserves_existing_user_PAC", func(t *testing.T) {
		gs := newFakeGSettings("auto", secretPrev)
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if gs.values[gnomeKeyMode] != "auto" || gs.values[gnomeKeyURL] != secretPrev {
			t.Fatalf("existing user PAC not restored: %+v", gs.values)
		}
	})

	t.Run("policy_locked_and_missing_gsettings", func(t *testing.T) {
		gs := newFakeGSettings("none", "")
		gs.writable[gnomeKeyURL] = "false"
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})
		if err := c.Enable(pacURL); err == nil {
			t.Fatal("expected Enable to fail when autoconfig-url is locked")
		}

		gs2 := newFakeGSettings("none", "")
		gs2.missingBin = true
		b2 := &gnomeBackend{runner: gs2}
		c2 := newTestController(t, t.TempDir(), "linux", b2, map[backendID]backend{backendGNOME: b2})
		if err := c2.Enable(pacURL); err == nil {
			t.Fatal("expected Enable to fail when gsettings is missing")
		}
	})

	t.Run("partial_write_rollback_mode_fails", func(t *testing.T) {
		gs := newFakeGSettings("none", secretPrev)
		gs.failSetKey = gnomeKeyMode
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		err := c.Enable(pacURL)
		if err == nil {
			t.Fatal("expected Enable to fail when mode write fails")
		}
		if strings.Contains(err.Error(), secretPrev) {
			t.Fatalf("error leaked previous URL: %v", err)
		}
		if c.Active() {
			t.Fatal("controller should not be active after successful rollback")
		}
		if gs.values[gnomeKeyMode] != "none" || gs.values[gnomeKeyURL] != secretPrev {
			t.Fatalf("partial write not rolled back cleanly: %+v", gs.values)
		}
	})

	t.Run("foreign_edit_url_to_another_PAC_preserves_auto_mode", func(t *testing.T) {
		gs := newFakeGSettings("none", "")
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		// User switches to their own PAC while mode stays "auto".
		const userPAC = "https://user-pac.example/proxy.pac"
		gs.values[gnomeKeyURL] = userPAC

		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if gs.values[gnomeKeyURL] != userPAC || gs.values[gnomeKeyMode] != "auto" {
			t.Fatalf("user's new PAC or auto mode clobbered: %+v", gs.values)
		}
	})

	t.Run("foreign_edit_mode_only_still_cleans_taildock_url", func(t *testing.T) {
		gs := newFakeGSettings("none", secretPrev)
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		// User switches mode to manual; taildock URL still lingering.
		gs.values[gnomeKeyMode] = "manual"

		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if gs.values[gnomeKeyMode] != "manual" {
			t.Fatalf("user manual mode clobbered: %+v", gs.values)
		}
		if gs.values[gnomeKeyURL] != secretPrev {
			t.Fatalf("taildock URL should have been restored to prior value, got %q", gs.values[gnomeKeyURL])
		}
	})

	t.Run("restore_error_never_leaks_previous_url", func(t *testing.T) {
		gs := newFakeGSettings("auto", secretPrev)
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		gs.failSetKey = gnomeKeyURL
		err := c.Disable()
		if err == nil {
			t.Fatal("expected Disable to fail")
		}
		if strings.Contains(err.Error(), secretPrev) {
			t.Fatalf("Disable error leaked previous setting: %v", err)
		}
		gs.failSetKey = ""
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable retry failed: %v", err)
		}
	})

	t.Run("gsettings_set_readback_catches_non_persisted_write_on_enable_and_restore", func(t *testing.T) {
		gs := newFakeGSettings("none", secretPrev)
		gs.dropWriteKey = gnomeKeyMode
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})

		// Enable must fail when mode write exits 0 without persisting, and roll back URL.
		if err := c.Enable(pacURL); err == nil {
			t.Fatal("expected Enable to fail when gsettings set did not persist mode")
		}
		if gs.values[gnomeKeyURL] != secretPrev {
			t.Fatalf("URL not rolled back after non-persisted mode write: %+v", gs.values)
		}

		// Enable cleanly, then simulate silent drop during restore.
		gs.dropWriteKey = ""
		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		gs.dropWriteKey = gnomeKeyURL
		err := c.Disable()
		if err == nil {
			t.Fatal("expected Disable to fail when gsettings restore did not persist")
		}
		if strings.Contains(err.Error(), secretPrev) {
			t.Fatalf("restore read-back error leaked previous URL: %v", err)
		}
		if !c.Active() {
			t.Fatal("controller must retain ownership when restore did not persist")
		}
		gs.dropWriteKey = ""
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable retry failed: %v", err)
		}
		if gs.values[gnomeKeyURL] != secretPrev || gs.values[gnomeKeyMode] != "none" {
			t.Fatalf("retry did not restore prior settings: %+v", gs.values)
		}
	})

	t.Run("logged_out_session_no_settings_store_never_loses_journal", func(t *testing.T) {
		baseDir := t.TempDir()
		journalPath := filepath.Join(baseDir, "taildock", "pac", journalFileName)

		gs := newFakeGSettings("none", "")
		loggedOut := false
		b := &gnomeBackend{
			runner: gs,
			checkStoreFn: func() error {
				if loggedOut {
					return errNoSessionBus
				}
				return nil
			},
		}
		c1 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})
		if err := c1.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		// Simulate crash, then recovery attempt in a logged-out session with no dconf bus.
		_ = c1.fl.Release()
		c1.fl = nil
		c1.active = false
		loggedOut = true

		c2 := newTestController(t, baseDir, "linux", nil, map[backendID]backend{backendGNOME: b})
		if err := c2.Recover(); err == nil {
			t.Fatal("expected Recover to fail when GNOME settings store is unavailable")
		}
		if _, err := os.Stat(journalPath); err != nil {
			t.Fatalf("journal must NOT be lost in a logged-out session: %v", err)
		}

		// User logs back in: Recover now restores dconf and removes journal.
		loggedOut = false
		if err := c2.Recover(); err != nil {
			t.Fatalf("Recover after login failed: %v", err)
		}
		if gs.values[gnomeKeyMode] != "none" || gs.values[gnomeKeyURL] != "" {
			t.Fatalf("GNOME settings not restored after login: %+v", gs.values)
		}
		if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("journal should be removed after recovery succeeded: %v", err)
		}
	})

	t.Run("policy_masks_user_url_until_unlock", func(t *testing.T) {
		base := t.TempDir()
		gs := newFakeGSettings("manual", secretPrev)
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, base, "linux", b, map[backendID]backend{backendGNOME: b})
		if err := c.Enable(pacURL); err != nil {
			t.Fatal(err)
		}

		// A policy override changes the effective value returned by gsettings
		// while leaving the user value intact underneath it.
		gs.writable[gnomeKeyURL] = "false"
		gs.values[gnomeKeyURL] = "https://managed.example/proxy.pac"
		if err := c.Disable(); err == nil || !c.Active() {
			t.Fatal("a managed URL was mistaken for a user edit")
		}
		if _, err := os.Stat(filepath.Join(base, "taildock", "pac", journalFileName)); err != nil {
			t.Fatal(err)
		}
		gs.writable[gnomeKeyURL] = "true"
		gs.values[gnomeKeyURL] = pacURL
		if err := c.Disable(); err != nil {
			t.Fatal(err)
		}
		if gs.values[gnomeKeyURL] != secretPrev || gs.values[gnomeKeyMode] != "manual" {
			t.Fatal("prior settings were not restored after policy unlock")
		}
	})

	t.Run("changed_policy_before_restore_blocks_write_and_retains_journal", func(t *testing.T) {
		gs := newFakeGSettings("none", "")
		b := &gnomeBackend{runner: gs}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendGNOME: b})
		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		gs.writable[gnomeKeyMode] = "false"
		if err := c.Disable(); err == nil {
			t.Fatal("expected Disable to respect policy lock added after Enable")
		}
		if !c.Active() {
			t.Fatal("Active() should remain true when policy blocks restore")
		}
		gs.writable[gnomeKeyMode] = "true"
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable retry failed: %v", err)
		}
	})
}

// --- Isolated temp-dir KDE store for KDE tests ---

type fakeKDEStore struct {
	sysPaths    []string
	userPath    string
	writableErr error
	failWriteAt int
	writeCalls  int
	writeErr    error
}

func newFakeKDEStore(t *testing.T) *fakeKDEStore {
	t.Helper()
	dir := t.TempDir()
	return &fakeKDEStore{
		userPath: filepath.Join(dir, "kioslaverc"),
	}
}

func (s *fakeKDEStore) systemConfigPaths() []string     { return s.sysPaths }
func (s *fakeKDEStore) userConfigPath() (string, error) { return s.userPath, nil }
func (s *fakeKDEStore) readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
func (s *fakeKDEStore) checkWritable(string) error { return s.writableErr }
func (s *fakeKDEStore) writeFileAtomic(path string, data []byte) error {
	s.writeCalls++
	if s.writeErr != nil {
		return s.writeErr
	}
	if s.failWriteAt > 0 && s.writeCalls == s.failWriteAt {
		return errors.New("simulated kioslaverc write failure")
	}
	return os.WriteFile(path, data, 0o600)
}

func TestKDEBackendLifecyclePolicyRollbackAndForeignEdits(t *testing.T) {
	const pacURL = "http://127.0.0.1:8500/proxy.pac"
	const secretPrev = "https://corp.internal/kde?token=KDE_SECRET_321"

	t.Run("missing_kioslaverc_create_and_clean_restore", func(t *testing.T) {
		store := newFakeKDEStore(t)
		notifies := 0
		b := &kdeBackend{store: store, notifyFn: func(bool) error { notifies++; return nil }}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendKDE: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if notifies != 1 {
			t.Fatalf("notifies = %d, want 1", notifies)
		}
		data, err := os.ReadFile(store.userPath)
		if err != nil {
			t.Fatalf("read kioslaverc: %v", err)
		}
		mode, url := parseKConfigProxy(data)
		if !mode.Present || mode.Value != "2" || !url.Present || url.Value != pacURL {
			t.Fatalf("unexpected enabled kioslaverc: mode=%+v url=%+v", mode, url)
		}

		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		if notifies != 2 {
			t.Fatalf("notifies = %d, want 2", notifies)
		}
		data, err = os.ReadFile(store.userPath)
		if err != nil {
			t.Fatalf("read kioslaverc after Disable: %v", err)
		}
		mode, url = parseKConfigProxy(data)
		if mode.Present || url.Present {
			t.Fatalf("expected keys removed on Disable, got mode=%+v url=%+v (raw=%q)", mode, url, string(data))
		}
		if strings.Contains(string(data), "[Proxy Settings]") {
			t.Fatalf("expected empty [Proxy Settings] pruned, got %q", string(data))
		}
	})

	t.Run("preserves_unrelated_sections_comments_and_keys", func(t *testing.T) {
		store := newFakeKDEStore(t)
		initial := "# KDE KIO config\n[General]\nPersistentProxyConnection=false\n\n[Proxy Settings]\nNoProxyFor=localhost\nProxyType=1\n"
		if err := os.WriteFile(store.userPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		b := &kdeBackend{store: store, notifyFn: func(bool) error { return nil }}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendKDE: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		after, err := os.ReadFile(store.userPath)
		if err != nil {
			t.Fatal(err)
		}
		text := string(after)
		for _, keep := range []string{"# KDE KIO config", "[General]", "PersistentProxyConnection=false", "NoProxyFor=localhost", "ProxyType=1"} {
			if !strings.Contains(text, keep) {
				t.Errorf("kioslaverc lost %q:\n%s", keep, text)
			}
		}
		if strings.Contains(text, "Proxy Config Script") {
			t.Errorf("Proxy Config Script should have been removed:\n%s", text)
		}
	})

	t.Run("partial_write_rollback_when_mode_write_fails", func(t *testing.T) {
		store := newFakeKDEStore(t)
		initial := "[Proxy Settings]\nProxyType=0\nProxy Config Script=" + secretPrev + "\n"
		if err := os.WriteFile(store.userPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		store.failWriteAt = 2 // 1st write sets URL, 2nd write sets ProxyType and fails
		b := &kdeBackend{store: store, notifyFn: func(bool) error { return nil }}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendKDE: b})

		err := c.Enable(pacURL)
		if err == nil {
			t.Fatal("expected Enable to fail on 2nd write")
		}
		if strings.Contains(err.Error(), secretPrev) {
			t.Fatalf("error leaked previous URL: %v", err)
		}
		if c.Active() {
			t.Fatal("controller should not be active after clean rollback")
		}
		after, _ := os.ReadFile(store.userPath)
		mode, url := parseKConfigProxy(after)
		if mode.Value != "0" || url.Value != secretPrev {
			t.Fatalf("partial KDE write not rolled back: mode=%+v url=%+v", mode, url)
		}
	})

	t.Run("foreign_edit_url_to_another_PAC_preserves_ProxyType_2", func(t *testing.T) {
		store := newFakeKDEStore(t)
		b := &kdeBackend{store: store, notifyFn: func(bool) error { return nil }}
		c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendKDE: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		const userPAC = "https://other-kde-pac.example/proxy.pac"
		edited := "[Proxy Settings]\nProxyType=2\nProxy Config Script=" + userPAC + "\n"
		if err := os.WriteFile(store.userPath, []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := c.Disable(); err != nil {
			t.Fatalf("Disable failed: %v", err)
		}
		after, _ := os.ReadFile(store.userPath)
		mode, url := parseKConfigProxy(after)
		if !mode.Present || mode.Value != "2" || !url.Present || url.Value != userPAC {
			t.Fatalf("user's new KDE PAC or ProxyType=2 clobbered: mode=%+v url=%+v", mode, url)
		}
	})

	t.Run("kiosk_immutability_and_modifiers_and_writability", func(t *testing.T) {
		kioskCases := []struct {
			name    string
			sysBody string
			usrBody string
			wErr    error
		}{
			{"sys_file_immutable", "[$i]\n[Proxy Settings]\nProxyType=1\n", "", nil},
			{"sys_group_immutable", "[Proxy Settings][$i]\nProxyType=1\n", "", nil},
			{"sys_key_mode_immutable", "[Proxy Settings]\nProxyType[$i]=1\n", "", nil},
			{"sys_key_url_immutable", "[Proxy Settings]\nProxy Config Script[$i]=https://corp/pac\n", "", nil},
			{"user_group_immutable", "", "[Proxy Settings][$i]\nProxyType=0\n", nil},
			{"user_group_expand", "", "[Proxy Settings][$e]\nProxyType=2\nProxy Config Script=$CORP_PAC\n", nil},
			{"user_group_delete", "", "[Proxy Settings][$d]\n", nil},
			{"user_unsupported_modifier", "", "[Proxy Settings]\nProxy Config Script[$e]=$CORP_PAC\n", nil},
			{"user_not_writable", "", "[Proxy Settings]\nProxyType=0\n", errors.New("permission denied")},
		}

		for _, tc := range kioskCases {
			t.Run(tc.name, func(t *testing.T) {
				store := newFakeKDEStore(t)
				store.writableErr = tc.wErr
				if tc.sysBody != "" {
					sysFile := filepath.Join(t.TempDir(), "kioslaverc")
					if err := os.WriteFile(sysFile, []byte(tc.sysBody), 0o600); err != nil {
						t.Fatal(err)
					}
					store.sysPaths = []string{sysFile}
				}
				if tc.usrBody != "" {
					if err := os.WriteFile(store.userPath, []byte(tc.usrBody), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				b := &kdeBackend{store: store, notifyFn: func(bool) error { return nil }}
				c := newTestController(t, t.TempDir(), "linux", b, map[backendID]backend{backendKDE: b})

				if err := c.Enable(pacURL); err == nil {
					t.Fatalf("expected %s to block Enable", tc.name)
				}
				if store.writeCalls != 0 {
					t.Fatal("blocked registration modified kioslaverc")
				}
				if c.Active() {
					t.Fatal("controller must not become active when blocked")
				}
			})
		}
	})

	t.Run("recover_tolerates_missing_session_bus_after_desktop_change", func(t *testing.T) {
		baseDir := t.TempDir()
		store := newFakeKDEStore(t)
		noBus := false
		b := &kdeBackend{
			store: store,
			notifyFn: func(bool) error {
				if noBus {
					return errNoSessionBus
				}
				return nil
			},
		}
		c1 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendKDE: b})
		if err := c1.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}
		// Simulate crash, then headless/different-desktop recovery with no D-Bus.
		_ = c1.fl.Release()
		c1.fl = nil
		c1.active = false
		noBus = true

		c2 := newTestController(t, baseDir, "linux", nil, map[backendID]backend{backendKDE: b})
		if err := c2.Recover(); err != nil {
			t.Fatalf("Recover on KDE without session bus should succeed, got: %v", err)
		}
		after, _ := os.ReadFile(store.userPath)
		mode, url := parseKConfigProxy(after)
		if mode.Present || url.Present {
			t.Fatalf("kioslaverc not restored during headless recovery: mode=%+v url=%+v", mode, url)
		}
	})

	t.Run("changed_kiosk_policy_before_restore_blocks_write_and_retains_journal", func(t *testing.T) {
		baseDir := t.TempDir()
		store := newFakeKDEStore(t)
		b := &kdeBackend{store: store, notifyFn: func(bool) error { return nil }}
		c := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendKDE: b})

		if err := c.Enable(pacURL); err != nil {
			t.Fatalf("Enable failed: %v", err)
		}

		// Admin adds system kiosk lock after Enable.
		sysFile := filepath.Join(t.TempDir(), "kioslaverc")
		if err := os.WriteFile(sysFile, []byte("[Proxy Settings][$i]\nProxyType=2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		store.sysPaths = []string{sysFile}

		if err := c.Disable(); err == nil {
			t.Fatal("expected Disable to respect newly applied KDE kiosk lock")
		}
		if !c.Active() {
			t.Fatal("Active() must remain true when kiosk policy blocks restore")
		}

		// Once lock is removed, retry succeeds.
		store.sysPaths = nil
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable retry after kiosk lock lifted failed: %v", err)
		}
		after, _ := os.ReadFile(store.userPath)
		mode, url := parseKConfigProxy(after)
		if mode.Present || url.Present {
			t.Fatalf("kioslaverc not restored on retry: mode=%+v url=%+v", mode, url)
		}
	})
}
