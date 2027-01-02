package manager

import (
	"fmt"
	"strings"

	"github.com/rvyyv-n/taildock/internal/pac"
)

// PACRegistration owns the current user's settings across all state directories.
type PACRegistration interface {
	Enable(pacURL string) error
	Disable() error
	Active() bool
}

type PACStatus struct {
	Enabled        bool   `json:"enabled"`
	RestorePending bool   `json:"restore_pending,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

func (m *Manager) pacStatusLocked() (*PACStatus, string) {
	if m.opts.PAC == nil || m.pacClosed {
		return nil, ""
	}
	if m.pacScript.Load() != nil {
		return &PACStatus{Enabled: true, RestorePending: m.pacRestorePending}, ""
	}
	for _, r := range m.rules {
		if r.cfg.Type != RuleProxy || r.inst == nil {
			continue
		}
		if r.cfg.ProxyUser != "" || r.cfg.ProxyPass != "" {
			return &PACStatus{Reason: "Automatic routing requires a proxy without authentication."}, ""
		}
		if !strings.HasPrefix(r.inst.boundAddr, "127.0.0.1:") {
			return &PACStatus{Reason: "Automatic routing requires a proxy on 127.0.0.1."}, ""
		}
		return &PACStatus{}, r.inst.boundAddr
	}
	return &PACStatus{Reason: "Start a proxy on 127.0.0.1 to use automatic routing."}, ""
}

// SetPAC holds the same lock as rule mutations so the selected port cannot
// be recycled between validating the listener and applying user settings.
func (m *Manager) SetPAC(enable bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pacClosed || m.shuttingDown {
		return ErrShuttingDown
	}
	if m.opts.PAC == nil {
		return fmt.Errorf("%w: automatic routing unavailable", ErrValidation)
	}
	if !enable {
		return m.disablePACLocked()
	}
	if _, err := m.requireReadyLocked(); err != nil {
		return err
	}
	state, addr := m.pacStatusLocked()
	if state.RestorePending {
		return fmt.Errorf("%w: turn off automatic routing to retry restoring the previous proxy settings", ErrConflict)
	}
	if state.Enabled {
		return nil
	}
	if state.Reason != "" {
		return fmt.Errorf("%w: %s", ErrConflict, state.Reason)
	}
	script, err := pac.Script(addr)
	if err != nil {
		return err
	}
	// An OS may fetch the script synchronously while applying the setting.
	m.pacScript.Store(&script)
	if err := m.opts.PAC.Enable("http://" + m.opts.UIListenAddr + "/proxy.pac"); err != nil {
		m.pacRestorePending = m.opts.PAC.Active()
		if !m.pacRestorePending {
			m.pacScript.Store(nil)
		}
		m.events.Record("error", "error", "", "Could not enable automatic routing: "+err.Error())
		return err
	}
	m.events.Record("info", "lifecycle", "", "Enabled automatic browser routing")
	return nil
}

func (m *Manager) disablePACLocked() error {
	if m.pacScript.Load() == nil {
		return nil
	}
	if err := m.opts.PAC.Disable(); err != nil {
		m.pacRestorePending = true
		m.events.Record("error", "error", "", "Could not restore proxy settings: "+err.Error())
		return err
	}
	m.pacRestorePending = false
	m.pacScript.Store(nil)
	m.events.Record("info", "lifecycle", "", "Disabled automatic browser routing")
	return nil
}

// EndPAC blocks new registrations before the dashboard or proxy starts draining.
func (m *Manager) EndPAC() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pacClosed = true
	return m.disablePACLocked()
}

func (m *Manager) PACScript() string {
	if script := m.pacScript.Load(); script != nil {
		return *script
	}
	return ""
}

func (m *Manager) mutableRuleLocked(id string) (*managedRule, error) {
	r := m.ruleByID[id]
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if r.cfg.Type == RuleProxy && m.pacScript.Load() != nil {
		return nil, fmt.Errorf("%w: turn off automatic routing before changing this proxy", ErrConflict)
	}
	return r, nil
}
