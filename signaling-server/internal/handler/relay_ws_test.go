package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/handler"
	"sharebridge/server/internal/relay"
)

func TestRelayWS_AgentAndBrowserPairAndForwardOpaqueBytes(t *testing.T) {
	// Setup registry with pending session
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		AccountID:    "acct-1",
		AgentID:      "agent-1",
		RelayAllowed: true,
		JTI:          "jti-1",
		ExpiresAt:    now.Add(relay.TokenLifetime),
	}, now)

	agentToken, _ := relay.SignAgentRelayJWT("secret", relay.AgentRelayClaims{SID: "sid-1", AgentID: "agent-1"}, now)
	browserToken, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID:              "sid-1",
		RelayAllowed:     true,
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-1"},
	}, now)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", handler.RelayWS(nil, reg, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	// Agent connects
	agentConn, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	defer agentConn.CloseNow()
	agentConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`))

	// Browser connects
	browserConn, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	defer browserConn.CloseNow()
	browserConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+browserToken+`"}`))

	// Browser sends ciphertext
	browserConn.Write(ctx, websocket.MessageBinary, []byte("ciphertext"))

	// Agent receives ciphertext
	typ, data, err := agentConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageBinary {
		t.Errorf("expected binary, got %v", typ)
	}
	if string(data) != "ciphertext" {
		t.Errorf("data = %q, want 'ciphertext'", data)
	}

	// Agent can still send back to browser after the normal pre-registration flow.
	agentConn.Write(ctx, websocket.MessageBinary, []byte("return-path"))
	typ, data, err = browserConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageBinary {
		t.Errorf("expected binary, got %v", typ)
	}
	if string(data) != "return-path" {
		t.Errorf("data = %q, want 'return-path'", data)
	}
}

func TestRelayWS_ForwardsOpaqueFrameLargerThanDefaultReadLimit(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-large",
		AccountID:    "acct-1",
		AgentID:      "agent-1",
		RelayAllowed: true,
		JTI:          "jti-large",
		ExpiresAt:    now.Add(relay.TokenLifetime),
	}, now)

	agentToken, _ := relay.SignAgentRelayJWT("secret", relay.AgentRelayClaims{SID: "sid-large", AgentID: "agent-1"}, now)
	browserToken, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID:              "sid-large",
		RelayAllowed:     true,
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-large"},
	}, now)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", handler.RelayWS(nil, reg, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	agentConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agentConn.CloseNow()
	agentConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`))

	browserConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.CloseNow()
	browserConn.SetReadLimit(128 * 1024)
	browserConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+browserToken+`"}`))

	largePayload := strings.Repeat("x", 5+65535)
	if err := agentConn.Write(ctx, websocket.MessageBinary, []byte(largePayload)); err != nil {
		t.Fatal(err)
	}

	typ, data, err := browserConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageBinary {
		t.Errorf("expected binary, got %v", typ)
	}
	if string(data) != largePayload {
		t.Errorf("large relay payload corrupted: got %d bytes, want %d", len(data), len(largePayload))
	}
	if err := agentConn.Write(ctx, websocket.MessageBinary, []byte(largePayload+"x")); err != nil {
		t.Fatal(err)
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 5*time.Second)
	defer cancelRead()
	if _, _, err := agentConn.Read(readCtx); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("oversized relay frame: %v", err)
	}
}

func TestRelayWS_RejectsReplayedBrowserJTI(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	reg.CreatePendingSession(relay.PendingSession{
		SID: "sid-2", AccountID: "acct-1", AgentID: "agent-1",
		RelayAllowed: true, JTI: "jti-2", ExpiresAt: now.Add(relay.TokenLifetime),
	}, now)

	token, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID: "sid-2", RelayAllowed: true, RegisteredClaims: jwt.RegisteredClaims{ID: "jti-2"},
	}, now)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", handler.RelayWS(nil, reg, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	// First connection succeeds
	first, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	defer first.CloseNow()
	first.Write(ctx, websocket.MessageText, []byte(`{"token":"`+token+`"}`))

	// Second connection should fail (replayed JTI)
	second, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	defer second.CloseNow()
	second.Write(ctx, websocket.MessageText, []byte(`{"token":"`+token+`"}`))

	_, _, err := second.Read(ctx)
	if err == nil {
		t.Error("expected error for replayed JTI")
	}
}

// Configure the package-level timeout before the server goroutine starts, and
// wait for upgraded handlers to exit before restoring it. httptest.Server.Close
// does not wait for hijacked WebSocket connections.
func newRelayTimeoutTestServer(t *testing.T, reg *relay.Registry, cfg *config.Config, timeout time.Duration, connections int) *httptest.Server {
	t.Helper()
	originalTimeout := handler.HelloTimeout()
	handler.SetHelloTimeout(timeout)
	t.Cleanup(func() { handler.SetHelloTimeout(originalTimeout) })
	done := make(chan struct{}, connections)
	t.Cleanup(func() {
		for range connections {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("relay WebSocket handler did not exit")
				return
			}
		}
	})
	relayHandler := handler.RelayWS(nil, reg, cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/relay", func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		relayHandler(w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestRelayWS_HelloTimeout(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	server := newRelayTimeoutTestServer(t, reg, cfg, 500*time.Millisecond, 1)

	ctx := context.Background()
	// Client connects but never sends hello
	conn, _, _ := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	defer conn.CloseNow()

	// Read should fail with timeout after helloTimeout
	testCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	_, _, err := conn.Read(testCtx)
	if err == nil {
		t.Error("expected error due to hello timeout")
	}
}

