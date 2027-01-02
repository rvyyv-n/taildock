//go:build !windows

package tray

// Unix sessions use the process signal handler.
func WatchSession(func()) (func(), error) { return func() {}, nil }
