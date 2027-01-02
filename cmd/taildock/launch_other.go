//go:build !windows

package main

import (
	"context"
	"os/exec"
	"runtime"
	"time"
)

func explorerLaunch() bool { return false }
func hideOwnConsole()      {}
func startupError(error) {
	if runtime.GOOS == "linux" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "notify-send", "taildock", "Could not start the sign-in profile. Check your saved profile and listener ports.").Run()
	}
}