func TestRelayWS_ProxySessionOutlivesHelloTimeout(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-3",
		AccountID:    "acct-1",
		AgentID:      "agent-1",
		RelayAllowed: true,
		JTI:          "jti-3",
		ExpiresAt:    now.Add(relay.TokenLifetime),
	}, now)

	agentToken, _ := relay.SignAgentRelayJWT("secret", relay.AgentRelayClaims{SID: "sid-3", AgentID: "agent-1"}, now)
	browserToken, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID:              "sid-3",
		RelayAllowed:     true,
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-3"},
	}, now)

	server := newRelayTimeoutTestServer(t, reg, cfg, 100*time.Millisecond, 2)

	ctx := context.Background()
	agentConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agentConn.CloseNow()
	agentConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`))

	browserConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.CloseNow()
	browserConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+browserToken+`"}`))

	time.Sleep(250 * time.Millisecond)

	browserConn.Write(ctx, websocket.MessageBinary, []byte("after-timeout"))
	typ, data, err := agentConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageBinary {
		t.Errorf("expected binary, got %v", typ)
	}
	if string(data) != "after-timeout" {
		t.Errorf("data = %q, want 'after-timeout'", data)
	}
}

func TestRelayWS_RejectsReplayedAgentToken(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	reg.CreatePendingSession(relay.PendingSession{
		SID: "sid-agent-replay", AccountID: "acct-1", AgentID: "agent-1",
		RelayAllowed: true, JTI: "jti-agent-replay", ExpiresAt: now.Add(relay.TokenLifetime),
	}, now)

	agentToken, _ := relay.SignAgentRelayJWT("secret", relay.AgentRelayClaims{SID: "sid-agent-replay", AgentID: "agent-1"}, now)
	browserToken, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID: "sid-agent-replay", RelayAllowed: true, RegisteredClaims: jwt.RegisteredClaims{ID: "jti-agent-replay"},
	}, now)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", handler.RelayWS(nil, reg, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	first, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.CloseNow()
	if err := first.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`)); err != nil {
		t.Fatal(err)
	}

	browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.CloseNow()
	if err := browser.Write(ctx, websocket.MessageText, []byte(`{"token":"`+browserToken+`"}`)); err != nil {
		t.Fatal(err)
	}

	// Prove the first agent socket is bound and active before replaying its token.
	if err := browser.Write(ctx, websocket.MessageBinary, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := first.Read(ctx); err != nil || string(data) != "ping" {
		t.Fatalf("first agent read = (%q, %v), want ('ping', nil)", data, err)
	}

	second, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.CloseNow()
	if err := second.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`)); err != nil {
		t.Fatal(err)
	}

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, err = second.Read(readCtx)
	if err == nil {
		t.Fatal("expected error for replayed agent token")
	}
	if status := websocket.CloseStatus(err); status != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %v, want %v", status, websocket.StatusPolicyViolation)
	}

	// Original pair remains usable after the rejected replay attempt.
	if err := browser.Write(ctx, websocket.MessageBinary, []byte("still-open")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := first.Read(readCtx); err != nil || string(data) != "still-open" {
		t.Fatalf("first agent read after replay = (%q, %v), want ('still-open', nil)", data, err)
	}
}

func TestRelayWS_ClosesSessionWhenSharedQuotaExceeded(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"

	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:          "sid-quota-stop",
		AccountID:    "acct-quota-stop",
		AgentID:      "agent-1",
		RelayAllowed: true,
		JTI:          "jti-quota-stop",
		ExpiresAt:    now.Add(relay.TokenLifetime),
	}, 10, 0, periodEnd, now); err != nil {
		t.Fatal(err)
	}

	agentToken, _ := relay.SignAgentRelayJWT("secret", relay.AgentRelayClaims{SID: "sid-quota-stop", AgentID: "agent-1"}, now)
	browserToken, _ := relay.SignBrowserPolicyJWT("secret", relay.BrowserPolicyClaims{
		SID:              "sid-quota-stop",
		RelayAllowed:     true,
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-quota-stop"},
	}, now)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", handler.RelayWS(nil, reg, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	agentConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agentConn.CloseNow()
	agentConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+agentToken+`"}`))

	browserConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/relay", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.CloseNow()
	browserConn.Write(ctx, websocket.MessageText, []byte(`{"token":"`+browserToken+`"}`))

	if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := agentConn.Read(ctx); err != nil || string(data) != "1234567890" {
		t.Fatalf("first frame read = (%q, %v), want ('1234567890', nil)", data, err)
	}

	if err := browserConn.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, _, err := browserConn.Read(readCtx); err == nil {
		t.Fatal("expected relay connection to close when quota is exceeded")
	}
}
