package lifecycle

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"tailscale.com/ipn/ipnstate"
)

const (
	defaultUpInitialBackoff = 500 * time.Millisecond
	defaultUpMaxBackoff     = 30 * time.Second
)

// Up brings up a tsnet server for desktop startup, retrying only transient
// startup/network failures with capped exponential, context-cancellable
// backoff while keeping the same single node instance. Permanent errors
// (cached tsnet Start failures, policy stops, tailnet mismatches, closed
// servers, and caller cancellation) return immediately.
func Up(ctx context.Context, srv interface {
	Up(context.Context) (*ipnstate.Status, error)
}) (*ipnstate.Status, error) {
	return upWithBackoff(ctx, srv, defaultUpInitialBackoff, defaultUpMaxBackoff, nil)
}

func upWithBackoff(
	ctx context.Context,
	srv interface {
		Up(context.Context) (*ipnstate.Status, error)
	},
	initialBackoff, maxBackoff time.Duration,
	onRetry func(attempt int, delay time.Duration, err error),
) (*ipnstate.Status, error) {
	if srv == nil {
		return nil, errors.New("lifecycle.Up: server is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if initialBackoff <= 0 {
		initialBackoff = defaultUpInitialBackoff
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}

	delay := initialBackoff
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		status, err := srv.Up(ctx)
		if err == nil {
			return status, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, err
			}
			return nil, ctxErr
		}
		if !isTransientUpError(err) {
			return nil, err
		}

		if onRetry != nil {
			onRetry(attempt, delay, err)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		delay = min(2*delay, maxBackoff)
	}
}

// isTransientUpError classifies errors returned by tsnet.Server.Up (or a test
// double) into transient failures worth retrying vs permanent failures that
// must fail fast.
func isTransientUpError(err error) bool {
	if err == nil {
		return false
	}

	// Permanent / non-retryable failures checked first.
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrInvalid) {
		return false
	}

	msg := err.Error()
	// tsnet.Server.Start runs under sync.Once and permanently caches s.initErr
	// wrapped as "tsnet: %w", which Up wraps as "tsnet.Up: %w".
	if strings.Contains(msg, "tsnet.Up: tsnet:") ||
		strings.Contains(msg, "requires logging to be enabled") ||
		strings.Contains(msg, "node is in tailnet") ||
		strings.Contains(msg, "control server did not report a tailnet ID") ||
		strings.Contains(msg, "unsupported configuration:") ||
		strings.Contains(msg, "use of closed network connection") {
		return false
	}

	// Known transient tsnet.Up / ipnlocal / controlclient errors.
	if strings.Contains(msg, "tsnet.Up: running, but no ip") ||
		strings.Contains(msg, "IPN bus consumer fell behind") ||
		strings.Contains(msg, "node registration rate limited") {
		return true
	}

	// Transient I/O, watcher drop, or internal timeout (caller ctx is still live).
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	var tempErr interface{ Temporary() bool }
	if errors.As(err, &tempErr) && tempErr.Temporary() {
		return true
	}

	return isTransientSyscallErrno(err)
}
