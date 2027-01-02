package handler

import (
	"context"
	"encoding/json"
	"fmt"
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

func setupAgentTestApp(t *testing.T) (core.App, func()) {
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
	err = migrations.AddQuotaFields(testApp)
	require.NoError(t, err)
	err = migrations.AddRelayOnly(testApp)
	require.NoError(t, err)
	err = migrations.AddSessionRelayStaticPub(testApp)
	require.NoError(t, err)
	err = migrations.AddImmichSessionFields(testApp)
	require.NoError(t, err)
	err = migrations.AddPasswordSetField(testApp)
	require.NoError(t, err)

	cleanup := func() { testApp.Cleanup() }
	return testApp, cleanup
}

func setupAgentWSTest(t *testing.T) (core.App, string, func()) {
	t.Helper()

	app, appCleanup := setupAgentTestApp(t)
	h := hub.New()
	cfg := config.Load()
	reg := relay.NewRegistry(2 * time.Second)

	authMiddleware := middleware.APIKeyAuth(app)
	agentHandler := AgentWS(app, h, reg, cfg)
	mux := http.NewServeMux()
	mux.Handle("/ws/agent", authMiddleware(http.HandlerFunc(agentHandler)))

	server := httptest.NewServer(mux)
	cleanup := func() {
		server.Close()
		appCleanup()
	}
	return app, server.URL, cleanup
}

func createTestUser(app core.App, email string) (*core.Record, error) {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}

	user := core.NewRecord(usersCol)
	user.SetEmail(email)
	user.SetPassword("testpassword123")
	user.SetVerified(true)
	user.Set("password_set", true)
	user.Set("relay_quota_gb", 50.0)
	user.Set("current_period_usage_gb", 0.0)
	user.Set("quota_period_start", time.Now().UTC())
	user.Set("quota_period_end", time.Now().UTC().Add(30*24*time.Hour))
	if err := app.Save(user); err != nil {
		return nil, err
	}
	return user, nil
}

func createTestAPIKey(app core.App, userID string, secret string) (*core.Record, error) {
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

func createTestAgentAPIKey(t *testing.T, app core.App) string {
	t.Helper()

	user, err := createTestUser(app, "agent-"+strings.ToLower(t.Name())+"@example.com")
	require.NoError(t, err)
	secret := "agentsecret"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)
	return apiKey.Id + "." + secret
}

func dialAgentAndHello(t *testing.T, serverURL, apiKey, agentID string) *websocket.Conn {
	t.Helper()

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/agent", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + apiKey}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { conn.CloseNow() })
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"type":"hello","agent_id":%q}`, agentID))))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)
	return conn
}

func createTestSession(app core.App, apiKeyID, agentID, code string) (*core.Record, error) {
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

func findSessionByCode(t *testing.T, app core.App, code string) *core.Record {
	t.Helper()

	session, err := getSessionByCode(app, code)
	require.NoError(t, err)
	return session
}

func TestAgentWS_HelloFlow(t *testing.T) {
	app, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)
	apiKey, err := createTestAPIKey(app, user.Id, "agentsecret")
	require.NoError(t, err)

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/agent", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + apiKey.Id + ".agentsecret"}},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","version":"1.0","agent_id":"test-agent-uuid"}`)))
	_, data, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"type":"welcome"`)
	assert.Contains(t, string(data), `"ice_servers"`)
}

func TestAgentWS_InvalidAPIKey(t *testing.T) {
	_, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	_, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/agent", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer invalid"}},
	})
	assert.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestAgentWS_CodeOwnership(t *testing.T) {
	app, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice@example.com")
	require.NoError(t, err)
	mallory, err := createTestUser(app, "mallory@example.com")
	require.NoError(t, err)

	aliceKey, err := createTestAPIKey(app, alice.Id, "alicesecret")
	require.NoError(t, err)
	malloryKey, err := createTestAPIKey(app, mallory.Id, "mallorysecret")
	require.NoError(t, err)

	_, err = createTestSession(app, aliceKey.Id, "alice-agent", "CUSTOM01")
	require.NoError(t, err)

	ctx := context.Background()
	conn := dialAgentAndHello(t, serverURL, malloryKey.Id+".mallorysecret", "mallory-agent")
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","share_url":"ocs://evil.com","code":"CUSTOM01"}`)))
	_, data, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), "error")
	assert.Contains(t, string(data), "code already in use")
}

