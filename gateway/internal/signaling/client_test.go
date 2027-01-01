package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newRegisterShareTestServer(t *testing.T, handle func(t *testing.T, raw []byte) []byte) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, _, err = conn.Read(ctx) // hello
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}

		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read message: %v", err)
		}

		resp := handle(t, raw)
		if len(resp) > 0 {
			if err := conn.Write(ctx, websocket.MessageText, resp); err != nil {
				t.Fatalf("Write response: %v", err)
			}
		}
	}))
}

func TestRegisterShare_IncludesImmichMetadata(t *testing.T) {
	server := newRegisterShareTestServer(t, func(t *testing.T, raw []byte) []byte {
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("Unmarshal register_share: %v", err)
		}
		if got["type"] != "register_share" {
			t.Fatalf("type = %v, want register_share", got["type"])
		}
		if got["share_type"] != "immich" {
			t.Fatalf("share_type = %v, want immich", got["share_type"])
		}
		if got["code"] != "ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ" {
			t.Fatalf("code = %v, want ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ", got["code"])
		}
		if got["share_url"] != "immich://ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ" {
			t.Fatalf("share_url = %v, want immich://ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ", got["share_url"])
		}
		if got["expires_at"] != "2030-01-01T00:00:00Z" {
			t.Errorf("unexpected expiry: %v", got["expires_at"])
		}
		if got["is_password_protected"] != true {
			t.Fatalf("is_password_protected = %v, want true", got["is_password_protected"])
		}
		if got["relay_only"] != true {
			t.Fatalf("relay_only = %v, want true", got["relay_only"])
		}
		if got["relay_static_pub"] != "04abcd" {
			t.Fatalf("relay_static_pub = %v, want 04abcd", got["relay_static_pub"])
		}
		return []byte(`{"type":"share_registered","code":"ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ"}`)
	})
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(context.Background())

	opts := RegisterShareOptions{
		ShareURL:            "immich://ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ",
		PreferredCode:       "ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ",
		ShareType:           "immich",
		IsPasswordProtected: true,
		ExpiresAt:           time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		RelayOnly:           true,
		RelayStaticPub:      "04abcd",
	}
	code, _, err := client.RegisterShareWithOptions(context.Background(), opts)
	if err != nil {
		t.Fatalf("RegisterShareWithOptions: %v", err)
	}
	if code != opts.PreferredCode {
		t.Fatalf("code = %q, want %q", code, opts.PreferredCode)
	}
}

func TestRegisterShare_OmitsFalseImmichPasswordProtected(t *testing.T) {
	server := newRegisterShareTestServer(t, func(t *testing.T, raw []byte) []byte {
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("Unmarshal register_share: %v", err)
		}
		if _, ok := got["is_password_protected"]; ok {
			t.Fatalf("is_password_protected should be omitted when false: %s", string(raw))
		}
		return []byte(`{"type":"share_registered","code":"IMMICHNOPASS"}`)
	})
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(context.Background())

	_, _, err := client.RegisterShareWithOptions(context.Background(), RegisterShareOptions{
		ShareURL:      "immich://IMMICHNOPASS",
		PreferredCode: "IMMICHNOPASS",
		ShareType:     "immich",
	})
	if err != nil {
		t.Fatalf("RegisterShareWithOptions: %v", err)
	}
}

