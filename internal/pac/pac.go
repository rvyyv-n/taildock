package pac

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/rvyyv-n/taildock/internal/lock"
)

// ErrUnsupported indicates automatic proxy configuration is not supported on
// the current platform or desktop environment.
var ErrUnsupported = errors.New("automatic proxy configuration is not supported on this platform")

type backend interface {
	id() backendID
	checkPolicy() error
	read() (map[string]fieldValue, error)
	intended(pacURL string) map[string]fieldValue
	apply(prev, intended map[string]fieldValue) error
	restore(prev, intended map[string]fieldValue, recovering bool) (changed bool, err error)
	notify(recovering bool) error
}

type controllerDeps struct {
	goos           string
	getenv         func(string) string
	userConfigDir  func() (string, error)
	defaultBackend func() (backend, error)
	backendByID    func(backendID) (backend, error)
}

func defaultControllerDeps() controllerDeps {
	return controllerDeps{
		goos:           runtime.GOOS,
		getenv:         os.Getenv,
		userConfigDir:  os.UserConfigDir,
		defaultBackend: platformDefaultBackend,
		backendByID:    platformBackendByID,
	}
}

// Controller manages opt-in per-user PAC proxy configuration with a single
// per-user lock and crash-safe recovery journal. All methods are safe for
// concurrent use.
type Controller struct {
	mu            sync.Mutex
	active        bool
	journalPath   string
	notifyPending bool
	fl            *lock.FileLock
	tx            *journalRecord
	txBackend     backend
	deps          controllerDeps
}

// New constructs a Controller without performing filesystem writes, locking,
// or probing OS proxy settings.
func New() *Controller {
	return &Controller{
		deps: defaultControllerDeps(),
	}
}

// Active reports whether this controller currently owns active PAC settings.
func (c *Controller) Active() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

