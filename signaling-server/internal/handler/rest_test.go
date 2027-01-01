package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/stretchr/testify/require"
)

func TestServeDirNoCache_DisablesCachingForJavaScriptModuleAsset(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "app.js"), []byte("export const value = 1;\n"), 0o644))

	req := httptest.NewRequest(http.MethodGet, "/src/app.js", nil)
	req.SetPathValue("path", "app.js")
	rec := httptest.NewRecorder()

	event := &core.RequestEvent{
		Event: router.Event{
			Request:  req,
			Response: rec,
		},
	}

	err := ServeDirNoCache(srcDir)(event)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	requireSecurityHeaders(t, rec.Header(), "DENY")
	require.Contains(t, rec.Header().Get("Content-Type"), "javascript")
	require.Contains(t, rec.Body.String(), "export const value = 1")
}

func TestServeDirNoCache_AllowsSameOriginFramingForStreamSaverAssets(t *testing.T) {
	root := t.TempDir()
	vendorDir := filepath.Join(root, "vendor")
	require.NoError(t, os.MkdirAll(vendorDir, 0o755))

	for _, name := range []string{"streamsaver-mitm.html", "streamsaver-safari-mitm.html"} {
		require.NoError(t, os.WriteFile(filepath.Join(vendorDir, name), []byte("<script></script>"), 0o644))

		req := httptest.NewRequest(http.MethodGet, "/src/vendor/"+name, nil)
		req.SetPathValue("path", "vendor/"+name)
		rec := httptest.NewRecorder()
		event := &core.RequestEvent{
			Event: router.Event{
				Request:  req,
				Response: rec,
			},
		}

		err := ServeDirNoCache(root)(event)
		require.NoError(t, err, name)
		require.Equal(t, http.StatusOK, rec.Code, name)
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), name)
		requireSecurityHeaders(t, rec.Header(), "SAMEORIGIN")
	}
}

func TestServeFileNoCache_DisablesCachingForHTMLShell(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "index.html")
	require.NoError(t, os.WriteFile(filePath, []byte("<!doctype html><title>test</title>"), 0o644))

	req := httptest.NewRequest(http.MethodGet, "/s/test", nil)
	rec := httptest.NewRecorder()

	event := &core.RequestEvent{
		Event: router.Event{
			Request:  req,
			Response: rec,
		},
	}

	err := ServeFileNoCache(filePath)(event)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	requireSecurityHeaders(t, rec.Header(), "DENY")
}

func TestServeSessionFileNoCache_SetsSecurityHeadersOnFoundAndNotFound(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "headers@example.com")
	require.NoError(t, err)
	apiKey, err := createTestAPIKey(app, user.Id, "headerssecret")
	require.NoError(t, err)
	session, err := createTestSession(app, apiKey.Id, "agent-1", "HDRTEST1")
	require.NoError(t, err)
	session.Set("share_type", "immich")
	require.NoError(t, app.Save(session))

	filePath := filepath.Join(t.TempDir(), "index.html")
	require.NoError(t, os.WriteFile(filePath, []byte("<!doctype html><title>ok</title>"), 0o644))

	for _, tc := range []struct {
		name   string
		code   string
		status int
	}{
		{name: "found", code: "HDRTEST1", status: http.StatusOK},
		{name: "missing", code: "MISSING1", status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/i/"+tc.code, nil)
			req.SetPathValue("key", tc.code)
			rec := httptest.NewRecorder()
			event := &core.RequestEvent{
				Event: router.Event{
					Request:  req,
					Response: rec,
				},
			}

			err := ServeSessionFileNoCache(app, filePath, "key", "immich")(event)
			require.NoError(t, err)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			requireSecurityHeaders(t, rec.Header(), "DENY")
		})
	}
}

func requireSecurityHeaders(t *testing.T, h http.Header, frameOptions string) {
	t.Helper()
	require.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
	require.Equal(t, frameOptions, h.Get("X-Frame-Options"))
	require.Equal(t, "object-src 'none'; base-uri 'self'; frame-ancestors 'self'", h.Get("Content-Security-Policy"))
}

func TestBuildICEConfig(t *testing.T) {
	const url = "stun:stun.example.com:3478"
	servers := buildICEConfig(url)
	require.Equal(t, []iceServer{{URLs: []string{url}}}, servers)
}
