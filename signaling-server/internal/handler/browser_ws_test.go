package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/hub"
	"sharebridge/server/internal/middleware"
	"sharebridge/server/internal/relay"
	"sharebridge/server/migrations"
)

func extractJSONField(t *testing.T, data []byte, key string) string {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload))
	value, ok := payload[key].(string)
	require.True(t, ok, "expected string field %q in payload %s", key, string(data))
	return value
}

func setupBrowserTestApp(t *testing.T) (core.App, func()) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)

	// Bootstrap the app and run system migrations
	err = testApp.Bootstrap()
	require.NoError(t, err)
	err = testApp.RunSystemMigrations()
	require.NoError(t, err)

	// Run our custom migrations
	err = migrations.CreateCollections(testApp)
	require.NoError(t, err)

	cleanup := func() { testApp.Cleanup() }
	return testApp, cleanup
}

func setupBrowserWSTest(t *testing.T) (core.App, string, func()) {
	t.Helper()

	testApp, appCleanup := setupAgentTestApp(t)
	h := hub.New()
	cfg := config.Load()
	reg := relay.NewRegistry(2 * time.Second)

	authMiddleware := middleware.APIKeyAuth(testApp)
	agentHandler := AgentWS(testApp, h, reg, cfg)
	mux := http.NewServeMux()
	mux.Handle("/ws/agent", authMiddleware(http.HandlerFunc(agentHandler)))
	mux.Handle("/ws/client", http.HandlerFunc(BrowserWS(testApp, h, cfg)))

	server := httptest.NewServer(mux)
	cleanup := func() {
		server.Close()
		appCleanup()
	}
	return testApp, server.URL, cleanup
}

func dialBrowser(t *testing.T, serverURL, sessionCode string) *websocket.Conn {
	t.Helper()

	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/client?session="+sessionCode, nil)
	require.NoError(t, err)
	return conn
}

func createTestAccountWithQuota(app core.App, email string, quotaGB float64, usageGB float64) (*core.Record, error) {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	periodEnd := now.AddDate(0, 1, 0) // 1 month from now

	user := core.NewRecord(usersCol)
	user.SetEmail(email)
	user.SetPassword("testpassword123")
	user.SetVerified(true)
	user.Set("relay_quota_gb", quotaGB)
	user.Set("current_period_usage_gb", usageGB)
	user.Set("quota_period_start", now)
	user.Set("quota_period_end", periodEnd)
	if err := app.Save(user); err != nil {
		return nil, err
	}
	return user, nil
}

func createTestAPIKeyForUser(app core.App, userID string, secret string) (*core.Record, error) {
	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	if err != nil {
		return nil, err
	}

	// Save first to get the record ID, then hash fullKey = record.Id + "." + secret.
	// This matches the production CreateAPIKey handler.
	record := core.NewRecord(apiKeysCol)
	record.Set("account_id", userID)
	record.Set("is_active", true)
	record.Set("label", "test key")
	if err := app.Save(record); err != nil {
		return nil, err
	}

	fullKey := record.Id + "." + secret
	hash, err := bcrypt.GenerateFromPassword([]byte(fullKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	record.Set("key_hash", string(hash))
	if err := app.Save(record); err != nil {
		return nil, err
	}
	return record, nil
}

func createTestSessionWithAPIKey(app core.App, apiKeyID, agentID, code string) (*core.Record, error) {
	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	if err != nil {
		return nil, err
	}

	record := core.NewRecord(sessionsCol)
	record.Set("code", code)
	record.Set("api_key_id", apiKeyID)
	record.Set("agent_id", agentID)

	if err := app.Save(record); err != nil {
		return nil, err
	}
	return record, nil
}

func TestCheckRelayQuota_Exceeded(t *testing.T) {
	app, cleanup := setupBrowserTestApp(t)
	defer cleanup()

	// Create test user with exceeded quota (5 GB limit, 6 GB used)
	user, err := createTestAccountWithQuota(app, "test@example.com", 5.0, 6.0)
	require.NoError(t, err)

	apiKey, err := createTestAPIKeyForUser(app, user.Id, "testsecret")
	require.NoError(t, err)

	_, err = createTestSessionWithAPIKey(app, apiKey.Id, "test-agent", "EXCEEDED01")
	require.NoError(t, err)

	// Get the user record and check quota
	accountRecord, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)

	exceeded, periodEnd := checkRelayQuota(accountRecord)
	assert.True(t, exceeded, "Quota should be exceeded when usage (6GB) >= limit (5GB)")
	assert.True(t, periodEnd.After(time.Now()), "Period end should be in the future")
}

func TestCheckRelayQuota_NotExceeded(t *testing.T) {
	app, cleanup := setupBrowserTestApp(t)
	defer cleanup()

	// Create test user with available quota (10 GB limit, 5 GB used)
	user, err := createTestAccountWithQuota(app, "test2@example.com", 10.0, 5.0)
	require.NoError(t, err)

	apiKey, err := createTestAPIKeyForUser(app, user.Id, "testsecret2")
	require.NoError(t, err)

	_, err = createTestSessionWithAPIKey(app, apiKey.Id, "test-agent-2", "NOTEXCEED01")
	require.NoError(t, err)

	// Get the user record and check quota
	accountRecord, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)

	exceeded, periodEnd := checkRelayQuota(accountRecord)
	assert.False(t, exceeded, "Quota should NOT be exceeded when usage (5GB) < limit (10GB)")
	assert.True(t, periodEnd.After(time.Now()), "Period end should be in the future")
}

