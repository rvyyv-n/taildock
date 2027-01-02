package pac

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type fakeBackend struct {
	mu           sync.Mutex
	bid          backendID
	fields       map[string]fieldValue
	policyErr    error
	readErr      error
	applyErr     error
	applyStep2   error
	restoreErr   error
	notifyErr    error
	notifyRecErr error

	onApply      func(prev, intended map[string]fieldValue)
	applyCalls   int
	restoreCalls int
	notifyCalls  int
	policyCalls  int
	readCalls    int
}

func newFakeBackend(id backendID, initial map[string]fieldValue) *fakeBackend {
	cp := make(map[string]fieldValue, len(initial))
	for k, v := range initial {
		cp[k] = v
	}
	return &fakeBackend{bid: id, fields: cp}
}

func (f *fakeBackend) id() backendID { return f.bid }

func (f *fakeBackend) checkPolicy() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policyCalls++
	return f.policyErr
}

func (f *fakeBackend) read() (map[string]fieldValue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if f.readErr != nil {
		return nil, f.readErr
	}
	cp := make(map[string]fieldValue, len(f.fields))
	for k, v := range f.fields {
		cp[k] = v
	}
	return cp, nil
}

func (f *fakeBackend) intended(pacURL string) map[string]fieldValue {
	switch f.bid {
	case backendWindows:
		return map[string]fieldValue{
			fieldAutoConfigURL: {Present: true, Value: pacURL, Type: regSZ},
		}
	case backendKDE:
		return map[string]fieldValue{
			fieldMode: {Present: true, Value: "2"},
			fieldURL:  {Present: true, Value: pacURL},
		}
	default:
		return map[string]fieldValue{
			fieldMode: {Present: true, Value: "auto"},
			fieldURL:  {Present: true, Value: pacURL},
		}
	}
}

func (f *fakeBackend) apply(prev, intended map[string]fieldValue) error {
	f.mu.Lock()
	f.applyCalls++
	hook := f.onApply
	err1 := f.applyErr
	err2 := f.applyStep2
	f.mu.Unlock()

	if hook != nil {
		hook(prev, intended)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err1 != nil {
		return err1
	}
	if f.bid == backendWindows {
		f.fields[fieldAutoConfigURL] = intended[fieldAutoConfigURL]
		return nil
	}
	f.fields[fieldURL] = intended[fieldURL]
	if err2 != nil {
		return err2
	}
	f.fields[fieldMode] = intended[fieldMode]
	return nil
}

func (f *fakeBackend) restore(prev, intended map[string]fieldValue, _ bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restoreCalls++
	if f.restoreErr != nil {
		return false, f.restoreErr
	}
	if f.bid == backendWindows {
		cur := f.fields[fieldAutoConfigURL]
		want := intended[fieldAutoConfigURL]
		if !cur.Present || cur.Value != want.Value || cur.Type != want.Type {
			return false, nil
		}
		f.fields[fieldAutoConfigURL] = prev[fieldAutoConfigURL]
		return true, nil
	}
	return restoreTwoFieldPair(
		f.fields, prev, intended,
		nil,
		func(fv fieldValue) error { f.fields[fieldMode] = fv; return nil },
		func(fv fieldValue) error { f.fields[fieldURL] = fv; return nil },
	)
}

func (f *fakeBackend) notify(recovering bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifyCalls++
	if recovering && f.notifyRecErr != nil {
		return f.notifyRecErr
	}
	return f.notifyErr
}

func newTestController(t *testing.T, baseDir string, goos string, def backend, byID map[backendID]backend) *Controller {
	t.Helper()
	return &Controller{
		deps: controllerDeps{
			goos: goos,
			getenv: func(k string) string {
				if k == "LOCALAPPDATA" {
					return baseDir
				}
				return ""
			},
			userConfigDir: func() (string, error) { return baseDir, nil },
			defaultBackend: func() (backend, error) {
				if def == nil {
					return nil, errors.Join(ErrUnsupported)
				}
				return def, nil
			},
			backendByID: func(id backendID) (backend, error) {
				if b, ok := byID[id]; ok {
					return b, nil
				}
				return nil, ErrUnsupported
			},
		},
	}
}

func TestNewAndRecoverNoSideEffectsWhenClean(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "cfg")
	probeCount := 0
	c := &Controller{
		deps: controllerDeps{
			goos:          "linux",
			getenv:        func(string) string { return "" },
			userConfigDir: func() (string, error) { return baseDir, nil },
			defaultBackend: func() (backend, error) {
				probeCount++
				return nil, errors.New("should not probe")
			},
			backendByID: func(backendID) (backend, error) {
				probeCount++
				return nil, errors.New("should not probe")
			},
		},
	}

	if c.Active() {
		t.Fatal("new controller should not be active")
	}
	if err := c.Recover(); err != nil {
		t.Fatalf("Recover() with no journal failed: %v", err)
	}
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable() when inactive failed: %v", err)
	}
	if probeCount != 0 {
		t.Fatalf("expected 0 backend probes, got %d", probeCount)
	}
	if _, err := os.Stat(baseDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected config dir %s not to be created, stat err=%v", baseDir, err)
	}

	// Verify real New() constructor does not panic or do work.
	realCtrl := New()
	if realCtrl.Active() {
		t.Fatal("New().Active() should be false")
	}
}

