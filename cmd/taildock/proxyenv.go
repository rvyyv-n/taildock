package main

import (
	"errors"
	"fmt"
	"io"
	"net/netip"

	"github.com/rvyyv-n/taildock/internal/config"
)

// Output is consumed by env for one child process. Never edit shell profiles
// or emit credentials, arbitrary hostnames or user-supplied shell syntax.
func printProxyEnv(w io.Writer, cfg *config.Config) error {
	addr, err := netip.ParseAddrPort(cfg.ProxyAddr)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || addr.Addr().Zone() != "" || cfg.ProxyUser != "" || cfg.ProxyPass != "" {
		return &flagError{err: errors.New("-proxy-env requires a fixed loopback proxy without credentials")}
	}
	_, err = fmt.Fprintf(w, "HTTP_PROXY=http://%[1]s HTTPS_PROXY=http://%[1]s NO_PROXY=localhost,127.0.0.1,::1 http_proxy=http://%[1]s https_proxy=http://%[1]s no_proxy=localhost,127.0.0.1,::1\n", addr.String())
	return err
}
