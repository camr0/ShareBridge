package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
)

func TestStart_RefusesNonLoopbackWithoutPassword(t *testing.T) {
	ws, err := NewWebServer(nil, "0.0.0.0", 7878, "")
	require.NoError(t, err)
	err = ws.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "UI_PASSWORD")
}

func TestIsLoopbackAddrAndHost(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "::1", "localhost", "LOCALHOST"} {
		require.True(t, isLoopbackAddr(addr), addr)
	}
	for _, addr := range []string{"0.0.0.0", "::", "192.168.1.10", "example.com", ""} {
		require.False(t, isLoopbackAddr(addr), addr)
	}

	require.True(t, isLoopbackHost("localhost:7878"))
	require.True(t, isLoopbackHost("127.0.0.1:7878"))
	require.True(t, isLoopbackHost("[::1]:7878"))
	require.False(t, isLoopbackHost("evil.example:7878"))
	require.False(t, isLoopbackHost("0.0.0.0:7878"))
}

func TestHostCheckMiddleware(t *testing.T) {
	h := hostCheckMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	okReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7878/", nil)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	require.Equal(t, http.StatusOK, okRec.Code)

	badReq := httptest.NewRequest(http.MethodGet, "http://evil.example:7878/", nil)
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	require.Equal(t, http.StatusForbidden, badRec.Code)
}

func TestAuthMiddleware_RateLimitsFailedAttempts(t *testing.T) {
	ws, err := NewWebServer(nil, "0.0.0.0", 7878, "correct-password")
	require.NoError(t, err)

	h := ws.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.10:12345"
		req.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
	}

	// Next attempt (even with right password) should be rate-limited.
	blocked := httptest.NewRequest(http.MethodGet, "/", nil)
	blocked.RemoteAddr = "198.51.100.10:12345"
	blocked.SetBasicAuth("admin", "correct-password")
	blockedRec := httptest.NewRecorder()
	h.ServeHTTP(blockedRec, blocked)
	require.Equal(t, http.StatusTooManyRequests, blockedRec.Code)
	require.NotEmpty(t, blockedRec.Header().Get("Retry-After"))

	// Another IP is unaffected.
	other := httptest.NewRequest(http.MethodGet, "/", nil)
	other.RemoteAddr = "198.51.100.11:12345"
	other.SetBasicAuth("admin", "correct-password")
	otherRec := httptest.NewRecorder()
	h.ServeHTTP(otherRec, other)
	require.Equal(t, http.StatusOK, otherRec.Code)
}

func TestSettingsPage_DoesNotRenderSavedCredentials(t *testing.T) {
	const (
		sigKey    = "sig_secret_sentinel_111"
		immichKey = "immich_secret_sentinel_222"
	)
	cfg := &config.Config{
		SignalingURL: "wss://example.org",
		APIKey:       sigKey,
		ImmichURL:    "https://photos.example.org",
		ImmichAPIKey: immichKey,
	}
	_, mux := newSettingsTest(t, cfg)
	body := settingsPage(t, mux)
	for _, secret := range []string{sigKey, immichKey} {
		require.NotContains(t, body, secret)
	}
	require.Contains(t, body, "Saved — enter a new key to replace")
}
