package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
)

func setupRequest(mux *http.ServeMux, method, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestSetupSkipAndReturn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHAREBRIDGE_DATA_DIR", t.TempDir())
	mgr, err := config.NewManager()
	require.NoError(t, err)
	cfg := *mgr.Get()
	cfg.DefaultRelayOnly = true
	cfg.ImmichAPIKey = "saved-secret"
	cfg.ImmichURL = "https://example.org"
	d := &setupDaemon{mockDaemon: newMockDaemon(&cfg), manager: mgr}
	ws, err := NewWebServer(d, "", 0, "")
	require.NoError(t, err)
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	require.Equal(t, "/setup", setupRequest(mux, "GET", "/", nil).Header().Get("Location"))
	page := setupRequest(mux, "GET", "/setup", nil)
	require.Equal(t, 200, page.Code)
	require.Equal(t, "no-store", page.Header().Get("Cache-Control"))
	require.NotContains(t, page.Body.String(), cfg.ImmichAPIKey)
	require.Contains(t, page.Body.String(), `value="true" checked`)
	require.Contains(t, page.Body.String(), `name="immich_enabled"`)
	require.Contains(t, page.Body.String(), `translate(164 117)`)
	require.Contains(t, page.Body.String(), `id="skip"`)
	require.Contains(t, settingsPage(t, mux), `href="/setup"`)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("PUT", "/api/setup", nil))
	require.Equal(t, 403, rec.Code)
	require.Equal(t, 204, setupRequest(mux, "PUT", "/api/setup", url.Values{"skip": {"true"}}).Code)
	cfg.SetupPending = false
	require.Equal(t, cfg, *d.cfg)
	require.Equal(t, 1, d.saves)
	reopened, err := config.NewManager()
	require.NoError(t, err)
	require.False(t, reopened.Get().SetupPending)
	require.Equal(t, 200, setupRequest(mux, "GET", "/", nil).Code)
	revisit := setupRequest(mux, "GET", "/setup", nil)
	require.Equal(t, 200, revisit.Code)
	require.Contains(t, revisit.Body.String(), `href="/settings"`)
	require.NotContains(t, revisit.Body.String(), `id="skip"`)

	t.Setenv("IMMICH_API_KEY", "env-secret")
	locked := setupRequest(mux, "GET", "/setup", nil)
	require.Equal(t, 200, locked.Code)
	require.Contains(t, locked.Body.String(), `value="••••••••••••••••"`)
	require.Contains(t, locked.Body.String(), `Set by IMMICH_API_KEY`)
	require.NotContains(t, locked.Body.String(), "env-secret")
	require.NotContains(t, locked.Body.String(), "enter a new key to replace")
}

type setupDaemon struct {
	*mockDaemon
	manager *config.Manager
	saves   int
	err     error
}

func (d *setupDaemon) SaveConfig(cfg *config.Config) error {
	d.saves++
	if d.err != nil {
		return d.err
	}
	if d.manager != nil {
		if err := d.manager.Save(cfg); err != nil {
			return err
		}
	}
	return d.mockDaemon.SaveConfig(cfg)
}

func TestSetupDraftAndFinish(t *testing.T) {
	const key = "draft-secret"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("x-api-key") != key || r.URL.Path != "/api/shared-links" {
			http.Error(w, "Invalid credentials", 401)
			return
		}
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	start := config.Config{SetupPending: true, ImmichURL: "https://original.example", ImmichAPIKey: "stored-key", RequireAccount: true}
	d := &setupDaemon{mockDaemon: newMockDaemon(&start)}
	ws, err := NewWebServer(d, "", 0, "")
	require.NoError(t, err)
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	form := url.Values{"immich_url": {server.URL}}
	test := func() int { return setupRequest(mux, "POST", "/api/settings/immich/test", form).Code }
	require.Equal(t, 400, test())
	require.Zero(t, requests.Load())
	form.Set("immich_api_key", key)
	require.Equal(t, 204, test())
	require.EqualValues(t, 1, requests.Load())
	require.Zero(t, d.saves)
	require.Equal(t, "stored-key", d.cfg.ImmichAPIKey)
	form.Set("immich_enabled", "true")
	form.Set("default_relay_only", "true")
	finish := func() int { return setupRequest(mux, "PUT", "/api/setup", form).Code }
	form.Set("require_account", "false")
	require.Equal(t, 400, finish())
	form.Del("require_account")
	t.Setenv("IMMICH_API_KEY", "locked")
	require.Equal(t, 400, finish())
	t.Setenv("IMMICH_API_KEY", "")
	form.Del("immich_api_key")
	require.Equal(t, 400, finish())
	require.Zero(t, d.saves)
	form.Set("immich_api_key", key)
	d.err = errors.New("disk full")
	require.Equal(t, 500, finish())
	require.True(t, d.cfg.SetupPending)
	require.False(t, d.cfg.DefaultRelayOnly)
	require.Equal(t, "stored-key", d.cfg.ImmichAPIKey)
	d.err = nil
	require.Equal(t, 204, finish())
	require.Equal(t, 2, d.saves)
	require.False(t, d.cfg.SetupPending)
	require.True(t, d.cfg.RequireAccount)
	require.True(t, d.cfg.DefaultRelayOnly)
	require.True(t, d.cfg.Integration("immich").Enabled)
	require.Equal(t, key, d.cfg.ImmichAPIKey)
	require.Equal(t, server.URL, d.cfg.ImmichURL)
}

func TestSetupAndSettingsUseIntegrationFields(t *testing.T) {
	ws, err := NewWebServer(newMockDaemon(&config.Config{}), "", 0, "")
	require.NoError(t, err)
	rows := append(ws.integrationRows(&config.Config{}), integrationRow{
		Integration: config.Integration{ID: "second", Name: "Second app"}, Switch: "custom_switch",
		Fields: []textSetting{{Key: "custom_token", Label: "Token", Secret: true, Value: "never-render"}},
	})
	data := pageData{Integrations: rows}
	setup := httptest.NewRecorder()
	require.NoError(t, setupTemplate.Execute(setup, data))
	settings := httptest.NewRecorder()
	ws.renderPage(settings, "settings.html", data)
	for _, rec := range []*httptest.ResponseRecorder{setup, settings} {
		page := rec.Body.String()
		require.Contains(t, page, `name="custom_switch"`)
		require.Contains(t, page, `name="custom_token"`)
		require.NotContains(t, page, "never-render")
		require.Equal(t, 1, strings.Count(page, "Test connection"))
	}
}
