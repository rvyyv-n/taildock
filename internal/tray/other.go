//go:build !windows && !linux

package tray

import "errors"

func newDesktop(menu, func(item)) (desktop, error) {
	return nil, errors.New("no native tray on this platform")
}