func TestRecoverNoConfigDirIsNoOp(t *testing.T) {
	c := &Controller{
		deps: controllerDeps{
			goos:           "linux",
			getenv:         func(string) string { return "" },
			userConfigDir:  func() (string, error) { return "", errors.New("no HOME") },
			defaultBackend: func() (backend, error) { return nil, errors.New("must not probe") },
			backendByID:    func(backendID) (backend, error) { return nil, errors.New("must not probe") },
		},
	}
	if err := c.Recover(); err != nil {
		t.Fatalf("Recover() with unavailable userConfigDir failed: %v", err)
	}
}

func TestEnableJournalPublishedBeforeApplyAndPrivatePerms(t *testing.T) {
	baseDir := t.TempDir()
	pacDir := filepath.Join(baseDir, "taildock", "pac")
	journalPath := filepath.Join(pacDir, journalFileName)

	b := newFakeBackend(backendGNOME, map[string]fieldValue{
		fieldMode: {Present: true, Value: "none"},
		fieldURL:  {Present: true, Value: ""},
	})
	journalSeenInApply := false
	b.onApply = func(_, _ map[string]fieldValue) {
		fi, err := os.Stat(journalPath)
		if err != nil {
			t.Errorf("journal not durable before apply: %v", err)
			return
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("journal mode = %o, want 0600", fi.Mode().Perm())
		}
		journalSeenInApply = true
	}

	c := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})
	if err := c.Enable("http://127.0.0.1:8080/proxy.pac"); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}
	if !journalSeenInApply {
		t.Fatal("expected journal check during apply")
	}
	if !c.Active() {
		t.Fatal("expected Active() == true")
	}
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
	if c.Active() {
		t.Fatal("expected Active() == false after Disable")
	}
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected journal removed after Disable, err=%v", err)
	}
	// Idempotent second Disable
	if err := c.Disable(); err != nil {
		t.Fatalf("second Disable failed: %v", err)
	}
}