func TestAgentWS_RegisterShare_PersistsRelayStaticPub(t *testing.T) {
	app, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	user, err := createTestUser(app, "relay@example.com")
	require.NoError(t, err)
	apiKey, err := createTestAPIKey(app, user.Id, "relaysecret")
	require.NoError(t, err)

	ctx := context.Background()
	conn := dialAgentAndHello(t, serverURL, apiKey.Id+".relaysecret", "agent-1")
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"RELAYKEY1","relay_static_pub":"04abcd"}`)))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)

	session, err := getSessionByCode(app, "RELAYKEY1")
	require.NoError(t, err)
	require.Equal(t, "04abcd", session.GetString("relay_static_pub"))
}

func TestAgentWS_RegisterShare_AcceptsImmichExternalCodeMetadata(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1) + "/ws/agent"
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + apiKey}},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","agent_id":"agent-immich"}`)))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)

	code := "ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ-1234567890"
	payload := fmt.Sprintf(`{"type":"register_share","code":%q,"share_type":"immich","is_password_protected":true,"relay_only":true,"relay_static_pub":"04abcd"}`, code)
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(payload)))

	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"share_registered"`)
	require.Contains(t, string(raw), code)

	session := findSessionByCode(t, testApp, code)
	require.Equal(t, "immich", session.GetString("share_type"))
	require.True(t, session.GetBool("is_password_protected"))
	require.True(t, session.GetBool("relay_only"))
}

func TestAgentWS_RegisterShare_ReclaimPreservesRelayOnlyWhenOmitted(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-reclaim-relay")
	defer agentConn.CloseNow()

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMRELAY","relay_only":true,"relay_static_pub":"04abcd"}`)))
	_, _, err := agentConn.Read(context.Background())
	require.NoError(t, err)

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMRELAY","relay_static_pub":"04abcd"}`)))
	_, _, err = agentConn.Read(context.Background())
	require.NoError(t, err)

	session := findSessionByCode(t, testApp, "RECLAIMRELAY")
	require.True(t, session.GetBool("relay_only"))
}

func TestAgentWS_RegisterShare_ReclaimAllowsExplicitRelayOnlyFalse(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	agentConn := dialAgentAndHello(t, serverURL, apiKey, "agent-reclaim-relay-false")
	defer agentConn.CloseNow()

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMFALSE","relay_only":true,"relay_static_pub":"04abcd"}`)))
	_, _, err := agentConn.Read(context.Background())
	require.NoError(t, err)

	require.NoError(t, agentConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMFALSE","relay_only":false,"relay_static_pub":"04abcd"}`)))
	_, _, err = agentConn.Read(context.Background())
	require.NoError(t, err)

	session := findSessionByCode(t, testApp, "RECLAIMFALSE")
	require.False(t, session.GetBool("relay_only"))
}

func TestAgentWS_RegisterShare_RejectsExternalCodeOver128Chars(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1) + "/ws/agent"
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + apiKey}},
	})
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","agent_id":"agent-immich"}`)))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)

	code := strings.Repeat("a", 129)
	payload := fmt.Sprintf(`{"type":"register_share","code":%q,"share_type":"immich"}`, code)
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(payload)))

	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"error"`)
	require.Contains(t, string(raw), "invalid external code format")
}

func TestAgentWS_UnregisterShareDeletesOwnedSession(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	conn := dialAgentAndHello(t, serverURL, apiKey, "agent-unregister")
	defer conn.CloseNow()

	ctx := context.Background()
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"IMMICHDEL1","share_type":"immich"}`)))
	_, _, err := conn.Read(ctx)
	require.NoError(t, err)

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"unregister_share","code":"IMMICHDEL1"}`)))
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"share_unregistered"`)

	session := findSessionByCode(t, testApp, "IMMICHDEL1")
	require.Nil(t, session)
}

func TestAgentWS_UnregisterShareRejectsInvalidCodeFormat(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	apiKey := createTestAgentAPIKey(t, testApp)
	conn := dialAgentAndHello(t, serverURL, apiKey, "agent-unregister-invalid")
	defer conn.CloseNow()

	ctx := context.Background()
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"unregister_share","code":"bad space!"}`)))
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"error"`)
	require.Contains(t, string(raw), "invalid external code format")
}

