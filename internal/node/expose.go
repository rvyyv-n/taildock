package node

import (
	"errors"
	"fmt"
	"net"

	"tailscale.com/feature/buildfeatures"
	"tailscale.com/tsnet"
)

// TailnetListener abstracts tsnet.Server's tailnet-only Listen and ListenTLS
// methods for reverse sharing (-expose / -expose-tls) and testing.
type TailnetListener interface {
	Listen(network, addr string) (net.Listener, error)
	ListenTLS(network, addr string) (net.Listener, error)
}

var _ TailnetListener = (*tsnet.Server)(nil)

// ExposeListenSpec describes a single tailnet listener to open for reverse sharing.
type ExposeListenSpec struct {
	ListenAddr string
	TLS        bool
}

// BindExposeListeners opens tailnet-only listeners for every spec in order.
// If any listener fails to open (or TLS is requested in a build without ACME
// support), every listener already opened by this call is closed before
// returning the error so partial startup never leaks listeners.
func BindExposeListeners(specs []ExposeListenSpec, tl TailnetListener) ([]net.Listener, error) {
	return bindExposeListeners(specs, tl, buildfeatures.HasACME)
}

func bindExposeListeners(specs []ExposeListenSpec, tl TailnetListener, hasACME bool) ([]net.Listener, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if tl == nil {
		return nil, errors.New("tailnet listener is nil")
	}

	listeners := make([]net.Listener, 0, len(specs))
	closeOpened := func() {
		for _, ln := range listeners {
			if ln != nil {
				_ = ln.Close()
			}
		}
	}

	for _, spec := range specs {
		var (
			ln  net.Listener
			err error
		)
		if spec.TLS {
			if !hasACME {
				closeOpened()
				return nil, fmt.Errorf("expose-tls %s: TLS expose requires ACME support (binary built with ts_omit_acme)", spec.ListenAddr)
			}
			ln, err = tl.ListenTLS("tcp", spec.ListenAddr)
			if err != nil {
				closeOpened()
				return nil, fmt.Errorf("expose-tls %s: %w", spec.ListenAddr, err)
			}
		} else {
			ln, err = tl.Listen("tcp", spec.ListenAddr)
			if err != nil {
				closeOpened()
				return nil, fmt.Errorf("expose %s: %w", spec.ListenAddr, err)
			}
		}
		listeners = append(listeners, ln)
	}

	return listeners, nil
}
