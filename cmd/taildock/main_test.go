package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rvyyv-n/taildock/internal/config"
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
		if err := run(append(args, flags...), nil); !errors.Is(err, lock.ErrAlreadyLocked) {
			t.Fatalf("%v: %v", flags, err)
		}
	}
	if opens.Load() != 0 {
		t.Fatal("unexpected browser launch")
	}
	for _, flag := range []string{"-desktop", "-ui"} {
		if err := run(append(args, flag), nil); err != nil {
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
	err := run([]string{"-desktop", "-at-sign-in", "-config", file, "-profile", "work"}, nil)
	var invalid *flagError
	if !errors.As(err, &invalid) {
		t.Fatalf("expected startup validation failure, got %v", err)
	}
}

func TestProxyEnv(t *testing.T) {
	var output strings.Builder
	for _, c := range []config.Config{{ProxyAddr: "0.0.0.0:8080"}, {ProxyAddr: "127.0.0.1:0"}, {ProxyAddr: "127.0.0.1:8080", ProxyPass: "secret"}, {ProxyAddr: "127.0.0.1:8080\nOTHER=x"}} {
		if err := printProxyEnv(&output, &c); err == nil || output.Len() != 0 {
			t.Fatalf("invalid proxy accepted: %q", output.String())
		}
	}
	cfg, err := config.ParseFlags([]string{"-config", "", "-proxy-env", "-proxy", "1055"}, nil)
	if err != nil || !cfg.ProxyEnv {
		t.Fatal("missing env mode", err)
	}
	if err := printProxyEnv(&output, cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "HTTP_PROXY=http://127.0.0.1:1055 ") || !strings.Contains(output.String(), "NO_PROXY=localhost,127.0.0.1,::1 ") {
		t.Fatal(output.String())
	}
}
