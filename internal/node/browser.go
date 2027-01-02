package node

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ValidateBrowserURL ensures rawURL is a clean http:// or https:// URL safe to
// pass to a platform browser launcher without control characters or alternative
// URI schemes.
func ValidateBrowserURL(rawURL string) (string, error) {
	if rawURL == "" {
		return "", errors.New("browser URL is empty")
	}
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c == 0x7f {
			return "", errors.New("browser URL must not contain whitespace or control characters")
		}
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid browser URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("unsupported browser URL scheme %q (expected http or https)", u.Scheme)
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", errors.New("invalid browser URL: missing host")
	}
	return rawURL, nil
}

// OpenBrowser validates rawURL as an http(s) URL and launches it in the user's
// default browser without invoking a command shell.
func OpenBrowser(rawURL string) error {
	safeURL, err := ValidateBrowserURL(rawURL)
	if err != nil {
		return err
	}
	return openBrowserPlatform(safeURL)
}

// browserCommandForOS returns the direct executable and argv for launching a
// validated URL on Unix-like platforms without shell interpolation.
func browserCommandForOS(goos, safeURL string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "open", []string{safeURL}, nil
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly":
		return "xdg-open", []string{safeURL}, nil
	default:
		return "", nil, fmt.Errorf("automatic browser launch is not supported on %s", goos)
	}
}
