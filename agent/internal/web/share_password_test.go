package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sharebridge/agent/internal/config"
)

func TestRecipientPasswordSettings(t *testing.T) {
	d := newMockDaemonV1(&config.Config{UIPassword: "dashboard only", SignalingURL: "wss://example.org", DefaultRelayOnly: true})
	ws, err := NewWebServer(d, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	save := func(password string, clear, foreign bool, status int) {
		t.Helper()
		form := url.Values{"share_password": {password}, "settings_scope": {"access"}}
		if clear {
			form.Set("clear_share_password", "true")
		}
		req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		if foreign {
			req.Header.Set("Origin", "https://other.example")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("save status %d, want %d", rec.Code, status)
		}
		if password != "" && strings.Contains(rec.Body.String(), password) {
			t.Fatal("returned password")
		}
	}
	save("first share password", false, false, 200)
	first := d.cfg.SharePassword
	if _, _, err := config.ParseSharePassword(first); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	html := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(html, `name="clear_share_password"`) || strings.Contains(html, first) || strings.Contains(html, "first share password") {
		t.Fatal("expected a remove option without exposing the password or verifier")
	}
	save("", false, false, 200)
	save("short", false, false, 400)
	save("", true, true, 403)
	save("other password", true, false, 400)
	if d.cfg.SharePassword != first {
		t.Fatal("blank or rejected input changed the password")
	}
	save("other password", false, false, 200)
	if d.cfg.SharePassword == "" || d.cfg.SharePassword == first {
		t.Fatal("password did not rotate")
	}
	save("", true, false, 200)
	if d.cfg.SignalingURL != "wss://example.org" || !d.cfg.DefaultRelayOnly || d.cfg.SharePassword != "" || d.cfg.UIPassword != "dashboard only" {
		t.Fatal("clear should affect only the recipient password")
	}
}