func TestContentionAndActiveOwnerProtection(t *testing.T) {
	baseDir := t.TempDir()
	b := newFakeBackend(backendGNOME, map[string]fieldValue{
		fieldMode: {Present: true, Value: "none"},
		fieldURL:  {Present: true, Value: ""},
	})
	c1 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})
	c2 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})

	const url1 = "http://127.0.0.1:8081/proxy.pac"
	const url2 = "http://127.0.0.1:8082/proxy.pac"

	if err := c1.Enable(url1); err != nil {
		t.Fatalf("c1.Enable failed: %v", err)
	}
	defer c1.Disable()

	// Second controller calling Recover must NOT interfere with active owner.
	if err := c2.Recover(); err != nil {
		t.Fatalf("c2.Recover failed while c1 active: %v", err)
	}
	if b.restoreCalls != 0 {
		t.Fatalf("c2.Recover interfered with active owner (restoreCalls=%d)", b.restoreCalls)
	}

	// Self Recover while active must also be a no-op.
	if err := c1.Recover(); err != nil {
		t.Fatalf("c1.Recover while active failed: %v", err)
	}
	if b.restoreCalls != 0 {
		t.Fatalf("c1.Recover interfered with self (restoreCalls=%d)", b.restoreCalls)
	}

	// Second controller Enable must fail due to per-user lock contention.
	if err := c2.Enable(url2); err == nil {
		t.Fatal("c2.Enable succeeded despite active lock holder")
	}
	if c2.Active() {
		t.Fatal("c2 must not be active after lock contention")
	}
	if b.fields[fieldURL].Value != url1 {
		t.Fatalf("active URL clobbered: got %q, want %q", b.fields[fieldURL].Value, url1)
	}

	// Re-enabling on already-active c1 must fail cleanly.
	if err := c1.Enable(url1); err == nil {
		t.Fatal("c1.Enable when already active should fail")
	}
}

func TestApplyAndRollbackBothFailRetainsOwnershipForDisableRetry(t *testing.T) {
	baseDir := t.TempDir()
	journalPath := filepath.Join(baseDir, "taildock", "pac", journalFileName)

	b := newFakeBackend(backendGNOME, map[string]fieldValue{
		fieldMode: {Present: true, Value: "none"},
		fieldURL:  {Present: true, Value: ""},
	})
	b.applyStep2 = errors.New("mode write failed")
	b.restoreErr = errors.New("rollback write failed")

	c1 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})
	c2 := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})

	const url = "http://127.0.0.1:8090/proxy.pac"
	if err := c1.Enable(url); err == nil {
		t.Fatal("expected Enable to fail when apply and rollback both fail")
	}

	// Must retain active ownership, per-user lock, and journal for Disable retry.
	if !c1.Active() {
		t.Fatal("expected c1.Active() == true when rollback failed")
	}
	if _, err := os.Stat(journalPath); err != nil {
		t.Fatalf("expected journal retained on rollback failure: %v", err)
	}
	if b.fields[fieldURL].Value != url {
		t.Fatalf("expected partially written URL %q to remain pending cleanup, got %q", url, b.fields[fieldURL].Value)
	}
	if err := c2.Enable("http://127.0.0.1:8091/proxy.pac"); err == nil {
		t.Fatal("expected c2.Enable to fail while c1 retains lock after failed rollback")
	}

	// Retry Disable once backend recovers.
	b.restoreErr = nil
	if err := c1.Disable(); err != nil {
		t.Fatalf("Disable retry after failed rollback failed: %v", err)
	}
	if c1.Active() {
		t.Fatal("expected c1.Active() == false after successful Disable retry")
	}
	if b.fields[fieldURL].Value != "" || b.fields[fieldMode].Value != "none" {
		t.Fatalf("unexpected restored state: %+v", b.fields)
	}
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected journal removed after Disable retry, err=%v", err)
	}
}

func TestDisableFailureRetainsJournalAndRetrySucceeds(t *testing.T) {
	baseDir := t.TempDir()
	journalPath := filepath.Join(baseDir, "taildock", "pac", journalFileName)

	b := newFakeBackend(backendWindows, map[string]fieldValue{
		fieldAutoConfigURL: {Present: true, Value: "https://corp.example/pac", Type: regSZ},
	})
	c := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})

	if err := c.Enable("http://127.0.0.1:8100/proxy.pac"); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}

	b.restoreErr = errors.New("registry write failed")
	if err := c.Disable(); err == nil {
		t.Fatal("expected Disable to fail")
	}
	if !c.Active() {
		t.Fatal("Active() must remain true while Disable has not succeeded")
	}
	if _, err := os.Stat(journalPath); err != nil {
		t.Fatalf("journal must be retained on Disable failure: %v", err)
	}

	b.restoreErr = nil
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable retry failed: %v", err)
	}
	if c.Active() {
		t.Fatal("Active() must be false after Disable succeeds")
	}
	if b.fields[fieldAutoConfigURL].Value != "https://corp.example/pac" {
		t.Fatalf("prior setting not restored: %+v", b.fields[fieldAutoConfigURL])
	}
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal should be removed after Disable succeeds, err=%v", err)
	}
}

