package pac

import (
	"errors"
	"fmt"
)

const (
	regSZ       uint32 = 1
	regExpandSZ uint32 = 2

	winInternetSettingsKey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	winPoliciesInternetKey = `Software\Policies\Microsoft\Windows\CurrentVersion\Internet Settings`
	winPoliciesIEPanelKey  = `Software\Policies\Microsoft\Internet Explorer\Control Panel`
	winAutoConfigURLName   = "AutoConfigURL"
)

var errUnexpectedRegType = errors.New("unexpected registry value type")

type winRegRoot uint8

const (
	winHKCU winRegRoot = iota + 1
	winHKLM
)

func (r winRegRoot) String() string {
	switch r {
	case winHKCU:
		return "HKCU"
	case winHKLM:
		return "HKLM"
	default:
		return "unknown"
	}
}

type winRegStore interface {
	checkWritable(root winRegRoot, subkey string) error
	readDWORD(root winRegRoot, subkey, name string) (val uint64, present bool, err error)
	readString(root winRegRoot, subkey, name string) (val string, valType uint32, present bool, err error)
	writeString(root winRegRoot, subkey, name, val string, valType uint32) error
	deleteValue(root winRegRoot, subkey, name string) error
}

type windowsBackend struct {
	store    winRegStore
	notifyFn func() error
}

func (b *windowsBackend) id() backendID {
	return backendWindows
}

func (b *windowsBackend) intended(pacURL string) map[string]fieldValue {
	return map[string]fieldValue{
		fieldAutoConfigURL: {
			Present: true,
			Value:   pacURL,
			Type:    regSZ,
		},
	}
}

func (b *windowsBackend) checkPolicy() error {
	// Per-machine proxy enforcement (ProxySettingsPerUser == 0) or policy-set
	// AutoConfigURL blocks per-user HKCU PAC management.
	for _, root := range []winRegRoot{winHKLM, winHKCU} {
		val, present, err := b.store.readDWORD(root, winPoliciesInternetKey, "ProxySettingsPerUser")
		if err != nil {
			if errors.Is(err, errUnexpectedRegType) {
				return fmt.Errorf("Windows Group Policy (%s ProxySettingsPerUser) has an unsupported type; refusing to modify proxy settings", root)
			}
			return fmt.Errorf("check Windows proxy policy (%s ProxySettingsPerUser): %w", root, err)
		}
		if present && val == 0 {
			return fmt.Errorf("Windows Group Policy enforces per-machine proxy settings (%s ProxySettingsPerUser=0)", root)
		}

		_, _, urlPresent, err := b.store.readString(root, winPoliciesInternetKey, winAutoConfigURLName)
		if err != nil {
			if errors.Is(err, errUnexpectedRegType) {
				return fmt.Errorf("Windows Group Policy (%s AutoConfigURL) restricts automatic proxy configuration", root)
			}
			return fmt.Errorf("check Windows proxy policy (%s AutoConfigURL): %w", root, err)
		}
		if urlPresent {
			return fmt.Errorf("Windows Group Policy enforces %s (%s)", winAutoConfigURLName, root)
		}
	}

	// Internet Explorer / WinINet Control Panel GPO locks.
	ieLocks := []struct {
		name   string
		reason string
	}{
		{name: "Autoconfig", reason: "disables changing automatic proxy configuration (Autoconfig)"},
		{name: "Proxy", reason: "disables changing proxy settings (Proxy)"},
		{name: "Connection Settings", reason: "disables changing connection settings (Connection Settings)"},
		{name: "Connwiz Admin Lock", reason: "locks connection configuration (Connwiz Admin Lock)"},
	}
	for _, root := range []winRegRoot{winHKLM, winHKCU} {
		for _, lock := range ieLocks {
			val, present, err := b.store.readDWORD(root, winPoliciesIEPanelKey, lock.name)
			if err != nil {
				if errors.Is(err, errUnexpectedRegType) {
					return fmt.Errorf("Windows Group Policy (%s %s) restricts proxy configuration", root, lock.name)
				}
				return fmt.Errorf("check Windows proxy policy (%s %s): %w", root, lock.name, err)
			}
			if present && val != 0 {
				return fmt.Errorf("Windows Group Policy %s (%s)", lock.reason, root)
			}
		}
	}

	if err := b.store.checkWritable(winHKCU, winInternetSettingsKey); err != nil {
		return fmt.Errorf("Windows per-user Internet Settings registry key is not writable: %w", err)
	}
	return nil
}

func (b *windowsBackend) read() (map[string]fieldValue, error) {
	val, valType, present, err := b.store.readString(winHKCU, winInternetSettingsKey, winAutoConfigURLName)
	if err != nil {
		if errors.Is(err, errUnexpectedRegType) {
			return nil, errors.New("existing Windows AutoConfigURL has an unsupported registry value type; refusing to overwrite")
		}
		return nil, fmt.Errorf("read Windows AutoConfigURL: %w", err)
	}
	if !present {
		return map[string]fieldValue{
			fieldAutoConfigURL: {Present: false},
		}, nil
	}
	if valType != regSZ && valType != regExpandSZ {
		return nil, errors.New("existing Windows AutoConfigURL has an unsupported registry value type; refusing to overwrite")
	}
	return map[string]fieldValue{
		fieldAutoConfigURL: {
			Present: true,
			Value:   val,
			Type:    valType,
		},
	}, nil
}

func (b *windowsBackend) apply(_, intended map[string]fieldValue) error {
	want := intended[fieldAutoConfigURL]
	if err := b.store.writeString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, want.Value, want.Type); err != nil {
		return fmt.Errorf("write Windows AutoConfigURL: %w", err)
	}
	return nil
}

func (b *windowsBackend) restore(prev, intended map[string]fieldValue, _ bool) (bool, error) {
	want := intended[fieldAutoConfigURL]
	prior := prev[fieldAutoConfigURL]

	curVal, curType, present, err := b.store.readString(winHKCU, winInternetSettingsKey, winAutoConfigURLName)
	if err != nil {
		if errors.Is(err, errUnexpectedRegType) {
			// A foreign edit changed the value type; do not clobber it.
			return false, nil
		}
		return false, fmt.Errorf("inspect Windows AutoConfigURL during restore: %w", err)
	}
	if !present || curVal != want.Value || curType != want.Type {
		// Setting was already removed or modified by the user; preserve it.
		return false, nil
	}

	// Respect policy or ACL changes introduced after enable before writing.
	if err := b.checkPolicy(); err != nil {
		return false, err
	}

	if !prior.Present {
		if err := b.store.deleteValue(winHKCU, winInternetSettingsKey, winAutoConfigURLName); err != nil {
			return false, fmt.Errorf("remove Windows AutoConfigURL: %w", err)
		}
		return true, nil
	}

	if prior.Type != regSZ && prior.Type != regExpandSZ {
		return false, errors.New("recorded previous Windows AutoConfigURL type is unsupported")
	}
	if err := b.store.writeString(winHKCU, winInternetSettingsKey, winAutoConfigURLName, prior.Value, prior.Type); err != nil {
		return false, fmt.Errorf("restore Windows AutoConfigURL: %w", err)
	}
	return true, nil
}

func (b *windowsBackend) notify(_ bool) error {
	if b.notifyFn == nil {
		return nil
	}
	if err := b.notifyFn(); err != nil {
		return fmt.Errorf("notify Windows WinINet proxy settings change: %w", err)
	}
	return nil
}
