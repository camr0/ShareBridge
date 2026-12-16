package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"sharebridge/agent/internal/config"
)

func newSettingsTest(t *testing.T, cfg *config.Config) (*mockDaemonV1, *http.ServeMux) {
	t.Helper()
	d := newMockDaemonV1(cfg)
	ws, err := NewWebServer(d, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	return d, mux
}

func putSettings(mux *http.ServeMux, form url.Values, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.Header.Set("Origin", origin)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestRequireAccountSetting(t *testing.T) {
	d, mux := newSettingsTest(t, &config.Config{})
	for _, step := range []struct {
		name string
		form url.Values
		want bool
	}{
		{"turn on", url.Values{"settings_scope": {"access"}, "clear_share_password": {"true"}, "require_account": {"true"}}, true},
		{"save unrelated settings", url.Values{"signaling_url": {"wss://example.org"}}, true},
		{"turn off", url.Values{"settings_scope": {"access"}}, false},
	} {
		rec := putSettings(mux, step.form, "")
		if rec.Code != http.StatusOK || d.cfg.RequireAccount != step.want {
			t.Fatalf("%s: status %d, require account %v, want %v", step.name, rec.Code, d.cfg.RequireAccount, step.want)
		}
		if rec.Header().Get("HX-Refresh") != "" {
			t.Fatalf("%s: refreshing would hide the save confirmation", step.name)
		}
	}
}

func TestRecipientPasswordSettings(t *testing.T) {
	d, mux := newSettingsTest(t, &config.Config{UIPassword: "dashboard only", SignalingURL: "wss://example.org", DefaultRelayOnly: true})
	save := func(password string, clear, foreign bool, status int) {
		t.Helper()
		form := url.Values{"share_password": {password}, "settings_scope": {"access"}}
		if clear {
			form.Set("clear_share_password", "true")
		}
		origin := ""
		if foreign {
			origin = "https://other.example"
		}
		rec := putSettings(mux, form, origin)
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

func TestEnvManagedSettingShowsConfiguredValue(t *testing.T) {
	t.Setenv("SIGNALING_SERVER", "wss://managed.example")
	_, mux := newSettingsTest(t, &config.Config{SignalingURL: "wss://managed.example"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	input := regexp.MustCompile(`<input[^>]*id="signaling-url"[^>]*>`).FindString(rec.Body.String())
	if !strings.Contains(input, `value="wss://managed.example"`) || !strings.Contains(input, " disabled") {
		t.Fatalf("want a disabled input with the configured value, got %q", input)
	}
}