func TestRecoverNotifyFailureRetryNotifiesAgainAcrossRestart(t *testing.T) {
	baseDir := t.TempDir()
	journalPath := filepath.Join(baseDir, "taildock", "pac", journalFileName)

	b := newFakeBackend(backendWindows, map[string]fieldValue{
		fieldAutoConfigURL: {Present: false},
	})
	c1 := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c1.Enable("http://127.0.0.1:8110/proxy.pac"); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}
	// Simulate process crash: release OS lock without calling Disable.
	_ = c1.fl.Release()
	c1.fl = nil
	c1.active = false

	// First recovery restores fields, then OS notify fails.
	b.notifyCalls = 0
	b.notifyRecErr = errors.New("wininet busy")
	c2 := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c2.Recover(); err == nil {
		t.Fatal("expected first Recover to fail on notify error")
	}
	if b.fields[fieldAutoConfigURL].Present {
		t.Fatal("expected field to have been restored on first Recover attempt")
	}
	if b.notifyCalls != 1 {
		t.Fatalf("expected 1 notify call on first Recover, got %d", b.notifyCalls)
	}
	if _, err := os.Stat(journalPath); err != nil {
		t.Fatalf("expected journal retained when Recover notify fails: %v", err)
	}

	// Second recovery on a brand-new Controller (simulating another restart):
	// fields are already restored, yet Recover MUST notify again before clearing journal.
	b.notifyRecErr = nil
	c3 := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c3.Recover(); err != nil {
		t.Fatalf("second Recover retry failed: %v", err)
	}
	if b.notifyCalls != 2 {
		t.Fatalf("expected second Recover to notify again (total 2 calls), got %d", b.notifyCalls)
	}
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected journal removed after Recover notify retry succeeded, err=%v", err)
	}
}

func TestDisableNotifyFailurePersistsAndRetriesCleanly(t *testing.T) {
	baseDir := t.TempDir()
	b := newFakeBackend(backendWindows, map[string]fieldValue{
		fieldAutoConfigURL: {Present: false},
	})
	c := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c.Enable("http://127.0.0.1:8115/proxy.pac"); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}

	b.notifyCalls = 0
	b.notifyErr = errors.New("notify transient failure")
	if err := c.Disable(); err == nil {
		t.Fatal("expected Disable to fail when notify fails")
	}
	if !c.Active() {
		t.Fatal("Active() should remain true after Disable notify failure")
	}
	if b.notifyCalls != 1 {
		t.Fatalf("notifyCalls = %d, want 1", b.notifyCalls)
	}

	// Retry Disable: field already restored, must still notify again.
	b.notifyErr = nil
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable retry failed: %v", err)
	}
	if c.Active() {
		t.Fatal("Active() should be false after Disable retry succeeded")
	}
	if b.notifyCalls != 2 {
		t.Fatalf("notifyCalls = %d, want 2", b.notifyCalls)
	}
}

