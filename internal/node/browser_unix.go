//go:build !windows

package node

import (
	"fmt"
	"os/exec"
	"runtime"
)

func openBrowserPlatform(safeURL string) error {
	name, args, err := browserCommandForOS(runtime.GOOS, safeURL)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