func setupQuotaBrowserSession(t *testing.T, email string, quotaGB, usageGB float64, agentID, code string, configure func(*core.Record)) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	app, serverURL, cleanup := setupBrowserWSTest(t)
	t.Cleanup(cleanup)

	user, err := createTestAccountWithQuota(app, email, quotaGB, usageGB)
	require.NoError(t, err)
	apiKey, err := createTestAPIKeyForUser(app, user.Id, "secret")
	require.NoError(t, err)
	session, err := createTestSessionWithAPIKey(app, apiKey.Id, agentID, code)
	require.NoError(t, err)
	if configure != nil {
		configure(session)
		require.NoError(t, app.Save(session))
	}

	ctx := context.Background()
	agentConn := dialAgentAndHello(t, serverURL, apiKey.Id+".secret", agentID)
	t.Cleanup(func() { agentConn.CloseNow() })
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","share_url":"ocs://test.com","code":"`+code+`"}`)))
	_, data, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"type":"share_registered"`)

	browserConn := dialBrowser(t, serverURL, code)
	t.Cleanup(func() { browserConn.CloseNow() })
	return agentConn, browserConn
}

func TestBrowserWS_QuotaExceeded_SendsSTUNOnly(t *testing.T) {
	_, conn := setupQuotaBrowserSession(t, "quotauser@example.com", 5.0, 6.0, "quota-agent", "QUOTA001", nil)
	_, data, err := conn.Read(context.Background())
	require.NoError(t, err)

	assert.Contains(t, string(data), `"type":"ice_config"`)
	assert.Contains(t, string(data), `"ice_servers"`)
	assert.Contains(t, string(data), `"relay_quota_exceeded"`)
}

func TestBrowserWS_QuotaNotExceeded_SendsSTUNOnlyICE(t *testing.T) {
	_, conn := setupQuotaBrowserSession(t, "normaluser@example.com", 100.0, 5.0, "normal-agent", "NORMAL001", nil)
	_, data, err := conn.Read(context.Background())
	require.NoError(t, err)

	assert.Contains(t, string(data), `"type":"ice_config"`)
	assert.Contains(t, string(data), `"ice_servers"`)
	assert.NotContains(t, string(data), `"relay_quota_exceeded"`)
	assert.NotContains(t, string(data), `"username"`)
	assert.NotContains(t, string(data), `"credential"`)
}

func TestBrowserWS_DirectFlowStillSendsICEConfigFirst(t *testing.T) {
	_, browserConn := setupQuotaBrowserSession(t, "direct@example.com", 50.0, 0.0, "agent-direct", "DIRECT001", nil)
	_, firstMsg, err := browserConn.Read(context.Background())
	require.NoError(t, err)
	assert.Contains(t, string(firstMsg), `"type":"ice_config"`)
}

func TestBrowserWS_RelayOnlyAnnotatesIceConfig(t *testing.T) {
	agentConn, browserConn := setupQuotaBrowserSession(t, "relayonly@example.com", 50.0, 0.0, "agent-relayonly", "RELAYONLY1", func(s *core.Record) {
		s.Set("relay_only", true)
	})
	ctx := context.Background()

	_, firstMsg, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(firstMsg), `"type":"ice_config"`)
	assert.Contains(t, string(firstMsg), `"relay_only":true`)

	_, knockMsg, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(knockMsg), `"type":"knock"`)
	assert.Contains(t, string(knockMsg), `"code":"RELAYONLY1"`)

	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonce","conn_id":"`+extractJSONField(t, knockMsg, "conn_id")+`","value":"relaynonce","has_password":false}`)))

	_, nonceMsg, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(nonceMsg), `"type":"nonce"`)
	assert.Contains(t, string(nonceMsg), `"value":"relaynonce"`)
}

