//go:build windows

package pac

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	internetOptionRefresh         = 37
	internetOptionSettingsChanged = 39
)

var (
	wininetDLL         = windows.NewLazySystemDLL("wininet.dll")
	procInternetSetOpt = wininetDLL.NewProc("InternetSetOptionW")
)

func platformDefaultBackend() (backend, error) {
	return &windowsBackend{
		store:    osWinRegStore{},
		notifyFn: notifyWinINet,
	}, nil
}

func platformBackendByID(id backendID) (backend, error) {
	if id != backendWindows {
		return nil, fmt.Errorf("%w: backend %q is not available on windows", ErrUnsupported, id)
	}
	return platformDefaultBackend()
}

type osWinRegStore struct{}

func (osWinRegStore) rootKey(root winRegRoot) (registry.Key, error) {
	switch root {
	case winHKCU:
		return registry.CURRENT_USER, nil
	case winHKLM:
		return registry.LOCAL_MACHINE, nil
	default:
		return 0, errors.New("unsupported registry root")
	}
}

func (s osWinRegStore) checkWritable(root winRegRoot, subkey string) error {
	rk, err := s.rootKey(root)
	if err != nil {
		return err
	}
	k, err := registry.OpenKey(rk, subkey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	return k.Close()
}

func (s osWinRegStore) readDWORD(root winRegRoot, subkey, name string) (uint64, bool, error) {
	rk, err := s.rootKey(root)
	if err != nil {
		return 0, false, err
	}
	k, err := registry.OpenKey(rk, subkey, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer k.Close()

	val, _, err := k.GetIntegerValue(name)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return 0, false, nil
		}
		if errors.Is(err, registry.ErrUnexpectedType) {
			return 0, true, errUnexpectedRegType
		}
		return 0, false, err
	}
	return val, true, nil
}

func (s osWinRegStore) readString(root winRegRoot, subkey, name string) (string, uint32, bool, error) {
	rk, err := s.rootKey(root)
	if err != nil {
		return "", 0, false, err
	}
	k, err := registry.OpenKey(rk, subkey, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", 0, false, nil
		}
		return "", 0, false, err
	}
	defer k.Close()

	val, valType, err := k.GetStringValue(name)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", 0, false, nil
		}
		if errors.Is(err, registry.ErrUnexpectedType) {
			return "", valType, true, errUnexpectedRegType
		}
		return "", 0, false, err
	}
	return val, valType, true, nil
}

func (s osWinRegStore) writeString(root winRegRoot, subkey, name, val string, valType uint32) error {
	rk, err := s.rootKey(root)
	if err != nil {
		return err
	}
	k, err := registry.OpenKey(rk, subkey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	switch valType {
	case regSZ:
		return k.SetStringValue(name, val)
	case regExpandSZ:
		return k.SetExpandStringValue(name, val)
	default:
		return errUnexpectedRegType
	}
}

func (s osWinRegStore) deleteValue(root winRegRoot, subkey, name string) error {
	rk, err := s.rootKey(root)
	if err != nil {
		return err
	}
	k, err := registry.OpenKey(rk, subkey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	err = k.DeleteValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}

func notifyWinINet() error {
	if err := wininetDLL.Load(); err != nil {
		return fmt.Errorf("load wininet.dll: %w", err)
	}
	if err := procInternetSetOpt.Find(); err != nil {
		return fmt.Errorf("find InternetSetOptionW: %w", err)
	}
	r1, _, e1 := procInternetSetOpt.Call(0, internetOptionSettingsChanged, 0, 0)
	if r1 == 0 {
		return winCallErr("InternetSetOptionW(SETTINGS_CHANGED)", e1)
	}
	r2, _, e2 := procInternetSetOpt.Call(0, internetOptionRefresh, 0, 0)
	if r2 == 0 {
		return winCallErr("InternetSetOptionW(REFRESH)", e2)
	}
	return nil
}

func winCallErr(op string, err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return fmt.Errorf("%s: %w", op, errno)
	}
	return fmt.Errorf("%s failed", op)
}