// Recover checks for a stale per-user PAC recovery journal left by a crashed
// or interrupted session and restores any settings still owned by that
// transaction. When no journal exists, Recover returns nil without writing to
// disk or probing OS settings. When another taildock instance holds the
// per-user PAC lock, Recover returns nil without interfering.
func (c *Controller) Recover() error {
	if c == nil {
		return errors.New("PAC controller is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active || c.fl != nil {
		return nil
	}

	dir, err := c.pacDir()
	if err != nil {
		// No user config directory available (e.g. minimal headless service):
		// no stale per-user journal can exist there.
		return nil
	}
	journalPath := filepath.Join(dir, journalFileName)

	// Fast read-only probe: avoid creating directories, lockfiles, or probing
	// OS proxy settings on launches with no stale journal.
	if _, err := os.Lstat(journalPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect PAC recovery journal: %w", err)
	}

	fl, err := lock.Acquire(dir)
	if err != nil {
		if errors.Is(err, lock.ErrAlreadyLocked) {
			return nil
		}
		return fmt.Errorf("acquire per-user PAC lock for recovery: %w", err)
	}
	defer fl.Release()

	return c.recoverLocked(journalPath)
}

func (c *Controller) recoverLocked(journalPath string) error {
	rec, err := readJournal(journalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	b, err := c.deps.backendByID(rec.Backend)
	if err != nil {
		return fmt.Errorf("load original PAC backend %q for recovery: %w", rec.Backend, err)
	}

	// A crash may fall between the settings write and the OS refresh.
	// Refresh even if the previous process already restored all values.
	if _, err := b.restore(rec.Previous, rec.Intended, true); err != nil {
		return fmt.Errorf("recover previous PAC settings: %w", err)
	}
	if err := b.notify(true); err != nil {
		return fmt.Errorf("notify OS after PAC recovery: %w", err)
	}
	return removeJournal(journalPath)
}

// Enable validates pacURL (must match exact http://127.0.0.1:<port>/proxy.pac),
// acquires the per-user PAC lock, checks OS policy and writability, durably
// publishes a private recovery journal before modifying OS settings, and
// applies the PAC configuration. Partial writes are rolled back automatically.
func (c *Controller) Enable(pacURL string) error {
	if c == nil {
		return errors.New("PAC controller is nil")
	}
	if err := validatePACURL(pacURL); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active {
		return errors.New("automatic proxy configuration is already active")
	}

	b, err := c.deps.defaultBackend()
	if err != nil {
		return err
	}

	dir, err := c.pacDir()
	if err != nil {
		return err
	}
	journalPath := filepath.Join(dir, journalFileName)

	fl, err := lock.Acquire(dir)
	if err != nil {
		if errors.Is(err, lock.ErrAlreadyLocked) {
			return errors.New("automatic proxy configuration is already managed by another taildock instance")
		}
		return fmt.Errorf("acquire per-user PAC lock: %w", err)
	}
	releaseOnErr := true
	defer func() {
		if releaseOnErr {
			_ = fl.Release()
		}
	}()

	// If a stale journal already exists, recover it before capturing current OS
	// settings so we never record a stale taildock PAC URL as the user's prior
	// setting, and never overwrite an unreadable journal.
	if _, statErr := os.Lstat(journalPath); statErr == nil {
		if err := c.recoverLocked(journalPath); err != nil {
			return fmt.Errorf("recover existing PAC journal before enabling: %w", err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("inspect existing PAC journal: %w", statErr)
	}

	if err := b.checkPolicy(); err != nil {
		return err
	}

	prev, err := b.read()
	if err != nil {
		return err
	}
	intended := b.intended(pacURL)

	rec := &journalRecord{
		Version:  journalVersion,
		Backend:  b.id(),
		PACURL:   pacURL,
		Previous: prev,
		Intended: intended,
	}

	if err := writeJournalAtomically(journalPath, rec); err != nil {
		return err
	}

	// From here on, even a partial application must retain ownership until
	// cleanup succeeds. Rollback uses the same path as an explicit disable.
	c.active, c.fl, c.tx, c.txBackend, c.journalPath = true, fl, rec, b, journalPath
	releaseOnErr = false
	applyErr := b.apply(prev, intended)
	if applyErr == nil {
		applyErr = b.notify(false)
		c.notifyPending = applyErr != nil
	}
	if applyErr != nil {
		if err := c.disableLocked(); err != nil {
			return fmt.Errorf("enable PAC failed (%w) and rollback failed (%v), retry restoration", applyErr, err)
		}
	}
	return applyErr
}

// Disable restores OS proxy settings that are still owned by this session's
// PAC transaction and clears the recovery journal. Disable is idempotent when
// PAC is not active. If restoration fails, the journal and lock are retained
// so a retry or next launch recovery can finish restoring settings.
func (c *Controller) Disable() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.disableLocked()
}

func (c *Controller) disableLocked() error {
	if !c.active {
		return nil
	}

	changed, err := c.txBackend.restore(c.tx.Previous, c.tx.Intended, false)
	c.notifyPending = c.notifyPending || changed
	if err != nil {
		return fmt.Errorf("restore previous PAC settings: %w", err)
	}
	if c.notifyPending {
		if err := c.txBackend.notify(false); err != nil {
			return fmt.Errorf("notify OS after disabling PAC: %w", err)
		}
		c.notifyPending = false
	}
	if err := removeJournal(c.journalPath); err != nil {
		return err
	}
	_ = c.fl.Release()
	c.active, c.fl, c.tx, c.txBackend, c.journalPath = false, nil, nil, nil, ""
	return nil
}

func (c *Controller) pacDir() (string, error) {
	return resolvePACDir(c.deps.goos, c.deps.getenv, c.deps.userConfigDir)
}

func resolvePACDir(goos string, getenv func(string) string, userConfigDir func() (string, error)) (string, error) {
	if goos == "windows" {
		if base := getenv("LOCALAPPDATA"); filepath.IsAbs(base) {
			return filepath.Join(base, "taildock", "pac"), nil
		}
	}
	base, err := userConfigDir()
	if err != nil || !filepath.IsAbs(base) {
		return "", errors.New("locate per-user config directory for PAC state: unavailable")
	}
	return filepath.Join(base, "taildock", "pac"), nil
}
