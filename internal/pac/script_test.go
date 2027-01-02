package pac

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestScriptValidation(t *testing.T) {
	valid := []string{
		"127.0.0.1:1",
		"127.0.0.1:1055",
		"127.0.0.1:8080",
		"127.0.0.1:65535",
	}
	for _, addr := range valid {
		script, err := Script(addr)
		if err != nil {
			t.Fatalf("Script(%q) returned unexpected error: %v", addr, err)
		}
		wantProxy := `"PROXY ` + addr + `"`
		if !strings.Contains(script, wantProxy) {
			t.Errorf("Script(%q) missing %s", addr, wantProxy)
		}
		if !strings.Contains(script, "function FindProxyForURL(url, host)") {
			t.Errorf("Script(%q) missing FindProxyForURL signature", addr)
		}
		// Ensure no DNS-resolving PAC builtins are ever referenced.
		for _, forbidden := range []string{
			"dnsResolve", "isInNet", "isResolvable", "myIpAddress",
			"dnsResolveEx", "isInNetEx", "isResolvableEx",
		} {
			if strings.Contains(script, forbidden) {
				t.Errorf("Script(%q) contains forbidden DNS helper %q", addr, forbidden)
			}
		}
		// Ensure ES3 compatibility (avoid ES6+ syntax/methods).
		for _, es6 := range []string{"let ", "const ", "=>", "startsWith", "endsWith", "includes", "`"} {
			if strings.Contains(script, es6) {
				t.Errorf("Script(%q) contains non-ES3 construct %q", addr, es6)
			}
		}
	}

	invalid := []string{
		"",
		":1055",
		"localhost:1055",
		"0.0.0.0:1055",
		"127.0.0.2:1055",
		"[::1]:1055",
		"127.0.0.1",
		"127.0.0.1:",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"127.0.0.1:01055",
		"127.0.0.1:+1055",
		"127.0.0.1:-1",
		"127.0.0.1:http",
		" 127.0.0.1:1055",
		"127.0.0.1:1055 ",
		"http://127.0.0.1:1055",
		"127.0.0.1:1055\";alert(1)//",
	}
	for _, addr := range invalid {
		if _, err := Script(addr); err == nil {
			t.Errorf("Script(%q) unexpectedly succeeded", addr)
		}
	}
}

