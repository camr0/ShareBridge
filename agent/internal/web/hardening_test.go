package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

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
	for _, addr := range []string{"127.0.0.1", "::1", "localhost", "LOCALHOST", "localhost."} {
		require.True(t, isLoopbackAddr(addr), addr)
	}
	for _, addr := range []string{"0.0.0.0", "::", "192.168.1.10", "example.com", ""} {
		require.False(t, isLoopbackAddr(addr), addr)
	}

	require.True(t, isLoopbackHost("localhost:7878"))
	require.True(t, isLoopbackHost("localhost.:7878"))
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

	// Missing Authorization header (initial browser prompt) must not count as a failure.
	for i := 0; i < authMaxFailures+2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.12:12345"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
	}
	okAfterPrompt := httptest.NewRequest(http.MethodGet, "/", nil)
	okAfterPrompt.RemoteAddr = "198.51.100.12:12345"
	okAfterPrompt.SetBasicAuth("admin", "correct-password")
	okAfterPromptRec := httptest.NewRecorder()
	h.ServeHTTP(okAfterPromptRec, okAfterPrompt)
	require.Equal(t, http.StatusOK, okAfterPromptRec.Code)

	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.10:12345"
		req.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i < authMaxFailures-1 {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
			require.NotEmpty(t, rec.Header().Get("Retry-After"))
		}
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

func TestAuthRateLimiter_EvictsExpiredAndCapsSize(t *testing.T) {
	now := time.Now()
	l := newAuthRateLimiter()
	l.now = func() time.Time { return now }

	for i := 0; i < authMaxEntries; i++ {
		l.fail(fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	require.Len(t, l.attempts, authMaxEntries)

	// One more IP evicts oldest while keeping map bounded.
	l.fail("10.1.0.1")
	require.Len(t, l.attempts, authMaxEntries)

	// Advancing past window causes next fail to prune expired entries.
	now = now.Add(authWindow + time.Second)
	l.fail("10.2.0.1")
	require.Len(t, l.attempts, 1)
}

func TestSaveSettings_RequiresNewKeyWhenChangingDestinationOrigin(t *testing.T) {
	cfg := &config.Config{
		SignalingURL: "wss://sig-a.example",
		APIKey:       "existing-sig-key",
		ImmichURL:    "https://immich-a.example",
		ImmichAPIKey: "existing-immich-key",
	}
	d, mux := newSettingsTest(t, cfg)

	rec := putSettings(mux, url.Values{"signaling_url": {"wss://sig-b.example"}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "wss://sig-a.example", d.cfg.SignalingURL)

	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-b.example"}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "https://immich-a.example", d.cfg.ImmichURL)

	// Providing a new key allows changing the origin.
	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-b.example"}, "immich_api_key": {"new-immich-key"}}, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "https://immich-b.example", d.cfg.ImmichURL)
	require.Equal(t, "new-immich-key", d.cfg.ImmichAPIKey)
}