func TestBrowserWS_IceConfigIsStunOnly(t *testing.T) {
	_, browserConn := setupQuotaBrowserSession(t, "stunonly@example.com", 50.0, 0.0, "agent-stunonly", "STUNONLY1", nil)
	_, firstMsg, err := browserConn.Read(context.Background())
	require.NoError(t, err)

	assert.Contains(t, string(firstMsg), `"type":"ice_config"`)
	assert.Contains(t, string(firstMsg), `"ice_servers"`)
	assert.NotContains(t, string(firstMsg), `"username"`)
	assert.NotContains(t, string(firstMsg), `"credential"`)
}

func TestBrowserWS_KnockSurvivesRequestContextCancellation(t *testing.T) {
	app, cleanup := setupBrowserTestApp(t)
	defer cleanup()

	user, err := createTestAccountWithQuota(app, "ctxcancel@example.com", 50.0, 0.0)
	require.NoError(t, err)
	apiKey, err := createTestAPIKeyForUser(app, user.Id, "ctxcancelsecret")
	require.NoError(t, err)
	_, err = createTestSessionWithAPIKey(app, apiKey.Id, "agent-ctxcancel", "CTXCANCEL1")
	require.NoError(t, err)

	h := hub.New()
	cfg := config.Load()
	reg := relay.NewRegistry(2 * time.Second)
	browserHandler := BrowserWS(app, h, cfg)
	mux := http.NewServeMux()
	mux.Handle("/ws/agent", middleware.APIKeyAuth(app)(http.HandlerFunc(AgentWS(app, h, reg, cfg))))
	mux.Handle("/ws/client", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		r = r.WithContext(ctx)
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		browserHandler(w, r)
	}))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	agentConn := dialAgentAndHello(t, server.URL, apiKey.Id+".ctxcancelsecret", "agent-ctxcancel")
	defer agentConn.CloseNow()
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"CTXCANCEL1"}`)))
	_, _, err = agentConn.Read(ctx)
	require.NoError(t, err)

	browserConn := dialBrowser(t, server.URL, "CTXCANCEL1")
	defer browserConn.CloseNow()
	_, _, err = browserConn.Read(ctx) // ice_config
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, knockMsg, err := agentConn.Read(readCtx)
	require.NoError(t, err)
	assert.Contains(t, string(knockMsg), `"type":"knock"`)
	assert.Contains(t, string(knockMsg), `"code":"CTXCANCEL1"`)
}

func TestBrowserWS_RelayOnlyStillEmitsIceConfigAndInitiatesNonceChallenge(t *testing.T) {
	agentConn, browserConn := setupQuotaBrowserSession(t, "relayonlychallenge@example.com", 50.0, 0.0, "agent-relayonly-challenge", "RELAYONLYCHAL", func(s *core.Record) {
		s.Set("relay_only", true)
		s.Set("password", "testpass123")
	})
	ctx := context.Background()

	_, firstMsg, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(firstMsg), `"type":"ice_config"`)
	assert.Contains(t, string(firstMsg), `"relay_only":true`)

	_, knockMsg, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(knockMsg), `"type":"knock"`)

	connID := extractJSONField(t, knockMsg, "conn_id")
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonce","conn_id":"`+connID+`","value":"testnonce123","has_password":true}`)))

	_, nonceMsg, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(nonceMsg), `"type":"nonce"`)
	assert.Contains(t, string(nonceMsg), `"has_password":true`)
}

