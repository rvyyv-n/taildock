// Package pac implements opt-in, crash-safe per-user Proxy Auto-Configuration
// (PAC) script generation and OS proxy setting management for taildock.
package pac

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

const (
	pacURLPrefix = "http://127.0.0.1:"
	pacURLSuffix = "/proxy.pac"
)

const pacScriptTemplate = `function FindProxyForURL(url, host) {
  if (typeof host !== "string" || host.length === 0) {
    return "DIRECT";
  }
  var proxy = "PROXY %s";
  var parts = host.split(".");
  if (parts.length === 4) {
    var ok = true;
    var o = [0, 0, 0, 0];
    for (var i = 0; i < 4; i++) {
      var p = parts[i];
      if (p.length === 0 || p.length > 3 || (p.length > 1 && p.charAt(0) === "0")) {
        ok = false;
        break;
      }
      var n = 0;
      for (var j = 0; j < p.length; j++) {
        var c = p.charCodeAt(j);
        if (c < 48 || c > 57) {
          ok = false;
          break;
        }
        n = n * 10 + (c - 48);
      }
      if (!ok || n > 255) {
        ok = false;
        break;
      }
      o[i] = n;
    }
    if (ok) {
      if (o[0] === 100 && o[1] >= 64 && o[1] <= 127) {
        return proxy;
      }
      return "DIRECT";
    }
  }
  var h = host.toLowerCase();
  if (h.charAt(h.length - 1) === ".") {
    h = h.substring(0, h.length - 1);
  }
  if (h.length > 7 && h.length <= 253 && h.substring(h.length - 7) === ".ts.net") {
    var prefix = h.substring(0, h.length - 7);
    var labels = prefix.split(".");
    var valid = labels.length > 0;
    for (var k = 0; k < labels.length; k++) {
      var lbl = labels[k];
      if (lbl.length === 0 || lbl.length > 63 || lbl.charAt(0) === "-" || lbl.charAt(lbl.length - 1) === "-") {
        valid = false;
        break;
      }
      for (var m = 0; m < lbl.length; m++) {
        var ch = lbl.charCodeAt(m);
        if (!((ch >= 97 && ch <= 122) || (ch >= 48 && ch <= 57) || ch === 45)) {
          valid = false;
          break;
        }
      }
      if (!valid) {
        break;
      }
    }
    if (valid) {
      return proxy;
    }
  }
  return "DIRECT";
}
`

// Script generates a PAC-compatible JavaScript FindProxyForURL script that
// routes strict *.ts.net subdomains (case-insensitive, optional single trailing
// dot) and canonical literal IPv4 addresses in 100.64.0.0/10 through the given
// loopback proxy (127.0.0.1:<port>), while returning DIRECT for everything
// else. The generated script performs no DNS resolution.
func Script(proxyAddr string) (string, error) {
	addr, err := validateProxyAddr(proxyAddr)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(pacScriptTemplate, addr), nil
}

func validateProxyAddr(addr string) (string, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return "", errors.New("invalid loopback proxy address: expected 127.0.0.1:<port>")
	}
	port, err := parseCanonicalPort(portStr)
	if err != nil {
		return "", fmt.Errorf("invalid loopback proxy address: %w", err)
	}
	canonical := "127.0.0.1:" + strconv.Itoa(port)
	if addr != canonical {
		return "", errors.New("invalid loopback proxy address: expected canonical 127.0.0.1:<port>")
	}
	return canonical, nil
}

func validatePACURL(pacURL string) error {
	if !strings.HasPrefix(pacURL, pacURLPrefix) || !strings.HasSuffix(pacURL, pacURLSuffix) {
		return errors.New("invalid PAC URL: expected exact http://127.0.0.1:<port>/proxy.pac")
	}
	portStr := pacURL[len(pacURLPrefix) : len(pacURL)-len(pacURLSuffix)]
	port, err := parseCanonicalPort(portStr)
	if err != nil {
		return fmt.Errorf("invalid PAC URL: %w", err)
	}
	if pacURL != pacURLPrefix+strconv.Itoa(port)+pacURLSuffix {
		return errors.New("invalid PAC URL: expected exact http://127.0.0.1:<port>/proxy.pac")
	}
	return nil
}

func parseCanonicalPort(s string) (int, error) {
	if len(s) == 0 || len(s) > 5 || s[0] == '0' {
		return 0, errors.New("port must be a canonical integer in 1..65535")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("port must be a canonical integer in 1..65535")
		}
	}
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("port must be a canonical integer in 1..65535")
	}
	return port, nil
}