func TestAgentWS_UnregisterShareRejectsDifferentAPIKeyOwner(t *testing.T) {
	testApp, serverURL, cleanup := setupAgentWSTest(t)
	defer cleanup()

	owner, err := createTestUser(testApp, "unregister-owner@example.com")
	require.NoError(t, err)
	ownerAPIKey, err := createTestAPIKey(testApp, owner.Id, "ownersecret")
	require.NoError(t, err)
	ownerKey := ownerAPIKey.Id + ".ownersecret"
	ownerConn := dialAgentAndHello(t, serverURL, ownerKey, "agent-owner")
	defer ownerConn.CloseNow()

	ctx := context.Background()
	require.NoError(t, ownerConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"IMMICHOWN1","share_type":"immich"}`)))
	_, _, err = ownerConn.Read(ctx)
	require.NoError(t, err)

	other, err := createTestUser(testApp, "unregister-other@example.com")
	require.NoError(t, err)
	otherAPIKey, err := createTestAPIKey(testApp, other.Id, "othersecret")
	require.NoError(t, err)
	otherKey := otherAPIKey.Id + ".othersecret"
	otherConn := dialAgentAndHello(t, serverURL, otherKey, "agent-other")
	defer otherConn.CloseNow()

	require.NoError(t, otherConn.Write(ctx, websocket.MessageText, []byte(`{"type":"unregister_share","code":"IMMICHOWN1"}`)))
	_, raw, err := otherConn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"error"`)
	require.Contains(t, string(raw), "session not owned by this api key")

	session := findSessionByCode(t, testApp, "IMMICHOWN1")
	require.NotNil(t, session)
}

type authOKFixture struct {
	email          string
	code           string
	agentID        string
	relayStaticPub string
	enableRelay    bool
	configureUser  func(*core.Record)
}

func setupAuthOKFlow(t *testing.T, f authOKFixture) (*websocket.Conn, *websocket.Conn, string) {
	t.Helper()
	app, cleanup := setupAgentTestApp(t)
	t.Cleanup(cleanup)

	user, err := createTestUser(app, f.email)
	require.NoError(t, err)
	if f.configureUser != nil {
		f.configureUser(user)
		require.NoError(t, app.Save(user))
	}
	apiKey, err := createTestAPIKey(app, user.Id, "secret")
	require.NoError(t, err)

	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	session := core.NewRecord(sessionsCol)
	session.Set("code", f.code)
	session.Set("api_key_id", apiKey.Id)
	session.Set("agent_id", f.agentID)
	session.Set("relay_static_pub", f.relayStaticPub)
	require.NoError(t, app.Save(session))

	h := hub.New()
	cfg := config.Load()
	var reg *relay.Registry
	if f.enableRelay {
		cfg.RelayJWTSecret = "secret"
		reg = relay.NewRegistry(2 * time.Second)
	}
	mux := http.NewServeMux()
	mux.Handle("/ws/agent", middleware.APIKeyAuth(app)(http.HandlerFunc(AgentWS(app, h, reg, cfg))))
	mux.Handle("/ws/client", http.HandlerFunc(BrowserWS(app, h, cfg)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	ctx := context.Background()
	agentConn := dialAgentAndHello(t, server.URL, apiKey.Id+".secret", f.agentID)
	t.Cleanup(func() { agentConn.CloseNow() })
	regMsg := `{"type":"register_share","code":"` + f.code + `"`
	if f.relayStaticPub != "" {
		regMsg += `,"relay_static_pub":"` + f.relayStaticPub + `"`
	}
	regMsg += `}`
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(regMsg)))
	_, _, err = agentConn.Read(ctx)
	require.NoError(t, err)

	browserConn := dialBrowser(t, server.URL, f.code)
	t.Cleanup(func() { browserConn.CloseNow() })
	_, _, err = browserConn.Read(ctx) // ice_config
	require.NoError(t, err)
	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))

	_, knockMsg, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(knockMsg), `"type":"knock"`)
	connID := extractJSONField(t, knockMsg, "conn_id")
	require.NotEmpty(t, connID)

	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonce","conn_id":"`+connID+`","value":"testnonce","has_password":false}`)))
	_, nonceMsg, err := browserConn.Read(ctx) // nonce
	require.NoError(t, err)
	assert.Contains(t, string(nonceMsg), `"type":"nonce"`)

	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","conn_id":"`+connID+`","code":"`+f.code+`"}`)))
	return agentConn, browserConn, connID
}

