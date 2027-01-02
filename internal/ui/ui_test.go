package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvyyv-n/taildock/internal/api"
	"github.com/rvyyv-n/taildock/internal/manager"
	"github.com/rvyyv-n/taildock/internal/ui"
)

func TestEmbeddedDashboard(t *testing.T) {
	m := manager.New(manager.Options{})
	defer m.Shutdown()
	const host = "127.0.0.1:8282"
	s, err := api.NewServer(api.Options{Manager: m, ListenAddr: host, StaticFS: ui.Assets})
	if err != nil {
		t.Fatal(err)
	}
	for path, contentType := range map[string]string{
		"/": "text/html", "/dashboard.css": "text/css", "/dashboard.js": "javascript", "/logo.svg": "image/svg+xml",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), contentType) || rec.Body.Len() == 0 {
				t.Fatalf("missing or invalid dashboard asset: %d %v", rec.Code, rec.Header())
			}
			if strings.Contains(rec.Body.String(), s.Token()) || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("static response contains session token or permits caching")
			}
			req.Host = "localhost:8282"
			rec = httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("wrong host returned %d", rec.Code)
			}
		})
	}
}
