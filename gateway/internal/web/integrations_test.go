package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/config"
)

func TestImmichSettingsAndConnectionTest(t *testing.T) {
	const key = "sample-immich-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != key {
			http.Error(w, key, 401)
			return
		}
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	d, mux := newSettingsTest(t, &config.Config{})
	test := func(header, origin string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/settings/immich/test", nil)
		req.Header.Set("X-Requested-With", header)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code)
		require.NotContains(t, rec.Body.String(), key)
	}
	require.Equal(t, 204, putSettings(mux, url.Values{"immich_url": {server.URL}, "immich_api_key": {"wrong"}}, "").Code)
	test("", "", 403)
	test("XMLHttpRequest", "https://other.example.com", 403)
	test("XMLHttpRequest", "", 502)
	require.Equal(t, 204, putSettings(mux, url.Values{"immich_api_key": {key}}, "").Code)
	test("XMLHttpRequest", "", 204)
	require.Empty(t, d.cfg.ImmichAllowedHost)
	d.cfg.ImmichAllowedHost = "other.example.com"
	test("XMLHttpRequest", "", 400)
	require.Equal(t, 400, putSettings(mux, url.Values{"immich_url": {server.URL}}, "").Code)
	d.cfg.ImmichAllowedHost = ""
	page := settingsPage(t, mux)
	require.NotContains(t, page, key)
	require.Contains(t, page, "Saved — enter a new key to replace")
	t.Setenv("IMMICH_API_KEY", key)
	t.Setenv("IMMICH_URL", server.URL)
	require.NotContains(t, settingsPage(t, mux), key)
	for _, name := range []string{"immich_url", "immich_api_key"} {
		require.Equal(t, 400, putSettings(mux, url.Values{name: {"https://other.example.com"}}, "").Code)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/settings/integrations", nil))
	require.NotContains(t, rec.Body.String(), key)
}
