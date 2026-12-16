package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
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

func settingsPage(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("settings page status %d", rec.Code)
	}
	return rec.Body.String()
}

func TestSettingsUpdateOnlySubmittedFields(t *testing.T) {
	start := config.Config{
		SignalingURL: "wss://old.example", APIKey: "ocs_old", AllowedHost: "oc.example", NCAllowedHost: "nc.example",
		DefaultExpiry: 24, DefaultMaxDownloads: 10, DefaultRelayOnly: true, RequireAccount: true, UIPassword: "dashboard only",
	}
	for _, tc := range []struct {
		key, value string
		change     func(*config.Config)
	}{
		{"signaling_url", "ws://new.example:8080", func(c *config.Config) { c.SignalingURL = "ws://new.example:8080" }},
		{"api_key", " ocs_new ", func(c *config.Config) { c.APIKey = "ocs_new" }},
		{"allowed_host", "new.example", func(c *config.Config) { c.AllowedHost = "new.example" }},
		{"nc_allowed_host", "", func(c *config.Config) { c.NCAllowedHost = "" }},
		{"default_expiry_hours", "72", func(c *config.Config) { c.DefaultExpiry = 72 }},
		{"default_max_downloads", "0", func(c *config.Config) { c.DefaultMaxDownloads = 0 }},
		{"default_relay_only", "false", func(c *config.Config) { c.DefaultRelayOnly = false }},
		{"require_account", "false", func(c *config.Config) { c.RequireAccount = false }},
	} {
		t.Run(tc.key, func(t *testing.T) {
			cfg, want := start, start
			tc.change(&want)
			d, mux := newSettingsTest(t, &cfg)
			rec := putSettings(mux, url.Values{tc.key: {tc.value}}, "")
			if rec.Code != http.StatusNoContent || *d.cfg != want {
				t.Fatalf("status %d, config %+v, want %+v", rec.Code, *d.cfg, want)
			}
		})
	}
}

func TestSettingsRejectInvalidInput(t *testing.T) {
	for _, form := range []url.Values{
		{},
		{"settings_scope": {"access"}},
		{"signaling_url": {""}},
		{"signaling_url": {"https://example.org"}},
		{"signaling_url": {"wss://:443"}},
		{"api_key": {" "}},
		{"default_expiry_hours": {"0"}},
		{"default_max_downloads": {"-1"}},
		{"default_max_downloads": {"1.5"}},
		{"default_max_downloads": {""}},
		{"require_account": {""}},
		{"share_password": {""}},
		{"share_password": {"long enough"}, "clear_share_password": {"true"}},
		{"allowed_host": {"valid.example"}, "default_max_downloads": {"lots"}},
	} {
		t.Run(form.Encode(), func(t *testing.T) {
			start := config.Config{SignalingURL: "wss://old.example", APIKey: "ocs_old", DefaultExpiry: 24, RequireAccount: true}
			cfg := start
			d, mux := newSettingsTest(t, &cfg)
			if rec := putSettings(mux, form, ""); rec.Code != http.StatusBadRequest || *d.cfg != start {
				t.Fatalf("status %d, config %+v", rec.Code, *d.cfg)
			}
		})
	}
}

func TestEnvManagedSettings(t *testing.T) {
	for key, env := range map[string]string{
		"signaling_url":   "SIGNALING_SERVER",
		"api_key":         "SHAREBRIDGE_API_KEY",
		"allowed_host":    "ALLOWED_SHAREBRIDGE_HOST",
		"nc_allowed_host": "NC_ALLOWED_SHAREBRIDGE_HOST",
	} {
		t.Run(key, func(t *testing.T) {
			const managed = "wss://managed.example"
			t.Setenv(env, managed)
			start := config.Config{SignalingURL: managed, APIKey: managed, AllowedHost: managed, NCAllowedHost: managed}
			cfg := start
			d, mux := newSettingsTest(t, &cfg)
			rec := putSettings(mux, url.Values{key: {"wss://other.example"}}, "")
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), env) || *d.cfg != start {
				t.Fatalf("status %d %q, config %+v", rec.Code, rec.Body, *d.cfg)
			}

			input := regexp.MustCompile(`<input[^>]*name="` + key + `"[^>]*>`).FindString(settingsPage(t, mux))
			if showsValue := strings.Contains(input, managed); !strings.Contains(input, " disabled") || strings.Contains(input, " readonly") || showsValue == (key == "api_key") {
				t.Fatalf("want a locked input that shows every value except the API key, got %q", input)
			}
		})
	}
}

func TestGlobalAccessPassword(t *testing.T) {
	d, mux := newSettingsTest(t, &config.Config{UIPassword: "dashboard only", SignalingURL: "wss://example.org"})
	save := func(key, value, origin string, status int) {
		t.Helper()
		rec := putSettings(mux, url.Values{key: {value}}, origin)
		if rec.Code != status {
			t.Fatalf("save status %d, want %d", rec.Code, status)
		}
		if key == "share_password" && strings.Contains(rec.Body.String(), value) {
			t.Fatal("returned password")
		}
	}
	save("share_password", "éight ch", "", http.StatusNoContent)
	first := d.cfg.SharePassword
	if _, _, err := config.ParseSharePassword(first); err != nil {
		t.Fatal(err)
	}
	if html := settingsPage(t, mux); strings.Contains(html, first) || strings.Contains(html, "éight ch") {
		t.Fatal("page exposes the password or verifier")
	}
	save("share_password", "seven c", "", http.StatusBadRequest)
	save("clear_share_password", "true", "https://other.example", http.StatusForbidden)
	save("clear_share_password", "false", "", http.StatusNoContent)
	if d.cfg.SharePassword != first {
		t.Fatal("rejected input changed the password")
	}
	save("share_password", "other password", "", http.StatusNoContent)
	if d.cfg.SharePassword == "" || d.cfg.SharePassword == first {
		t.Fatal("password did not rotate")
	}
	save("clear_share_password", "true", "", http.StatusNoContent)
	if d.cfg.SharePassword != "" || d.cfg.SignalingURL != "wss://example.org" || d.cfg.UIPassword != "dashboard only" {
		t.Fatal("removal should affect only the global access password")
	}
}

func TestSettingsPageShowsUnlistedExpiry(t *testing.T) {
	for _, hours := range []string{"0", "48"} {
		n, _ := strconv.Atoi(hours)
		_, mux := newSettingsTest(t, &config.Config{DefaultExpiry: n})
		if !strings.Contains(settingsPage(t, mux), `<option value="`+hours+`" selected>`) {
			t.Errorf("expiry of %s hours is not shown", hours)
		}
	}
}
