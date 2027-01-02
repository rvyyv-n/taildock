package api

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/manager"
)

type fakeRegistration struct {
	url                     string
	failEnable, failRestore bool
	onEnable                func()
}

func (f *fakeRegistration) Enable(url string) error {
	if f.onEnable != nil {
		f.onEnable()
	}
	if f.failEnable {
		return errors.New("proxy settings are managed")
	}
	f.url = url
	return nil
}
func (f *fakeRegistration) Active() bool { return f.url != "" }
func (f *fakeRegistration) Disable() error {
	if f.failRestore {
		return errors.New("cannot restore settings")
	}
	f.url = ""
	return nil
}

func TestRoutingConsentAndRestore(t *testing.T) {
	const host = "127.0.0.1:8282"
	const path = "/api/v1/pac"
	const enable = `{"enabled":true}`
	reg := &fakeRegistration{}
	m := manager.New(manager.Options{UIListenAddr: host, PAC: reg})
	defer m.Shutdown()
	s, err := NewServer(Options{Manager: m, ListenAddr: host})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, target, body, host, origin string, auth bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+target, strings.NewReader(body))
		if auth {
			req.Header.Set("Authorization", "Bearer "+s.Token())
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		out := httptest.NewRecorder()
		s.Handler().ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, target, out.Code, out.Body.String(), want)
		}
		return out
	}
	call("GET", "/proxy.pac", "", "127.0.0.1:8282", "", false, 404)
	call("PUT", path, enable, host, "", true, 503)
	backend := newStubBackend()
	if err := m.AttachNodeAndStartInitial(context.Background(), backend, nil, backend.status, &config.Config{}, nil); err != nil {
		t.Fatal(err)
	}
	call("PUT", path, enable, host, "", true, 409)
	user, pass := "test", "secret"
	r, err := m.AddRule(manager.RuleSpec{Type: "proxy", ListenAddr: "127.0.0.1:0", ProxyUser: &user, ProxyPass: &pass})
	if err != nil {
		t.Fatal(err)
	}
	call("PUT", path, enable, host, "", true, 409)
	r, err = m.UpdateRule(r.ID, manager.RuleSpec{ClearProxyAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	call("PUT", path, enable, host, "", false, 401)
	call("PUT", path, enable, "localhost:8282", "", true, 403)
	call("PUT", path, enable, host, "https://example.org", true, 403)
	call("GET", path, "", host, "", true, 405)
	for _, bad := range []string{"{}", `{"enabled":null}`, `{"enabled":1}`, `{"enabled":true,"url":"http://example.org"}`} {
		call("PUT", path, bad, host, "", true, 400)
	}
	if reg.Active() || m.PACScript() != "" {
		t.Fatal("unexpected registration")
	}
	reg.failEnable = true
	call("PUT", path, enable, host, "", true, 500)
	if m.PACScript() != "" {
		t.Fatal("failed registration left PAC active")
	}
	reg.failEnable = false
	reg.onEnable = func() {
		if m.PACScript() == "" {
			t.Fatal("script unavailable during registration")
		}
	}
	call("PUT", path, enable, host, "http://"+host, true, 200)
	if reg.url != "http://"+host+"/proxy.pac" || !m.Status(context.Background()).PAC.Enabled {
		t.Fatal("incorrect registration")
	}
	call("GET", "/proxy.pac", "", "localhost:8282", "", false, 403)
	call("GET", "/proxy.pac", "", host, "https://example.org", false, 403)
	call("POST", "/proxy.pac", "", host, "", false, 405)
	call("GET", "/proxy.pac?x=1", "", host, "", false, 404)
	out := call("GET", "/proxy.pac", "", host, "", false, 200)
	script := out.Body.String()
	if out.Header().Get("Content-Type") != "application/x-ns-proxy-autoconfig" || out.Header().Get("Cache-Control") != "no-store" || !strings.Contains(script, r.BoundAddr) || strings.Contains(script, s.Token()) || strings.Contains(script, pass) {
		t.Fatalf("bad PAC response: %v", out.Header())
	}
	if call("HEAD", "/proxy.pac", "", host, "", false, 200).Body.Len() != 0 {
		t.Fatal("HEAD returned script")
	}
	reg.failRestore = true
	call("PUT", path, `{"enabled":false}`, host, "", true, 500)
	if !reg.Active() || m.PACScript() == "" || !m.Status(context.Background()).PAC.RestorePending {
		t.Fatal("failed restore lost ownership")
	}
	call("PUT", path, enable, host, "", true, 409)
	if !reg.Active() || m.PACScript() != script || !m.Status(context.Background()).PAC.RestorePending {
		t.Fatal("repeated enable lost pending restoration")
	}
	route := "/api/v1/tunnels/" + r.ID
	call("POST", route+"/stop", "", host, "", true, 409)
	call("PUT", route, `{"enabled":false}`, host, "", true, 409)
	call("DELETE", route, "", host, "", true, 409)
	reg.failRestore = false
	call("PUT", path, `{"enabled":false}`, host, "", true, 200)
	if reg.Active() {
		t.Fatal("proxy settings still active")
	}
	call("GET", "/proxy.pac", "", host, "", false, 404)
	call("POST", route+"/stop", "", host, "", true, 200)
	call("POST", route+"/start", "", host, "", true, 200)
	call("PUT", path, enable, host, "", true, 200)
	if err := m.EndPAC(); err != nil || reg.Active() {
		t.Fatal("failed to end session", err)
	}
	call("PUT", path, enable, host, "", true, 503)
}

func TestShutdownDuringRegistration(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	reg := &fakeRegistration{onEnable: func() { close(entered); <-release }}
	m := manager.New(manager.Options{UIListenAddr: "127.0.0.1:8080", PAC: reg})
	defer m.Shutdown()
	b := newStubBackend()
	if err := m.AttachNodeAndStartInitial(context.Background(), b, nil, b.status, &config.Config{ProxyAddr: "127.0.0.1:0"}, nil); err != nil {
		t.Fatal(err)
	}
	enabled := make(chan error, 1)
	go func() { enabled <- m.SetPAC(true) }()
	select {
	case <-entered:
	case err := <-enabled:
		t.Fatalf("enable returned before registration: %v", err)
	}
	script := m.PACScript()
	stopped := make(chan error, 1)
	go func() { stopped <- m.EndPAC() }()
	close(release)
	if err := <-enabled; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if script == "" || reg.Active() || m.PACScript() != "" {
		t.Fatal("registration survived shutdown or script was unavailable")
	}
	if err := m.SetPAC(true); !errors.Is(err, manager.ErrShuttingDown) {
		t.Fatalf("accepted late registration: %v", err)
	}
}