func TestAgentWS_AuthOK_SendsRelayPrepareToAgentAndRelayPolicyToBrowser(t *testing.T) {
	agentConn, browserConn, connID := setupAuthOKFlow(t, authOKFixture{
		email: "relayplan@example.com", code: "PLANA001", agentID: "agent-1",
		relayStaticPub: "04abcd", enableRelay: true,
	})
	ctx := context.Background()

	_, agentRelayPrepare, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(agentRelayPrepare), `"type":"relay_prepare"`)
	var agentMsg map[string]any
	require.NoError(t, json.Unmarshal(agentRelayPrepare, &agentMsg))
	assert.Equal(t, connID, agentMsg["conn_id"])
	assert.NotEmpty(t, agentMsg["sid"])
	assert.NotEmpty(t, agentMsg["relay_jwt"])
	assert.NotEmpty(t, agentMsg["expires_at"])

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":true`)
	var browserMsg map[string]any
	require.NoError(t, json.Unmarshal(browserRelayPolicy, &browserMsg))
	assert.NotEmpty(t, browserMsg["token"])
	assert.Equal(t, true, browserMsg["relay_allowed"])
}

func TestAgentWS_AuthOK_WithoutRegistryDoesNotSendRelayMessages(t *testing.T) {
	_, _, _ = setupAuthOKFlow(t, authOKFixture{
		email: "norelay@example.com", code: "NORELAY01", agentID: "agent-norelay",
	})
}

