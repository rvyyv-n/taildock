//go:build !windows && !linux

package pac

import (
	"fmt"
	"runtime"
)

func platformDefaultBackend() (backend, error) {
	return nil, fmt.Errorf("%w (%s)", ErrUnsupported, runtime.GOOS)
}

func platformBackendByID(id backendID) (backend, error) {
	return nil, fmt.Errorf("%w: backend %q is not available on %s", ErrUnsupported, id, runtime.GOOS)
}