func TestBrowserWS_ImmichPasswordSubmitReturnsRelayPolicyAfterAuthOK(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-immich-auth-ok")
	defer agentConn.CloseNow()

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"IMMICHAUTH2","share_type":"immich","is_password_protected":true,"relay_only":false,"relay_static_pub":"04abcd"}`)))
	_, _, err := agentConn.Read(context.Background())
	require.NoError(t, err)

	browserConn := dialBrowser(t, serverURL, "IMMICHAUTH2")
	defer browserConn.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	iceConfig := readOwnershipMessage(t, ctx, browserConn)
	require.Equal(t, "ice_config", iceConfig["type"])
	require.Equal(t, true, iceConfig["immich_password"])
	require.Equal(t, false, iceConfig["relay_only"])
	writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "knock"})
	knock := readOwnershipMessage(t, ctx, agentConn)
	require.Equal(t, "knock", knock["type"])
	writeOwnershipMessage(t, ctx, agentConn, map[string]any{"type": "nonce", "conn_id": knock["conn_id"], "value": "test", "agent_salt": "salt"})
	challenge := readOwnershipMessage(t, ctx, browserConn)
	require.Equal(t, "salt", challenge["agent_salt"])
	token := createRecipientToken(t, testApp, "recipient@example.com", true)
	writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "account", "token": token})
	require.Equal(t, "account_ok", readOwnershipMessage(t, ctx, browserConn)["type"])
	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"password_submit","code":"IMMICHAUTH2","password":"secret","agent_proof":"proof","account_email":"forged@example.com"}`)))
	_, rawSubmit, err := agentConn.Read(context.Background())
	require.NoError(t, err)
	require.Contains(t, string(rawSubmit), `"type":"password_submit"`)
	require.Contains(t, string(rawSubmit), `"code":"IMMICHAUTH2"`)
	require.Contains(t, string(rawSubmit), `"password":"secret"`)
	require.Equal(t, "proof", extractJSONField(t, rawSubmit, "agent_proof"))
	require.Contains(t, string(rawSubmit), `"account_verified":true`)
	require.Equal(t, "recipient@example.com", extractJSONField(t, rawSubmit, "account_email"))

	connID := extractJSONField(t, rawSubmit, "conn_id")
	require.NotEmpty(t, connID)
	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"auth_ok","code":"IMMICHAUTH2","conn_id":"`+connID+`"}`)))

	_, rawPolicy, err := browserConn.Read(context.Background())
	require.NoError(t, err)
	require.Contains(t, string(rawPolicy), `"type":"relay_policy"`)
	require.Contains(t, string(rawPolicy), `"relay_only":false`)
}

func TestBrowserWS_ImmichAuthFailClosesAfterFiveAttempts(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-immich-fail")
	defer agentConn.CloseNow()

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"IMMICHFAIL1","share_type":"immich","is_password_protected":true,"relay_only":false,"relay_static_pub":"04abcd"}`)))
	_, _, err := agentConn.Read(context.Background())
	require.NoError(t, err)

	browserConn := dialBrowser(t, serverURL, "IMMICHFAIL1")
	defer browserConn.CloseNow()
	_, _, err = browserConn.Read(context.Background())
	require.NoError(t, err)

	for i := 0; i < 5; i++ {
		require.NoError(t, browserConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"password_submit","code":"IMMICHFAIL1","password":"bad"}`)))
		_, rawSubmit, err := agentConn.Read(context.Background())
		require.NoError(t, err)
		connID := extractJSONField(t, rawSubmit, "conn_id")
		require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"auth_fail","conn_id":"`+connID+`","code":"IMMICHFAIL1"}`)))
		_, rawBrowser, err := browserConn.Read(context.Background())
		require.NoError(t, err)
		if i < 4 {
			require.Contains(t, string(rawBrowser), `"type":"auth_fail"`)
		} else {
			require.Contains(t, string(rawBrowser), "too many incorrect password attempts")
		}
	}
}

func TestBrowserWS_RejectsForeignOrigin(t *testing.T) {
	app, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()

	user, err := createTestAccountWithQuota(app, "origincheck@example.com", 50.0, 0.0)
	require.NoError(t, err)
	apiKey, err := createTestAPIKeyForUser(app, user.Id, "originsecret")
	require.NoError(t, err)
	_, err = createTestSessionWithAPIKey(app, apiKey.Id, "agent-origin", "ORIGINCHK1")
	require.NoError(t, err)

	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/ws/client?session=ORIGINCHK1"

	// Foreign origin must be rejected with 403 Forbidden.
	headers := make(http.Header)
	headers.Set("Origin", "https://evil.example")
	conn, resp, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{HTTPHeader: headers})
	require.Error(t, err)
	require.Nil(t, conn)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// Same-origin connection must be accepted.
	sameOrigin := make(http.Header)
	sameOrigin.Set("Origin", serverURL)
	conn, resp, err = websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{HTTPHeader: sameOrigin})
	require.NoError(t, err)
	defer conn.CloseNow()
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
}

