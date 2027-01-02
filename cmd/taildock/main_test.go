package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/rvyyv-n/taildock/internal/lifecycle"
	"github.com/rvyyv-n/taildock/internal/lock"
)

func TestLaunchAgainstRunningOwner(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "profile.json")
	if err := os.WriteFile(file, []byte(`{"profiles":{"work":{"tcp":["2222=peer:22"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	owner, err := lock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	var opens atomic.Int32
	handoff, err := lifecycle.ServeHandoff(dir, func() error { opens.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer handoff.Close()
	args := []string{"-state-dir", dir, "-config", file, "-profile", "work"}
	for _, flags := range [][]string{{}, {"-no-tray"}, {"-desktop", "-at-sign-in"}, {"-peers", "-ui"}} {
		if err := run(append(args, flags...)); !errors.Is(err, lock.ErrAlreadyLocked) {
			t.Fatalf("%v: %v", flags, err)
		}
	}
	if opens.Load() != 0 {
		t.Fatal("unexpected browser launch")
	}
	for _, flag := range []string{"-desktop", "-ui"} {
		if err := run(append(args, flag)); err != nil {
			t.Fatal(err)
		}
	}
	if opens.Load() != 2 {
		t.Fatalf("owner received %d requests", opens.Load())
	}
}

func TestSignInRejectsRelativeState(t *testing.T) {
	file := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(file, []byte(`{"profiles":{"work":{"state-dir":"relative"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"-desktop", "-at-sign-in", "-config", file, "-profile", "work"})
	var invalid *flagError
	if !errors.As(err, &invalid) {
		t.Fatalf("expected startup validation failure, got %v", err)
	}
}