func TestRecoverRetainsOriginalBackendAcrossDesktopChange(t *testing.T) {
	baseDir := t.TempDir()

	gnomeB := newFakeBackend(backendGNOME, map[string]fieldValue{
		fieldMode: {Present: true, Value: "none"},
		fieldURL:  {Present: true, Value: ""},
	})
	kdeB := newFakeBackend(backendKDE, map[string]fieldValue{
		fieldMode: {Present: false},
		fieldURL:  {Present: false},
	})

	// Enable on GNOME.
	c1 := newTestController(t, baseDir, "linux", gnomeB, map[backendID]backend{
		backendGNOME: gnomeB,
		backendKDE:   kdeB,
	})
	if err := c1.Enable("http://127.0.0.1:8120/proxy.pac"); err != nil {
		t.Fatalf("Enable on GNOME failed: %v", err)
	}
	// Simulate crash.
	_ = c1.fl.Release()
	c1.fl = nil
	c1.active = false

	// Launch on KDE (defaultBackend is now KDE, or even nil/headless).
	c2 := newTestController(t, baseDir, "linux", kdeB, map[backendID]backend{
		backendGNOME: gnomeB,
		backendKDE:   kdeB,
	})
	if err := c2.Recover(); err != nil {
		t.Fatalf("Recover after desktop switch to KDE failed: %v", err)
	}
	if gnomeB.restoreCalls != 1 {
		t.Fatalf("expected original GNOME backend to be restored once, got %d", gnomeB.restoreCalls)
	}
	if kdeB.restoreCalls != 0 {
		t.Fatalf("KDE backend must not be touched when recovering GNOME journal, got %d", kdeB.restoreCalls)
	}
	if gnomeB.fields[fieldMode].Value != "none" || gnomeB.fields[fieldURL].Value != "" {
		t.Fatalf("GNOME state not restored: %+v", gnomeB.fields)
	}
}

func TestEnableRecoversValidStaleJournalBeforeCapturingPrior(t *testing.T) {
	baseDir := t.TempDir()
	b := newFakeBackend(backendWindows, map[string]fieldValue{
		fieldAutoConfigURL: {Present: true, Value: "https://original.example/pac", Type: regSZ},
	})
	c1 := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c1.Enable("http://127.0.0.1:8130/proxy.pac"); err != nil {
		t.Fatalf("c1.Enable failed: %v", err)
	}
	// Simulate crash.
	_ = c1.fl.Release()
	c1.fl = nil
	c1.active = false

	// New controller enables directly without calling Recover first.
	c2 := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
	if err := c2.Enable("http://127.0.0.1:8131/proxy.pac"); err != nil {
		t.Fatalf("c2.Enable failed: %v", err)
	}
	if err := c2.Disable(); err != nil {
		t.Fatalf("c2.Disable failed: %v", err)
	}
	// Must restore the ORIGINAL user PAC, not c1's stale loopback PAC!
	if b.fields[fieldAutoConfigURL].Value != "https://original.example/pac" {
		t.Fatalf("restored value = %q, want original user PAC", b.fields[fieldAutoConfigURL].Value)
	}
}