func TestValidatePACURL(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:1/proxy.pac",
		"http://127.0.0.1:8080/proxy.pac",
		"http://127.0.0.1:65535/proxy.pac",
	}
	for _, u := range valid {
		if err := validatePACURL(u); err != nil {
			t.Errorf("validatePACURL(%q) returned error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"https://127.0.0.1:8080/proxy.pac",
		"HTTP://127.0.0.1:8080/proxy.pac",
		"http://localhost:8080/proxy.pac",
		"http://0.0.0.0:8080/proxy.pac",
		"http://[::1]:8080/proxy.pac",
		"http://127.0.0.1/proxy.pac",
		"http://127.0.0.1:0/proxy.pac",
		"http://127.0.0.1:08080/proxy.pac",
		"http://127.0.0.1:65536/proxy.pac",
		"http://127.0.0.1:8080/proxy.pac?foo=bar",
		"http://127.0.0.1:8080/proxy.pac#frag",
		"http://127.0.0.1:8080/other.pac",
		"http://127.0.0.1:8080//proxy.pac",
		"http://user@127.0.0.1:8080/proxy.pac",
		" http://127.0.0.1:8080/proxy.pac",
		"http://127.0.0.1:8080/proxy.pac ",
		"http://127.0.0.1:8080/proxy.pac\n",
	}
	for _, u := range invalid {
		if err := validatePACURL(u); err == nil {
			t.Errorf("validatePACURL(%q) unexpectedly succeeded", u)
		}
	}
}

func TestScriptMatchingBehavior(t *testing.T) {
	script, err := Script("127.0.0.1:1055")
	if err != nil {
		t.Fatalf("Script failed: %v", err)
	}

	const wantProxy = "PROXY 127.0.0.1:1055"
	const wantDirect = "DIRECT"

	cases := []struct {
		host string
		want string
	}{
		// Valid strict *.ts.net subdomains (case-insensitive, optional single trailing dot)
		{host: "box.ts.net", want: wantProxy},
		{host: "a.b.c.ts.net", want: wantProxy},
		{host: "BOX.TAIL1234.TS.NET", want: wantProxy},
		{host: "box.tail1234.ts.net.", want: wantProxy},
		{host: "MY-HOST-1.TAIL-9.TS.NET.", want: wantProxy},
		{host: "100.64.0.1.ts.net", want: wantProxy},
		{host: strings.Repeat("a", 63) + ".ts.net", want: wantProxy},

		// Rejected ts.net lookalikes and malformed names
		{host: "", want: wantDirect},
		{host: "ts.net", want: wantDirect},
		{host: "TS.NET", want: wantDirect},
		{host: "ts.net.", want: wantDirect},
		{host: ".ts.net", want: wantDirect},
		{host: "..ts.net", want: wantDirect},
		{host: "a..ts.net", want: wantDirect},
		{host: "box.ts.net..", want: wantDirect},
		{host: "notts.net", want: wantDirect},
		{host: "box.ts.net.evil.com", want: wantDirect},
		{host: "-bad.ts.net", want: wantDirect},
		{host: "bad-.ts.net", want: wantDirect},
		{host: "bad host.ts.net", want: wantDirect},
		{host: "bad:80.ts.net", want: wantDirect},
		{host: "box.ts.net:443", want: wantDirect},
		{host: "bad_under.ts.net", want: wantDirect},
		{host: strings.Repeat("a", 64) + ".ts.net", want: wantDirect},
		{host: strings.Repeat("a.", 125) + "ts.net", want: wantDirect}, // > 253 chars

		// Valid canonical 100.64.0.0/10 literal IPv4
		{host: "100.64.0.0", want: wantProxy},
		{host: "100.64.0.1", want: wantProxy},
		{host: "100.100.100.100", want: wantProxy},
		{host: "100.127.255.255", want: wantProxy},

		// Outside 100.64.0.0/10 or non-canonical IPv4 literals
		{host: "100.63.255.255", want: wantDirect},
		{host: "100.128.0.0", want: wantDirect},
		{host: "100.064.0.1", want: wantDirect},
		{host: "100.64.00.1", want: wantDirect},
		{host: "100.64.0.01", want: wantDirect},
		{host: "100.64.0.1.", want: wantDirect},
		{host: "100.64.0.256", want: wantDirect},
		{host: "100.64.1", want: wantDirect},
		{host: "0x64.64.0.1", want: wantDirect},
		{host: "[100.64.0.1]", want: wantDirect},
		{host: " 100.64.0.1", want: wantDirect},
		{host: "100.64.0.1 ", want: wantDirect},
		{host: "100.64.0.1:8080", want: wantDirect},
		{host: "127.0.0.1", want: wantDirect},
		{host: "192.168.1.1", want: wantDirect},
		{host: "example.com", want: wantDirect},
		{host: "::1", want: wantDirect},
		{host: "fd7a:115c:a1e0::1", want: wantDirect},
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to execute the generated PAC script")
	}

	hosts := make([]string, len(cases))
	for i, tc := range cases {
		hosts[i] = tc.host
	}
	hostsJSON, err := json.Marshal(hosts)
	if err != nil {
		t.Fatalf("marshal hosts: %v", err)
	}

	runner := script + "\n" +
		"var hosts = " + string(hostsJSON) + ";\n" +
		"var results = [];\n" +
		"for (var i = 0; i < hosts.length; i++) {\n" +
		"  results.push(FindProxyForURL('http://' + hosts[i] + '/', hosts[i]));\n" +
		"}\n" +
		"results.push(FindProxyForURL('http://example.com/', null));\n" +
		"results.push(FindProxyForURL('http://example.com/', undefined));\n" +
		"process.stdout.write(JSON.stringify(results));\n"

	out, err := exec.Command(nodeBin, "-e", runner).CombinedOutput()
	if err != nil {
		t.Fatalf("execute generated PAC script in node: %v (%s)", err, string(out))
	}

	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("parse node results: %v (%s)", err, string(out))
	}
	if len(got) != len(cases)+2 {
		t.Fatalf("got %d results, want %d", len(got), len(cases)+2)
	}
	for i, tc := range cases {
		if got[i] != tc.want {
			t.Errorf("FindProxyForURL(host=%q) = %q, want %q", tc.host, got[i], tc.want)
		}
	}
	if got[len(cases)] != wantDirect || got[len(cases)+1] != wantDirect {
		t.Errorf("null/undefined host returned %q / %q, want DIRECT", got[len(cases)], got[len(cases)+1])
	}
}
