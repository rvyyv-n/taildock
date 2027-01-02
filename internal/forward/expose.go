package forward

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/rvyyv-n/taildock/internal/node"
)

// ExposeOptions configures a tailnet-to-local reverse TCP/TLS forwarder.
type ExposeOptions struct {
	ListenAddr       string
	TargetAddr       string
	HandshakeTimeout time.Duration
	Logf             func(format string, args ...any)
}

// ServeExpose always dials the local service through the host network.
func ServeExpose(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, opts ExposeOptions) {
	ServeTCP(ctx, wg, ln, TCPOptions{
		ListenAddr: opts.ListenAddr, TargetAddr: opts.TargetAddr,
		Dialer:           node.DialFunc((&net.Dialer{}).DialContext),
		HandshakeTimeout: opts.HandshakeTimeout, Logf: opts.Logf,
	})
}