func TestBrowserWS_UnauthenticatedAuthTimeoutClosesConn(t *testing.T) {
	prev := defaultBrowserAuthTimeout
	defaultBrowserAuthTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultBrowserAuthTimeout = prev })

	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-auth-timeout")
	defer agentConn.CloseNow()

	ctx := context.Background()
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"AUTHTIMEOUT1"}`)))
	_, _, err := agentConn.Read(ctx)
	require.NoError(t, err)

	browserConn := dialBrowser(t, serverURL, "AUTHTIMEOUT1")
	defer browserConn.CloseNow()
	_, iceRaw, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(iceRaw), `"type":"ice_config"`)

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, raw, err := browserConn.Read(readCtx)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "authentication timeout")

	_, _, err = browserConn.Read(readCtx)
	require.Error(t, err)
	assert.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
}

func TestBrowserWS_AuthenticatedSurvivesAuthTimeout(t *testing.T) {
	prev := defaultBrowserAuthTimeout
	defaultBrowserAuthTimeout = 80 * time.Millisecond
	t.Cleanup(func() { defaultBrowserAuthTimeout = prev })

	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-auth-survives")
	defer agentConn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"AUTHSURVIVE1","share_type":"immich","is_password_protected":true,"relay_only":false,"relay_static_pub":"04abcd"}`)))
	_, _, err := agentConn.Read(ctx)
	require.NoError(t, err)

	browserConn := dialBrowser(t, serverURL, "AUTHSURVIVE1")
	defer browserConn.CloseNow()
	_, _, err = browserConn.Read(ctx) // ice_config
	require.NoError(t, err)

	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"password_submit","code":"AUTHSURVIVE1","password":"secret"}`)))
	_, rawSubmit, err := agentConn.Read(ctx)
	require.NoError(t, err)
	connID := extractJSONField(t, rawSubmit, "conn_id")
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","code":"AUTHSURVIVE1","conn_id":"`+connID+`"}`)))

	_, rawPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawPolicy), `"type":"relay_policy"`)

	// Wait past the auth deadline and verify messages still flow.
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"answer","sdp":"fake-sdp"}`)))
	_, rawAnswer, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawAnswer), `"type":"answer"`)
}

func TestBrowserWS_LegitimateVisitorSignInDuringPenaltyWindow(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-penalty-signin")
	defer agentConn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"PENALTYSIGN1"}`)))
	_, _, err := agentConn.Read(ctx)
	require.NoError(t, err)

	// Trigger the HMAC failure penalty threshold (3) on the share.
	for i := 0; i < 3; i++ {
		badConn := dialBrowser(t, serverURL, "PENALTYSIGN1")
		_, _, err = badConn.Read(ctx) // ice_config
		require.NoError(t, err)
		require.NoError(t, badConn.Write(ctx, websocket.MessageText, []byte(`{"type":"join","hmac":"bad"}`)))
		_, rawJoin, err := agentConn.Read(ctx)
		require.NoError(t, err)
		connID := extractJSONField(t, rawJoin, "conn_id")
		require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_failed","conn_id":"`+connID+`","code":"PENALTYSIGN1"}`)))
		_, _, _ = badConn.Read(ctx)
		badConn.CloseNow()
	}

	// Legitimate visitor connects during the penalty window: knock -> nonce -> join -> auth_ok must succeed.
	goodConn := dialBrowser(t, serverURL, "PENALTYSIGN1")
	defer goodConn.CloseNow()
	_, iceRaw, err := goodConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(iceRaw), `"type":"ice_config"`)

	require.NoError(t, goodConn.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))
	_, rawKnock, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawKnock), `"type":"knock"`)
	goodConnID := extractJSONField(t, rawKnock, "conn_id")

	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonce","conn_id":"`+goodConnID+`","value":"freshnonce","has_password":false}`)))
	_, rawNonce, err := goodConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawNonce), `"type":"nonce"`)

	require.NoError(t, goodConn.Write(ctx, websocket.MessageText, []byte(`{"type":"join","hmac":"valid"}`)))
	_, rawJoin, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawJoin), `"type":"join"`)

	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","code":"PENALTYSIGN1","conn_id":"`+goodConnID+`"}`)))
	_, rawPolicy, err := goodConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawPolicy), `"type":"relay_policy"`)

	// A second rapid join within 10s IS throttled by the penalty gate.
	secondConn := dialBrowser(t, serverURL, "PENALTYSIGN1")
	defer secondConn.CloseNow()
	_, _, err = secondConn.Read(ctx) // ice_config
	require.NoError(t, err)
	require.NoError(t, secondConn.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))
	_, rawKnock2, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawKnock2), `"type":"knock"`)

	require.NoError(t, secondConn.Write(ctx, websocket.MessageText, []byte(`{"type":"join","hmac":"guess"}`)))
	_, rawErr, err := secondConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(rawErr), "Too many connection attempts. Try again shortly.")
	_, _, err = secondConn.Read(ctx)
	require.Error(t, err)
	assert.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
}