func TestRegisterShareWithOptions_RejectsConcurrentRegistration(t *testing.T) {
	firstReceived := make(chan struct{})
	releaseServer := make(chan struct{})
	defer close(releaseServer)
	var registerMessages atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, _, err = conn.Read(ctx) // hello
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}

		_, _, err = conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read first register_share: %v", err)
		}
		registerMessages.Add(1)
		close(firstReceived)

		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
				registerMessages.Add(1)
			}
		}()

		<-releaseServer
		_ = conn.CloseNow()
		<-readDone
	}))
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(context.Background())

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := client.RegisterShareWithOptions(firstCtx, RegisterShareOptions{
			ShareURL:      "immich://FIRST",
			PreferredCode: "FIRST",
			ShareType:     "immich",
		})
		firstDone <- err
	}()

	<-firstReceived

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelSecond()
	_, _, secondErr := client.RegisterShareWithOptions(secondCtx, RegisterShareOptions{
		ShareURL:      "immich://SECOND",
		PreferredCode: "SECOND",
		ShareType:     "immich",
	})
	time.Sleep(250 * time.Millisecond)

	cancelFirst()
	firstErr := <-firstDone

	if secondErr == nil || secondErr.Error() != "registration already in progress" {
		t.Fatalf("second RegisterShareWithOptions error = %v, want registration already in progress", secondErr)
	}
	if got := registerMessages.Load(); got != 1 {
		t.Fatalf("register message count = %d, want 1", got)
	}
	if !errors.Is(firstErr, context.Canceled) {
		t.Fatalf("first RegisterShareWithOptions error = %v, want context canceled", firstErr)
	}
}

func TestUnregisterShare_SendsMessage(t *testing.T) {
	server := newRegisterShareTestServer(t, func(t *testing.T, raw []byte) []byte {
		want := `{"type":"unregister_share","code":"IMMICHDEL1"}`
		var gotJSON, wantJSON map[string]any
		if err := json.Unmarshal(raw, &gotJSON); err != nil {
			t.Fatalf("Unmarshal unregister_share: %v", err)
		}
		if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
			t.Fatalf("Unmarshal want: %v", err)
		}
		if gotJSON["type"] != wantJSON["type"] || gotJSON["code"] != wantJSON["code"] {
			t.Fatalf("unregister_share = %s, want %s", string(raw), want)
		}
		return []byte(`{"type":"share_unregistered","code":"IMMICHDEL1"}`)
	})
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(ctx)
	if err := client.UnregisterShare(ctx, "IMMICHDEL1"); err != nil {
		t.Fatalf("UnregisterShare: %v", err)
	}
}

func TestUnregisterShare_ReturnsServerError(t *testing.T) {
	server := newRegisterShareTestServer(t, func(t *testing.T, raw []byte) []byte {
		return []byte(`{"type":"error","message":"database error"}`)
	})
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(ctx)
	err := client.UnregisterShare(ctx, "IMMICHDEL1")
	if err == nil || !strings.Contains(err.Error(), "database error") {
		t.Fatalf("UnregisterShare error = %v, want server error containing database error", err)
	}
}

func TestConnect_SanitizesAPIKeyInDialError(t *testing.T) {
	const sentinel = "sk_super_secret_sentinel_123"
	raw := &url.Error{
		Op:  "Get",
		URL: "wss://sharebridge.test/ws/gateway?api_key=" + sentinel,
		Err: context.DeadlineExceeded,
	}
	sanitized := sanitizeDialError(raw, sentinel)
	if strings.Contains(sanitized.Error(), sentinel) {
		t.Fatalf("sanitized error leaked API key: %v", sanitized)
	}
	if !errors.Is(sanitized, context.DeadlineExceeded) {
		t.Fatalf("sanitized error lost wrapped cause: %v", sanitized)
	}

	// End-to-end dial failure against an immediately canceled context.
	client := New("ws://127.0.0.1:1", sentinel, "gateway-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := client.Connect(ctx)
	if err == nil {
		t.Fatal("expected Connect to fail with canceled context")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("Connect error leaked API key: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect error lost context.Canceled cause: %v", err)
	}
}

func TestConnect_SendsBearerHeaderNotQueryParam(t *testing.T) {
	const sentinel = "sk_header_sentinel_999"
	gotAuth := make(chan string, 1)
	gotQuery := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth <- r.Header.Get("Authorization")
		gotQuery <- r.URL.RawQuery
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("Accept: %v", err)
			return
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(r.Context())
	}))
	defer server.Close()

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), sentinel, "gateway-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	client.Close()

	if auth := <-gotAuth; auth != "Bearer "+sentinel {
		t.Fatalf("Authorization header = %q, want %q", auth, "Bearer "+sentinel)
	}
	if query := <-gotQuery; strings.Contains(query, "api_key") || strings.Contains(query, sentinel) {
		t.Fatalf("query string leaked api_key: %q", query)
	}
}