func TestJournalIntegrityNeverOverwritesOrLeaks(t *testing.T) {
	const secret = "https://corp.internal/pac?token=SUPER_SECRET_CORRUPT_777"

	badPayloads := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"truncated", `{"version":1,"backend":"windows"`},
		{"unknown_field", `{"version":1,"backend":"windows","pac_url":"http://127.0.0.1:8080/proxy.pac","extra":"` + secret + `","previous":{"auto_config_url":{"present":false}},"intended":{"auto_config_url":{"present":true,"value":"http://127.0.0.1:8080/proxy.pac","type":1}}}`},
		{"trailing_garbage", `{"version":1,"backend":"windows","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{"auto_config_url":{"present":false}},"intended":{"auto_config_url":{"present":true,"value":"http://127.0.0.1:8080/proxy.pac","type":1}}} {}`},
		{"wrong_version", `{"version":2,"backend":"windows","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{"auto_config_url":{"present":false}},"intended":{"auto_config_url":{"present":true,"value":"http://127.0.0.1:8080/proxy.pac","type":1}}}`},
		{"unknown_backend", `{"version":1,"backend":"macos","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{},"intended":{}}`},
		{"invalid_pac_url", `{"version":1,"backend":"windows","pac_url":"https://evil.example/proxy.pac","previous":{"auto_config_url":{"present":false}},"intended":{"auto_config_url":{"present":true,"value":"https://evil.example/proxy.pac","type":1}}}`},
		{"mismatched_intended", `{"version":1,"backend":"windows","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{"auto_config_url":{"present":false}},"intended":{"auto_config_url":{"present":true,"value":"http://127.0.0.1:9090/proxy.pac","type":1}}}`},
		{"invalid_win_prev_type", `{"version":1,"backend":"windows","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{"auto_config_url":{"present":true,"value":"` + secret + `","type":4}},"intended":{"auto_config_url":{"present":true,"value":"http://127.0.0.1:8080/proxy.pac","type":1}}}`},
		{"missing_gnome_field", `{"version":1,"backend":"gnome","pac_url":"http://127.0.0.1:8080/proxy.pac","previous":{"mode":{"present":true,"value":"none"}},"intended":{"mode":{"present":true,"value":"auto"}}}`},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			baseDir := t.TempDir()
			pacDir := filepath.Join(baseDir, "taildock", "pac")
			if err := os.MkdirAll(pacDir, 0o700); err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(pacDir, journalFileName)
			if err := os.WriteFile(journalPath, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			b := newFakeBackend(backendWindows, map[string]fieldValue{
				fieldAutoConfigURL: {Present: false},
			})
			c := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})

			recErr := c.Recover()
			if recErr == nil {
				t.Fatalf("Recover() should fail on %s journal", tc.name)
			}
			if strings.Contains(recErr.Error(), secret) {
				t.Fatalf("Recover() error leaked secret: %v", recErr)
			}

			// File must remain intact and never be cleared or overwritten.
			after, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatalf("journal missing after failed Recover: %v", err)
			}
			if string(after) != tc.body {
				t.Fatalf("journal was modified after failed Recover")
			}

			// Enable must also refuse to adopt or overwrite the corrupt journal.
			enErr := c.Enable("http://127.0.0.1:8080/proxy.pac")
			if enErr == nil {
				t.Fatalf("Enable() should fail when unreadable journal exists (%s)", tc.name)
			}
			if strings.Contains(enErr.Error(), secret) {
				t.Fatalf("Enable() error leaked secret: %v", enErr)
			}
			afterEnable, err := os.ReadFile(journalPath)
			if err != nil || string(afterEnable) != tc.body {
				t.Fatalf("Enable() modified or deleted corrupt journal")
			}
		})
	}

	// Non-regular file (directory) at journal path must be rejected without removal.
	t.Run("directory_at_journal_path", func(t *testing.T) {
		baseDir := t.TempDir()
		journalPath := filepath.Join(baseDir, "taildock", "pac", journalFileName)
		if err := os.MkdirAll(journalPath, 0o700); err != nil {
			t.Fatal(err)
		}
		b := newFakeBackend(backendWindows, map[string]fieldValue{fieldAutoConfigURL: {Present: false}})
		c := newTestController(t, baseDir, "windows", b, map[backendID]backend{backendWindows: b})
		if err := c.Recover(); err == nil {
			t.Fatal("Recover should reject directory at journal path")
		}
		if fi, err := os.Lstat(journalPath); err != nil || !fi.IsDir() {
			t.Fatalf("directory at journal path should remain intact, err=%v", err)
		}
	})
}

