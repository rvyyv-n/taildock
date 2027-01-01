package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// ErrAlreadyLocked is returned when another taildock instance already holds the state-dir lock.
var ErrAlreadyLocked = errors.New("state directory is already locked")

const lockFileName = "taildock.lock"

// FileLock holds an exclusive OS-level lock on a state directory's lockfile.
type FileLock struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	released bool
}

// Acquire creates dir if needed and acquires a non-blocking exclusive lock on
// <dir>/taildock.lock. It returns ErrAlreadyLocked if another process or handle
// already holds the lock.
func Acquire(dir string) (*FileLock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", dir, err)
	}

	lockPath := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lockfile %s: %w", lockPath, err)
	}

	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrAlreadyLocked) {
			return nil, fmt.Errorf("%w: another taildock instance is already using state directory %s", ErrAlreadyLocked, dir)
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}

	// Best-effort diagnostic PID record while holding the exclusive lock.
	if err := f.Truncate(0); err == nil {
		if _, err := f.Seek(0, 0); err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
		}
	}

	return &FileLock{
		file: f,
		path: lockPath,
	}, nil
}

// Path returns the full path to the lockfile.
func (l *FileLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release unlocks and closes the lockfile. Calling Release more than once is a no-op.
func (l *FileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.file == nil {
		return nil
	}
	l.released = true
	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
