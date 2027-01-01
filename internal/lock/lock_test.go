package lock

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireContentionAndRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")

	first, err := Acquire(dir)
	if err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}
	defer first.Release()

	if first.Path() != filepath.Join(dir, lockFileName) {
		t.Errorf("Path() = %q, want %q", first.Path(), filepath.Join(dir, lockFileName))
	}

	// Second acquire against the same state directory must fail cleanly with ErrAlreadyLocked.
	second, err := Acquire(dir)
	if err == nil {
		_ = second.Release()
		t.Fatalf("second Acquire succeeded while first lock was held")
	}
	if !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("second Acquire error = %v, want ErrAlreadyLocked", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("error message %q should mention state dir %q", err.Error(), dir)
	}

	// Releasing the first lock must be idempotent and allow a new acquire.
	if err := first.Release(); err != nil {
		t.Fatalf("first Release failed: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("second Release (idempotent) failed: %v", err)
	}

	third, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after Release failed: %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatalf("third Release failed: %v", err)
	}
}
