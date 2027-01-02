//go:build linux

package pac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

func platformDefaultBackend() (backend, error) {
	switch detectLinuxDesktop(os.Getenv) {
	case backendGNOME:
		return newOSGNOMEBackend(), nil
	case backendKDE:
		return newOSKDEBackend(), nil
	default:
		return nil, fmt.Errorf("%w: no supported Linux desktop proxy backend detected (requires GNOME or KDE)", ErrUnsupported)
	}
}

func platformBackendByID(id backendID) (backend, error) {
	switch id {
	case backendGNOME:
		return newOSGNOMEBackend(), nil
	case backendKDE:
		return newOSKDEBackend(), nil
	default:
		return nil, fmt.Errorf("%w: backend %q is not available on linux", ErrUnsupported, id)
	}
}

func newOSGNOMEBackend() backend {
	return &gnomeBackend{
		runner:       execCmdRunner{},
		checkStoreFn: checkGNOMESettingsStore,
	}
}

func checkGNOMESettingsStore() error {
	return checkGNOMESettingsStoreEnv(os.Getenv)
}

func checkGNOMESettingsStoreEnv(getenv func(string) string) error {
	switch strings.ToLower(strings.TrimSpace(getenv("GSETTINGS_BACKEND"))) {
	case "memory", "null":
		return errors.New("GNOME settings store is non-persistent")
	}
	if sessionBusAddress(getenv) == "" {
		return fmt.Errorf("GNOME settings store unavailable: %w", errNoSessionBus)
	}
	return nil
}

func newOSKDEBackend() backend {
	return &kdeBackend{
		store:    osKDEStore{},
		notifyFn: notifyKDEDBus,
	}
}

type execCmdRunner struct{}

func (execCmdRunner) lookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func (execCmdRunner) run(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	out, err := cmd.Output()
	if err != nil {
		// Return only the exit/exec error, never stderr or arguments that could
		// echo a user's previous proxy URL.
		return nil, err
	}
	return out, nil
}

type osKDEStore struct{}

func (osKDEStore) systemConfigPaths() []string {
	dirsEnv := os.Getenv("XDG_CONFIG_DIRS")
	var dirs []string
	if strings.TrimSpace(dirsEnv) == "" {
		dirs = []string{"/etc/xdg"}
	} else {
		for _, d := range filepath.SplitList(dirsEnv) {
			if filepath.IsAbs(d) {
				dirs = append(dirs, d)
			}
		}
	}
	paths := make([]string, 0, len(dirs))
	for _, d := range dirs {
		paths = append(paths, filepath.Join(d, "kioslaverc"))
	}
	return paths
}

func (osKDEStore) userConfigPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(base) {
		return "", errors.New("locate per-user config directory: unavailable")
	}
	return filepath.Join(base, "kioslaverc"), nil
}

func (osKDEStore) readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (osKDEStore) checkWritable(path string) error {
	dir := filepath.Dir(path)
	if fi, err := os.Lstat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return errors.New("kioslaverc is not a regular file")
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		_ = f.Close()
		return unix.Access(dir, unix.W_OK|unix.X_OK)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// File does not exist yet: walk up to nearest existing directory and verify
	// write/traverse permission so we fail before publishing a journal.
	cur := dir
	for {
		fi, err := os.Stat(cur)
		if err == nil {
			if !fi.IsDir() {
				return errors.New("config parent path is not a directory")
			}
			return unix.Access(cur, unix.W_OK|unix.X_OK)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return err
		}
		cur = parent
	}
}

func (osKDEStore) writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	perm := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		perm = fi.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dir, ".kioslaverc-taildock-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func sessionBusAddress(getenv func(string) string) string {
	if addr := strings.TrimSpace(getenv("DBUS_SESSION_BUS_ADDRESS")); addr != "" {
		return addr
	}
	if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); filepath.IsAbs(runtimeDir) {
		sock := filepath.Join(runtimeDir, "bus")
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return "unix:path=" + sock
		}
	}
	return ""
}

func notifyKDEDBus(_ bool) error {
	addr := sessionBusAddress(os.Getenv)
	if addr == "" {
		return errNoSessionBus
	}
	conn, err := dbus.Connect(addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := conn.Emit("/KIO/Scheduler", "org.kde.KIO.Scheduler.reparseSlaveConfiguration", ""); err != nil {
		return err
	}
	changes := map[string][][]byte{
		kdeProxyGroup: {[]byte(kdeKeyMode), []byte(kdeKeyURL)},
	}
	if err := conn.Emit("/kioslaverc", "org.kde.kconfig.notify.ConfigChanged", changes); err != nil {
		return err
	}
	return nil
}
