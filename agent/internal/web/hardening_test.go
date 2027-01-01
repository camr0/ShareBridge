package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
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

func TestIsLoopbackAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "::1", "localhost", "LOCALHOST", "localhost."} {
		require.True(t, isLoopbackAddr(addr), addr)
	}
	for _, addr := range []string{"0.0.0.0", "::", "192.168.1.10", "example.com", ""} {
		require.False(t, isLoopbackAddr(addr), addr)
	}
}

func TestHostCheckMiddleware(t *testing.T) {
	allowed := parseAllowedHosts("sbagent.tail1234.ts.net, Proxy.Internal:8443, [fd7a:115c:a1e0::1]:7878, , *, *.tail1234.ts.net, http://bad.example, bad.example:notaport, [bracketed.example]:443, [not-an-ip], foo..bar, -bad.example, bad-.example")
	require.NotContains(t, allowed, "bracketed.example")
	require.NotContains(t, allowed, "foo..bar")
	require.NotContains(t, allowed, "-bad.example")
	require.NotContains(t, allowed, "bad-.example")

	h := hostCheckMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), allowed)

	for _, host := range []string{
		"127.0.0.1:7878",
		"localhost:7878",
		"[::1]:7878",
		"sbagent.tail1234.ts.net",
		"sbagent.tail1234.ts.net:443",
		"SBAGENT.TAIL1234.TS.NET:7878",
		"sbagent.tail1234.ts.net.",
		"proxy.internal",
		"proxy.internal:8443",
		"[fd7a:115c:a1e0::1]:7878",
		"fd7a:115c:a1e0::1",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7878/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "expected 200 for host %q", host)
	}

	for _, host := range []string{
		"evil.example:7878",
		"other.tail1234.ts.net",
		"sub.sbagent.tail1234.ts.net",
		"bad.example",
		"sbagent.tail1234.ts.net:notaport",
		"[example.com]:443",
		"[sbagent.tail1234.ts.net]:443",
		"[not-an-ip]",
		"foo..bar",
		"sbagent.tail1234.ts.net..",
		"-bad.example",
		"bad-.example",
		"",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7878/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, "expected 403 for host %q", host)
	}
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
	require.Contains(t, body, `data-has-saved="true"`)

	_, emptyMux := newSettingsTest(t, &config.Config{SignalingURL: "wss://example.org"})
	require.NotContains(t, settingsPage(t, emptyMux), `data-has-saved="true"`)
}

func TestAuthRateLimiter_EvictsExpiredAndCapsSize(t *testing.T) {
	now := time.Now()
	l := newAuthRateLimiter()
	l.now = func() time.Time { return now }

	for i := 0; i < authMaxEntries; i++ {
		l.check(fmt.Sprintf("10.0.%d.%d", i/256, i%256), func() bool { return false })
	}
	require.Len(t, l.attempts, authMaxEntries)

	// One more IP evicts oldest while keeping map bounded.
	l.check("10.1.0.1", func() bool { return false })
	require.Len(t, l.attempts, authMaxEntries)

	// Advancing past window causes next fail to prune expired entries.
	now = now.Add(authWindow + time.Second)
	l.check("10.2.0.1", func() bool { return false })
	require.Len(t, l.attempts, 1)
}

