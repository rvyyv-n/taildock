package node

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"runtime"
	"strings"
	"sync"
	"time"
)

// UserLogOptions configures tsnet Server.UserLogf handling.
type UserLogOptions struct {
	Verbose   bool
	Output    func(line string)
	OnAuthURL func(authURL string)
}

// NewUserLogf builds a thread-safe UserLogf callback for tsnet.Server that
// deduplicates tsnet's repeated 5-second interactive login URL spam (printing
// and optionally opening each distinct http(s) login URL once) and suppresses
// redundant startup lifecycle lines in non-verbose mode.
func NewUserLogf(opts UserLogOptions) func(format string, args ...any) {
	var (
		mu   sync.Mutex
		seen = make(map[string]bool)
	)
	output := opts.Output
	if output == nil {
		output = func(line string) { fmt.Println(line) }
	}

	return func(format string, args ...any) {
		msg := strings.TrimSpace(fmt.Sprintf(format, args...))
		if msg == "" {
			return
		}

		if authURL, ok := ExtractAuthURL(msg); ok {
			mu.Lock()
			if seen[authURL] {
				mu.Unlock()
				return
			}
			seen[authURL] = true
			mu.Unlock()

			output("To authenticate, visit: " + authURL)
			if opts.OnAuthURL != nil {
				opts.OnAuthURL(authURL)
			}
			return
		}

		if !opts.Verbose && isNoisyTSNetUserLog(msg) {
			return
		}
		output(msg)
	}
}

var authURLMarkers = []string{
	"To start this tsnet server, restart with TS_AUTHKEY set, or go to:",
	"To authenticate, visit:",
	"Log in at:",
}

// ExtractAuthURL extracts and validates an http(s) Tailscale interactive login
// URL from a tsnet UserLogf message.
func ExtractAuthURL(msg string) (string, bool) {
	for _, marker := range authURLMarkers {
		rest, ok := strings.CutPrefix(msg, marker)
		if !ok {
			continue
		}
		safeURL, err := ValidateBrowserURL(strings.TrimSpace(rest))
		if err != nil {
			return "", false
		}
		return safeURL, true
	}
	return "", false
}

func isNoisyTSNetUserLog(msg string) bool {
	return strings.HasPrefix(msg, "tsnet running state path ") ||
		strings.HasPrefix(msg, "tsnet starting with hostname ") ||
		(strings.HasPrefix(msg, "LocalBackend state is ") && strings.Contains(msg, "StartLoginInteractive")) ||
		strings.HasPrefix(msg, "AuthLoop: state is ")
}

// IsFlushDNSNoise reports whether line is one of the narrow harmless Windows
// ipconfig /flushdns log messages emitted via Go's default log package by
// tailscale.com/net/dns/flush_windows.go.
func IsFlushDNSNoise(line string) bool {
	msg := strings.TrimRight(line, "\r\n")
	msg = stripStdLogTimestamp(msg)
	if strings.HasPrefix(msg, "ran ipconfig /flushdns in ") {
		return true
	}
	if !strings.HasPrefix(msg, "error running ipconfig /flushdns after ") {
		return false
	}
	return strings.HasSuffix(msg, ": exit status 1") || strings.HasSuffix(msg, ": Access is denied.")
}

// stripStdLogTimestamp removes a standard Go log prefix of the form
// "YYYY/MM/DD HH:MM:SS " or "YYYY/MM/DD HH:MM:SS.ffffff " when present.
func stripStdLogTimestamp(s string) string {
	_, rest, ok := strings.Cut(s, " ")
	if !ok {
		return s
	}
	_, msg, ok := strings.Cut(rest, " ")
	if ok {
		if _, err := time.Parse("2006/01/02 15:04:05", s[:len(s)-len(msg)-1]); err == nil {
			return msg
		}
	}
	return s
}

type flushDNSFilterWriter struct {
	mu  sync.Mutex
	dst io.Writer
}

// NewFlushDNSFilter wraps dst and suppresses only the narrow Windows
// ipconfig /flushdns log lines emitted by tailscale.com/net/dns.
func NewFlushDNSFilter(dst io.Writer) io.Writer {
	if dst == nil {
		dst = io.Discard
	}
	return &flushDNSFilterWriter{dst: dst}
}

func (w *flushDNSFilterWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	processed := 0
	for line := range bytes.SplitAfterSeq(p, []byte{'\n'}) {
		if len(line) == 0 || IsFlushDNSNoise(string(line)) {
			processed += len(line)
			continue
		}
		n, err := w.dst.Write(line)
		processed += n
		if err != nil {
			return processed, err
		}
		if n < len(line) {
			return processed, io.ErrShortWrite
		}
	}
	return len(p), nil
}

// InstallStdLogFilter suppresses harmless Windows ipconfig /flushdns messages
// written to Go's default logger in non-verbose mode. It returns a restore
// function that resets the logger's output writer.
func InstallStdLogFilter(verbose bool) func() {
	return installStdLogFilter(verbose, runtime.GOOS, log.Default())
}

func installStdLogFilter(verbose bool, goos string, logger *log.Logger) func() {
	if verbose || goos != "windows" || logger == nil {
		return func() {}
	}
	prev := logger.Writer()
	logger.SetOutput(NewFlushDNSFilter(prev))
	return func() {
		logger.SetOutput(prev)
	}
}
