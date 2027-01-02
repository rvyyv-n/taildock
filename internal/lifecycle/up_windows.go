//go:build windows

package lifecycle

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isTransientSyscallErrno(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) ||
		errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.WSAECONNABORTED) ||
		errors.Is(err, windows.WSAETIMEDOUT) ||
		errors.Is(err, windows.WSAENETUNREACH) ||
		errors.Is(err, windows.WSAEHOSTUNREACH) ||
		errors.Is(err, windows.WSAEHOSTDOWN) ||
		errors.Is(err, windows.WSAENETDOWN) ||
		errors.Is(err, windows.WSAEWOULDBLOCK) ||
		errors.Is(err, windows.WSATRY_AGAIN)
}
