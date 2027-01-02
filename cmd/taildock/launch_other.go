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
func desktopError(summary string, _ error) {
	if runtime.GOOS == "linux" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "notify-send", "taildock", summary+" Check the session log for details.").Run()
	}
}