func TestConnect_RejectsRedirect(t *testing.T) {
	const sentinel = "sk_redirect_sentinel_777"
	var targetHit atomic.Bool

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit.Store(true)
		http.Error(w, "unexpected redirect", http.StatusTeapot)
	}))
	defer target.Close()

	redirecter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/ws/gateway", http.StatusTemporaryRedirect)
	}))
	defer redirecter.Close()

	client := New("ws"+strings.TrimPrefix(redirecter.URL, "http"), sentinel, "gateway-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.Connect(ctx)
	if err == nil {
		t.Fatal("expected Connect to fail on redirect")
	}
	if targetHit.Load() {
		t.Fatal("Connect followed redirect and could leak Authorization header")
	}
}

func TestRegisterShare_IncludesRelayStaticPub(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, helloBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}
		var hello map[string]any
		if err := json.Unmarshal(helloBytes, &hello); err != nil {
			t.Fatalf("Unmarshal hello: %v", err)
		}

		_, registerBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read register_share: %v", err)
		}
		if err := json.Unmarshal(registerBytes, &payload); err != nil {
			t.Fatalf("Unmarshal register_share: %v", err)
		}

		resp, _ := json.Marshal(map[string]any{
			"type": "share_registered",
			"code": "SHARE1234",
		})
		_ = conn.Write(ctx, websocket.MessageText, resp)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	client := New(wsURL, "key", "gateway-1")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- client.Listen(ctx) }()

	_, _, err := client.RegisterShare(ctx, "https://example.com/s/abc", "", false, "04abcd")
	if err != nil {
		t.Fatalf("RegisterShare: %v", err)
	}

	if got := payload["relay_static_pub"]; got != "04abcd" {
		t.Fatalf("relay_static_pub = %v, want 04abcd", got)
	}
}

func TestRegisterShare_OmitsEmptyRelayStaticPub(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, helloBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}
		var hello map[string]any
		if err := json.Unmarshal(helloBytes, &hello); err != nil {
			t.Fatalf("Unmarshal hello: %v", err)
		}

		_, registerBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read register_share: %v", err)
		}
		if err := json.Unmarshal(registerBytes, &payload); err != nil {
			t.Fatalf("Unmarshal register_share: %v", err)
		}

		resp, _ := json.Marshal(map[string]any{
			"type": "share_registered",
			"code": "SHARE5678",
		})
		_ = conn.Write(ctx, websocket.MessageText, resp)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	client := New(wsURL, "key", "gateway-2")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- client.Listen(ctx) }()

	// Call with empty relayStaticPub
	_, _, err := client.RegisterShare(ctx, "https://example.com/s/xyz", "", false, "")
	if err != nil {
		t.Fatalf("RegisterShare: %v", err)
	}

	// Verify relay_static_pub is NOT in the payload
	if _, exists := payload["relay_static_pub"]; exists {
		t.Fatalf("relay_static_pub should be omitted when empty, but was present in payload")
	}
}

func TestRelayWebSocketURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "wss://sharebridge.app", want: "wss://sharebridge.app/ws/relay"},
		{in: "ws://localhost:8787", want: "ws://localhost:8787/ws/relay"},
		{in: "https://sharebridge.app", want: "wss://sharebridge.app/ws/relay"},
		{in: "http://localhost:8787", want: "ws://localhost:8787/ws/relay"},
		{in: "wss://sharebridge.app/some/path?query=1", want: "wss://sharebridge.app/ws/relay"},
	}

	for _, tc := range cases {
		if got := RelayWebSocketURL(tc.in); got != tc.want {
			t.Fatalf("RelayWebSocketURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestListen_ParsesRelayPrepare(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, _, _ = conn.Read(ctx) // hello

		payload, _ := json.Marshal(map[string]any{
			"type":       "relay_prepare",
			"sid":        "sid-123",
			"code":       "SHARE123",
			"expires_at": "2026-04-19T12:00:00Z",
			"relay_jwt":  "relay.jwt.token",
		})
		_ = conn.Write(ctx, websocket.MessageText, payload)
		<-ctx.Done()
	}))
	defer server.Close()

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), "key", "gateway-1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	got := make(chan Message, 1)
	client.SetOnMessage(func(msg Message) {
		if msg.Type == "relay_prepare" {
			got <- msg
		}
	})

	go client.Listen(ctx)

	msg := <-got
	if msg.SID != "sid-123" || msg.Code != "SHARE123" || msg.RelayJWT != "relay.jwt.token" || msg.ExpiresAt != "2026-04-19T12:00:00Z" {
		t.Fatalf("relay_prepare parsed incorrectly: %+v", msg)
	}
}

func TestRegisterShareWithOptions_UnblocksOnDisconnect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil { // hello
			t.Fatalf("Read hello: %v", err)
		}
		if _, _, err := conn.Read(ctx); err != nil { // register_share
			t.Fatalf("Read register_share: %v", err)
		}
		// Close without sending share_registered.
		_ = conn.Close(websocket.StatusGoingAway, "server restarting")
	}))
	defer server.Close()

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), "key", "gateway-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	listenDone := make(chan error, 1)
	go func() { listenDone <- client.Listen(ctx) }()

	start := time.Now()
	_, _, err := client.RegisterShareWithOptions(ctx, RegisterShareOptions{
		ShareURL:      "immich://DROPME",
		PreferredCode: "DROPME",
		ShareType:     "immich",
	})
	if err == nil {
		t.Fatal("expected error when connection drops mid-registration")
	}
	if !strings.Contains(err.Error(), "connection closed") {
		t.Fatalf("error = %v, want connection closed", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RegisterShareWithOptions took %s to unblock, want < 2s", elapsed)
	}
	if listenErr := <-listenDone; listenErr == nil {
		t.Fatal("expected Listen to return disconnect error")
	}
}

func TestListen_ClosesOnPingFailure(t *testing.T) {
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		// Read hello, then stop reading so pong frames are never sent.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		<-release
	}))
	defer server.Close()
	defer close(release)

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), "key", "gateway-1")
	client.pingInterval = 25 * time.Millisecond
	client.pingTimeout = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	err := client.Listen(ctx)
	if err == nil {
		t.Fatal("expected Listen to return error after ping timeout")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Listen timed out waiting for outer ctx instead of closing on ping failure: %v", err)
	}
}