func TestAuthRateLimiter_ConcurrentAttemptsDoNotExceedLimit(t *testing.T) {
	l := newAuthRateLimiter()
	const goroutines = 40
	var evals atomic.Int32
	var unauthorized atomic.Int32
	var rateLimited atomic.Int32

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			decision := l.check("198.51.100.55", func() bool {
				evals.Add(1)
				return false
			})
			switch decision {
			case authUnauthorized:
				unauthorized.Add(1)
			case authRateLimited:
				rateLimited.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	require.Equal(t, int32(authMaxFailures), evals.Load(), "password check must not run more than authMaxFailures times")
	require.Equal(t, int32(authMaxFailures-1), unauthorized.Load())
	require.Equal(t, int32(goroutines-(authMaxFailures-1)), rateLimited.Load())
}

func TestAuthMiddleware_ProxyClientIsolationAndAntiSpoofing(t *testing.T) {
	t.Setenv("UI_TRUST_LOOPBACK_PROXY", "true")
	ws, err := NewWebServer(nil, "127.0.0.1", 7878, "correct-password")
	require.NoError(t, err)

	h := ws.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Client A behind a loopback proxy (e.g. Tailscale Serve) exhausts its limit.
	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-For", "100.64.0.10")
		req.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i < authMaxFailures-1 {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	}

	// Client A cannot bypass lockout by prepending a spoofed X-Forwarded-For entry.
	spoofed := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofed.RemoteAddr = "127.0.0.1:54322"
	spoofed.Header.Set("X-Forwarded-For", "203.0.113.9, 100.64.0.10")
	spoofed.SetBasicAuth("admin", "correct-password")
	spoofedRec := httptest.NewRecorder()
	h.ServeHTTP(spoofedRec, spoofed)
	require.Equal(t, http.StatusTooManyRequests, spoofedRec.Code)

	// Multi-header X-Forwarded-For also uses the rightmost entry added by the local proxy.
	multi := httptest.NewRequest(http.MethodGet, "/", nil)
	multi.RemoteAddr = "127.0.0.1:54323"
	multi.Header.Add("X-Forwarded-For", "203.0.113.9")
	multi.Header.Add("X-Forwarded-For", "100.64.0.10")
	multi.SetBasicAuth("admin", "correct-password")
	multiRec := httptest.NewRecorder()
	h.ServeHTTP(multiRec, multi)
	require.Equal(t, http.StatusTooManyRequests, multiRec.Code)

	// Client B behind the same loopback proxy is unaffected by Client A's lockout.
	clientB := httptest.NewRequest(http.MethodGet, "/", nil)
	clientB.RemoteAddr = "127.0.0.1:54324"
	clientB.Header.Set("X-Forwarded-For", "100.64.0.11")
	clientB.SetBasicAuth("admin", "correct-password")
	clientBRec := httptest.NewRecorder()
	h.ServeHTTP(clientBRec, clientB)
	require.Equal(t, http.StatusOK, clientBRec.Code)

	// Non-loopback peer cannot bypass rate limiting by rotating X-Forwarded-For.
	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.20:54321"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i+1))
		req.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i < authMaxFailures-1 {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	}
}

func TestSaveSettings_RequiresNewKeyWhenChangingDestinationOrigin(t *testing.T) {
	cfg := &config.Config{
		SignalingURL: "wss://sig-a.example",
		APIKey:       "existing-sig-key",
		ImmichURL:    "https://immich-a.example",
		ImmichAPIKey: "existing-immich-key",
	}
	d, mux := newSettingsTest(t, cfg)

	// Changing origin without replacement key is rejected.
	rec := putSettings(mux, url.Values{"signaling_url": {"wss://sig-b.example"}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "wss://sig-a.example", d.cfg.SignalingURL)

	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-b.example"}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "https://immich-a.example", d.cfg.ImmichURL)

	// Changing origin with empty replacement key is rejected atomically.
	rec = putSettings(mux, url.Values{"signaling_url": {"wss://sig-b.example"}, "api_key": {""}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "wss://sig-a.example", d.cfg.SignalingURL)
	require.Equal(t, "existing-sig-key", d.cfg.APIKey)

	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-b.example"}, "immich_api_key": {""}}, "")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "https://immich-a.example", d.cfg.ImmichURL)
	require.Equal(t, "existing-immich-key", d.cfg.ImmichAPIKey)

	// Same-origin URL changes still work without a replacement key.
	rec = putSettings(mux, url.Values{"signaling_url": {"wss://sig-a.example/ws"}}, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "wss://sig-a.example/ws", d.cfg.SignalingURL)

	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-a.example/api"}}, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "https://immich-a.example/api", d.cfg.ImmichURL)

	// Atomic URL + replacement key updates succeed for both signaling and Immich.
	rec = putSettings(mux, url.Values{"signaling_url": {"wss://sig-b.example"}, "api_key": {"new-sig-key"}}, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "wss://sig-b.example", d.cfg.SignalingURL)
	require.Equal(t, "new-sig-key", d.cfg.APIKey)

	rec = putSettings(mux, url.Values{"immich_url": {"https://immich-b.example"}, "immich_api_key": {"new-immich-key"}}, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "https://immich-b.example", d.cfg.ImmichURL)
	require.Equal(t, "new-immich-key", d.cfg.ImmichAPIKey)
}

func TestHealthEndpoint_UnauthenticatedAndOK(t *testing.T) {
	ws, err := NewWebServer(nil, "127.0.0.1", 7878, "secret-password")
	require.NoError(t, err)

	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	handler := ws.authMiddleware(hostCheckMiddleware(mux, ws.allowedHosts))

	// GET /health succeeds without Authorization even when UI_PASSWORD is set.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7878/health", nil)
	req.Host = "127.0.0.1:7878"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"status":"ok"}`, rec.Body.String())

	// Non-GET requests to /health are rejected by the route method pattern.
	postReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7878/health", nil)
	postReq.Host = "127.0.0.1:7878"
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	require.Equal(t, http.StatusMethodNotAllowed, postRec.Code)
}

func TestNonLoopbackRequiresExplicitPlaintextOptIn(t *testing.T) {
	t.Setenv("UI_ALLOW_INSECURE_HTTP", "")
	ws, err := NewWebServer(nil, "0.0.0.0", -1, "secret")
	require.NoError(t, err)
	require.ErrorContains(t, ws.Start(t.Context()), "UI_ALLOW_INSECURE_HTTP")
}

func TestAdminFramePolicy(t *testing.T) {
	ws, err := NewWebServer(newMockDaemon(&config.Config{}), "127.0.0.1", 7878, "secret")
	require.NoError(t, err)
	h := ws.handler()
	for _, status := range []int{http.StatusUnauthorized, http.StatusOK} {
		req := httptest.NewRequest("GET", "http://localhost/settings", nil)
		if status == http.StatusOK {
			req.SetBasicAuth("admin", "secret")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code)
		require.Equal(t, "frame-ancestors 'none'", rec.Header().Get("Content-Security-Policy"))
		require.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	}
}

func TestLocalAuthIgnoresForwardedAddressesByDefault(t *testing.T) {
	t.Setenv("UI_TRUST_LOOPBACK_PROXY", "")
	ws, err := NewWebServer(nil, "127.0.0.1", 7878, "secret")
	require.NoError(t, err)
	h := ws.handler()
	for i := range authMaxFailures {
		req := httptest.NewRequest("GET", "http://localhost/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))
		req.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i == authMaxFailures-1 {
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
		} else {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		}
	}
}