func TestAgentWS_AuthOK_QuotaExceeded_DisablesRelayFallback(t *testing.T) {
	agentConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "overquota@example.com", code: "QUOTAAUTH", agentID: "agent-overquota",
		relayStaticPub: "04abcd", enableRelay: true,
		configureUser: func(user *core.Record) {
			user.Set("relay_quota_gb", 1.0)
			user.Set("current_period_usage_gb", 1.0)
			user.Set("quota_period_start", time.Now().UTC())
			user.Set("quota_period_end", time.Now().UTC().Add(24*time.Hour))
		},
	})
	ctx := context.Background()

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":false`)

	readCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = agentConn.Read(readCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestAgentWS_AuthOK_MissingRelayStaticPubDisablesRelayFallback(t *testing.T) {
	agentConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "nostatic@example.com", code: "NOSTATIC1", agentID: "agent-nostatic",
		enableRelay: true,
	})
	ctx := context.Background()

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":false`)

	readCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = agentConn.Read(readCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestAgentWS_AuthOK_RelayPrepareIncludesSessionCode(t *testing.T) {
	agentConn, _, _ := setupAuthOKFlow(t, authOKFixture{
		email: "codecheck@example.com", code: "TESTCODE1", agentID: "agent-codecheck",
		relayStaticPub: "04abcd", enableRelay: true,
	})

	_, agentRelayPrepare, err := agentConn.Read(context.Background())
	require.NoError(t, err)
	var relayPrepare map[string]any
	require.NoError(t, json.Unmarshal(agentRelayPrepare, &relayPrepare))
	assert.Equal(t, "relay_prepare", relayPrepare["type"])
	assert.Equal(t, "TESTCODE1", relayPrepare["code"])
	assert.NotEmpty(t, relayPrepare["sid"])
	assert.NotEmpty(t, relayPrepare["relay_jwt"])
}

func TestAgentWS_AuthOK_RejectsConcurrentSessionWhenInFlightExhaustsQuota(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "inflight@example.com")
	require.NoError(t, err)
	user.Set("relay_quota_gb", 0.001) // 1 MB
	user.Set("current_period_usage_gb", 0.0)
	user.Set("quota_period_start", time.Now().UTC())
	user.Set("quota_period_end", time.Now().UTC().Add(24*time.Hour))
	require.NoError(t, app.Save(user))

	apiKey, err := createTestAPIKey(app, user.Id, "secret")
	require.NoError(t, err)

	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	session := core.NewRecord(sessionsCol)
	session.Set("code", "INFLIGHT1")
	session.Set("api_key_id", apiKey.Id)
	session.Set("agent_id", "agent-inflight")
	session.Set("relay_static_pub", "04abcd")
	require.NoError(t, app.Save(session))

	h := hub.New()
	cfg := config.Load()
	cfg.RelayJWTSecret = "secret"
	reg := relay.NewRegistry(2 * time.Second)

	mux := http.NewServeMux()
	mux.Handle("/ws/agent", middleware.APIKeyAuth(app)(http.HandlerFunc(AgentWS(app, h, reg, cfg))))
	mux.Handle("/ws/client", http.HandlerFunc(BrowserWS(app, h, cfg)))
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx := context.Background()
	agentConn := dialAgentAndHello(t, server.URL, apiKey.Id+".secret", "agent-inflight")
	defer agentConn.CloseNow()
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"INFLIGHT1","relay_static_pub":"04abcd"}`)))
	_, _, err = agentConn.Read(ctx)
	require.NoError(t, err)

	// First browser auth_ok succeeds and opens a relay session.
	b1 := dialBrowser(t, server.URL, "INFLIGHT1")
	defer b1.CloseNow()
	_, _, err = b1.Read(ctx) // ice_config
	require.NoError(t, err)
	require.NoError(t, b1.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))
	_, knock1, err := agentConn.Read(ctx)
	require.NoError(t, err)
	connID1 := extractJSONField(t, knock1, "conn_id")
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","conn_id":"`+connID1+`","code":"INFLIGHT1"}`)))
	_, prepare1, err := agentConn.Read(ctx)
	require.NoError(t, err)
	sid1 := extractJSONField(t, prepare1, "sid")
	require.NotEmpty(t, sid1)
	_, policy1, err := b1.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(policy1), `"relay_allowed":true`)

	// Forward 1 MB in-flight without flushing to DB.
	require.NoError(t, reg.TryAddForwardedBytes(sid1, 1_000_000))

	// Second browser auth_ok must see the shared in-flight usage and deny relay.
	b2 := dialBrowser(t, server.URL, "INFLIGHT1")
	defer b2.CloseNow()
	_, _, err = b2.Read(ctx) // ice_config
	require.NoError(t, err)
	require.NoError(t, b2.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))
	_, knock2, err := agentConn.Read(ctx)
	require.NoError(t, err)
	connID2 := extractJSONField(t, knock2, "conn_id")
	require.NoError(t, agentConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","conn_id":"`+connID2+`","code":"INFLIGHT1"}`)))
	_, policy2, err := b2.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(policy2), `"relay_allowed":false`)
}

func TestAgentWS_AuthOK_ExpiredPeriodRollsOverAndAllowsRelay(t *testing.T) {
	agentConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "expiredquota@example.com", code: "EXPQUOTA1", agentID: "agent-expquota",
		relayStaticPub: "04abcd", enableRelay: true,
		configureUser: func(user *core.Record) {
			user.Set("relay_quota_gb", 1.0)
			user.Set("current_period_usage_gb", 1.0)
			user.Set("quota_period_start", time.Now().UTC().Add(-31*24*time.Hour))
			user.Set("quota_period_end", time.Now().UTC().Add(-time.Hour))
		},
	})
	ctx := context.Background()

	_, agentRelayPrepare, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(agentRelayPrepare), `"type":"relay_prepare"`)

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":true`)
}

func TestAgentWS_AuthOK_ZeroUsageExpiredPeriodSendsRelayPolicy(t *testing.T) {
	agentConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "expiredzero@example.com", code: "EXPZERO1", agentID: "agent-expzero",
		relayStaticPub: "04abcd", enableRelay: true,
		configureUser: func(user *core.Record) {
			user.Set("relay_quota_gb", 1.0)
			user.Set("current_period_usage_gb", 0.0)
			user.Set("quota_period_start", time.Now().UTC().Add(-31*24*time.Hour))
			user.Set("quota_period_end", time.Now().UTC().Add(-time.Hour))
		},
	})
	ctx := context.Background()

	_, agentRelayPrepare, err := agentConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(agentRelayPrepare), `"type":"relay_prepare"`)

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":true`)
}