func TestConnect_ReconnectsSafely(t *testing.T) {
	var connCount atomic.Int32
	dropFirst := make(chan struct{})
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connCount.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept conn %d: %v", n, err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, helloBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read hello conn %d: %v", n, err)
		}
		var hello map[string]any
		if err := json.Unmarshal(helloBytes, &hello); err != nil {
			t.Fatalf("Unmarshal hello conn %d: %v", n, err)
		}
		if hello["type"] != "hello" {
			t.Fatalf("first message on conn %d was %v, want hello", n, hello["type"])
		}

		if n == 1 {
			<-dropFirst
			_ = conn.Close(websocket.StatusGoingAway, "bye")
			return
		}

		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome"}`))
		_, regBytes, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var reg map[string]any
		if json.Unmarshal(regBytes, &reg) == nil && reg["type"] == "register_share" {
			_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"share_registered","code":"RECONN01","reconnected":true}`))
		}
		<-release
	}))
	defer server.Close()
	defer close(release)

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), "key", "gateway-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	welcomes := make(chan struct{}, 2)
	client.SetOnMessage(func(msg Message) {
		if msg.Type == "welcome" {
			welcomes <- struct{}{}
		}
	})

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("initial Connect: %v", err)
	}
	listenErr := make(chan error, 1)
	go func() { listenErr <- client.Listen(ctx) }()

	close(dropFirst)
	if err := <-listenErr; err == nil {
		t.Fatal("expected first Listen to return error on disconnect")
	}

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("reconnect Connect: %v", err)
	}
	go func() { _ = client.Listen(ctx) }()

	select {
	case <-welcomes:
	case <-ctx.Done():
		t.Fatal("timed out waiting for welcome after reconnect")
	}

	code, reconnected, err := client.RegisterShareWithOptions(ctx, RegisterShareOptions{
		ShareURL:      "immich://RECONN01",
		PreferredCode: "RECONN01",
		ShareType:     "immich",
	})
	if err != nil {
		t.Fatalf("RegisterShareWithOptions after reconnect: %v", err)
	}
	if code != "RECONN01" || !reconnected {
		t.Fatalf("got code=%q reconnected=%v, want RECONN01 true", code, reconnected)
	}
}

func TestRegisterShareWithOptions_RejectsMismatchedCode(t *testing.T) {
	server := newRegisterShareTestServer(t, func(t *testing.T, raw []byte) []byte {
		return []byte(`{"type":"share_registered","code":"WRONG123"}`)
	})
	defer server.Close()

	client := New(strings.Replace(server.URL, "http://", "ws://", 1), "api", "gateway")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	go client.Listen(ctx)

	_, _, err := client.RegisterShareWithOptions(ctx, RegisterShareOptions{
		ShareURL:      "immich://WANTED12",
		PreferredCode: "WANTED12",
		ShareType:     "immich",
	})
	if err == nil {
		t.Fatal("expected error for mismatched share code")
	}
	if !strings.Contains(err.Error(), "WRONG123") || !strings.Contains(err.Error(), "WANTED12") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSendAndWait_ClosesConnOnTimeoutToPreventStaleReply(t *testing.T) {
	firstReqReceived := make(chan struct{})
	releaseLateReply := make(chan struct{})
	defer close(releaseLateReply)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil { // hello
			return
		}
		if _, _, err := conn.Read(ctx); err != nil { // first register_share
			return
		}
		close(firstReqReceived)

		<-releaseLateReply
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"share_registered","code":"SAME0001"}`))
	}))
	defer server.Close()

	client := New("ws"+strings.TrimPrefix(server.URL, "http"), "api", "gateway")
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	listenErr := make(chan error, 1)
	go func() { listenErr <- client.Listen(context.Background()) }()

	firstCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstErrCh := make(chan error, 1)
	go func() {
		_, _, err := client.RegisterShareWithOptions(firstCtx, RegisterShareOptions{
			ShareURL:      "immich://SAME0001",
			PreferredCode: "SAME0001",
			ShareType:     "immich",
		})
		firstErrCh <- err
	}()

	select {
	case <-firstReqReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("server never received first register_share")
	}

	cancel()
	select {
	case err := <-firstErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first RegisterShareWithOptions err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first RegisterShareWithOptions did not return after cancel")
	}

	// Listen must exit because sendAndWait closed the socket on timeout.
	select {
	case err := <-listenErr:
		if err == nil {
			t.Fatal("expected Listen to return error after timeout closed connection")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not exit after sendAndWait timed out")
	}

	// A follow-up same-code request on the client must fail as not connected
	// instead of consuming a delayed reply from the timed-out request.
	_, _, err := client.RegisterShareWithOptions(context.Background(), RegisterShareOptions{
		ShareURL:      "immich://SAME0001",
		PreferredCode: "SAME0001",
		ShareType:     "immich",
	})
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("second RegisterShareWithOptions err = %v, want not connected", err)
	}
}