func TestUnsupportedOSBehavior(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "darwin-cfg")
	c := newTestController(t, baseDir, "darwin", nil, nil)

	if err := c.Recover(); err != nil {
		t.Fatalf("Recover() with no journal on unsupported OS should return nil, got: %v", err)
	}
	if err := c.Disable(); err != nil {
		t.Fatalf("Disable() when inactive on unsupported OS should return nil, got: %v", err)
	}
	err := c.Enable("http://127.0.0.1:8080/proxy.pac")
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Enable() error = %v, want ErrUnsupported", err)
	}
	if _, statErr := os.Stat(baseDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unsupported OS Enable should not create state directory, err=%v", statErr)
	}

	// Stale journal on unsupported OS: Recover fails with ErrUnsupported and keeps journal.
	pacDir := filepath.Join(baseDir, "taildock", "pac")
	journalPath := filepath.Join(pacDir, journalFileName)
	rec := &journalRecord{
		Version: journalVersion,
		Backend: backendGNOME,
		PACURL:  "http://127.0.0.1:8080/proxy.pac",
		Previous: map[string]fieldValue{
			fieldMode: {Present: true, Value: "none"},
			fieldURL:  {Present: true, Value: ""},
		},
		Intended: map[string]fieldValue{
			fieldMode: {Present: true, Value: "auto"},
			fieldURL:  {Present: true, Value: "http://127.0.0.1:8080/proxy.pac"},
		},
	}
	if err := writeJournalAtomically(journalPath, rec); err != nil {
		t.Fatalf("writeJournalAtomically failed: %v", err)
	}
	recErr := c.Recover()
	if !errors.Is(recErr, ErrUnsupported) {
		t.Fatalf("Recover() with stale journal on unsupported OS = %v, want ErrUnsupported", recErr)
	}
	if _, statErr := os.Stat(journalPath); statErr != nil {
		t.Fatalf("stale journal must be retained when recovery fails on unsupported OS: %v", statErr)
	}
}

func TestControllerConcurrencySafety(t *testing.T) {
	baseDir := t.TempDir()
	b := newFakeBackend(backendGNOME, map[string]fieldValue{
		fieldMode: {Present: true, Value: "none"},
		fieldURL:  {Present: true, Value: ""},
	})
	c := newTestController(t, baseDir, "linux", b, map[backendID]backend{backendGNOME: b})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = c.Enable("http://127.0.0.1:8200/proxy.pac")
				_ = c.Active()
				_ = c.Recover()
				_ = c.Disable()
			}
		}(i)
	}
	wg.Wait()

	if err := c.Disable(); err != nil {
		t.Fatalf("final Disable failed: %v", err)
	}
	if c.Active() {
		t.Fatal("controller should be inactive after final Disable")
	}
}

func TestRejectUnrestorableDesktopBackups(t *testing.T) {
	const url = "http://127.0.0.1:8070/proxy.pac"
	for _, tc := range []struct {
		backend   backendID
		mode, url fieldValue
	}{
		{backendKDE, fieldValue{Present: true, Value: "1\nOther=setting"}, fieldValue{}},
		{backendKDE, fieldValue{}, fieldValue{Present: true, Value: "x\r\n[Other]"}},
		{backendGNOME, fieldValue{}, fieldValue{Present: true}},
		{backendGNOME, fieldValue{Present: true, Value: "invalid"}, fieldValue{Present: true}},
		{backendGNOME, fieldValue{Present: true, Value: "auto"}, fieldValue{}},
	} {
		rec := journalRecord{
			Version: journalVersion, Backend: tc.backend, PACURL: url,
			Previous: map[string]fieldValue{fieldMode: tc.mode, fieldURL: tc.url},
			Intended: newFakeBackend(tc.backend, nil).intended(url),
		}
		if !errors.Is(validateJournal(&rec), errJournalCorrupt) {
			t.Errorf("accepted invalid %s backup %#v", tc.backend, rec.Previous)
		}
	}
}

func TestCrashBetweenRestoreAndNotification(t *testing.T) {
	dir := t.TempDir()
	b := newFakeBackend(backendWindows, map[string]fieldValue{fieldAutoConfigURL: {}})
	backends := map[backendID]backend{backendWindows: b}
	c := newTestController(t, dir, "windows", b, backends)
	if err := c.Enable("http://127.0.0.1:8090/proxy.pac"); err != nil {
		t.Fatal(err)
	}
	// Simulate a killed process immediately after restoring the registry.
	b.fields[fieldAutoConfigURL] = fieldValue{}
	if err := c.fl.Release(); err != nil {
		t.Fatal(err)
	}
	b.notifyCalls = 0
	if err := newTestController(t, dir, "windows", b, backends).Recover(); err != nil {
		t.Fatal(err)
	}
	if b.notifyCalls != 1 {
		t.Fatal("restored registry values were never announced to WinINet")
	}
}
