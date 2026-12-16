package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"sharebridge/agent/internal/config"
)

func TestRequireAccountSetting(t *testing.T) {
	d := newMockDaemonV1(&config.Config{})
	ws, err := NewWebServer(d, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	for _, step := range []struct {
		name string
		form url.Values
		want bool
	}{
		{"turn on", url.Values{"settings_scope": {"access"}, "clear_share_password": {"true"}, "require_account": {"true"}}, true},
		{"save unrelated settings", url.Values{"signaling_url": {"wss://example.org"}}, true},
		{"turn off", url.Values{"settings_scope": {"access"}}, false},
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(step.form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || d.cfg.RequireAccount != step.want {
			t.Fatalf("%s: status %d, require account %v, want %v", step.name, rec.Code, d.cfg.RequireAccount, step.want)
		}
		if rec.Header().Get("HX-Refresh") != "" {
			t.Fatalf("%s: refreshing would hide the save confirmation", step.name)
		}
	}
}
