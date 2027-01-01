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

func setupGatewayTestApp(t *testing.T) (core.App, func()) {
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
	err = migrations.RenameGatewayID(testApp)
	require.NoError(t, err)

	cleanup := func() { testApp.Cleanup() }
	return testApp, cleanup
}

func setupGatewayWSTest(t *testing.T) (core.App, string, func()) {
	t.Helper()

	app, appCleanup := setupGatewayTestApp(t)
	h := hub.New()
	cfg := config.Load()
	reg := relay.NewRegistry(2 * time.Second)

	authMiddleware := middleware.APIKeyAuth(app)
	gatewayHandler := GatewayWS(app, h, reg, cfg)
	mux := http.NewServeMux()
	mux.Handle("/ws/gateway", authMiddleware(http.HandlerFunc(gatewayHandler)))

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

func createTestGatewayAPIKey(t *testing.T, app core.App) string {
	t.Helper()

	user, err := createTestUser(app, "gateway-"+strings.ToLower(t.Name())+"@example.com")
	require.NoError(t, err)
	secret := "gatewaysecret"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)
	return apiKey.Id + "." + secret
}

func dialGatewayAndHello(t *testing.T, serverURL, apiKey, gatewayID string) *websocket.Conn {
	t.Helper()

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/gateway?api_key="+apiKey, nil)
	require.NoError(t, err)
	t.Cleanup(func() { conn.CloseNow() })
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"type":"hello","gateway_id":%q}`, gatewayID))))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)
	return conn
}

func createTestSession(app core.App, apiKeyID, gatewayID, code string) (*core.Record, error) {
	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	if err != nil {
		return nil, err
	}

	record := core.NewRecord(sessionsCol)
	record.Set("code", code)
	record.Set("api_key_id", apiKeyID)
	record.Set("gateway_id", gatewayID)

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

func TestGatewayWS_HelloFlow(t *testing.T) {
	app, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)
	apiKey, err := createTestAPIKey(app, user.Id, "gatewaysecret")
	require.NoError(t, err)

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/gateway?api_key="+apiKey.Id+".gatewaysecret", nil)
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","version":"1.0","gateway_id":"test-gateway-uuid"}`)))
	_, data, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"type":"welcome"`)
	assert.Contains(t, string(data), `"ice_servers"`)
}

func TestGatewayWS_InvalidAPIKey(t *testing.T) {
	_, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	_, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(serverURL, "http")+"/ws/gateway?api_key=invalid", nil)
	assert.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestGatewayWS_CodeOwnership(t *testing.T) {
	app, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice@example.com")
	require.NoError(t, err)
	mallory, err := createTestUser(app, "mallory@example.com")
	require.NoError(t, err)

	aliceKey, err := createTestAPIKey(app, alice.Id, "alicesecret")
	require.NoError(t, err)
	malloryKey, err := createTestAPIKey(app, mallory.Id, "mallorysecret")
	require.NoError(t, err)

	_, err = createTestSession(app, aliceKey.Id, "alice-gateway", "CUSTOM01")
	require.NoError(t, err)

	ctx := context.Background()
	conn := dialGatewayAndHello(t, serverURL, malloryKey.Id+".mallorysecret", "mallory-gateway")
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","share_url":"ocs://evil.com","code":"CUSTOM01"}`)))
	_, data, err := conn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(data), "error")
	assert.Contains(t, string(data), "code already in use")
}

func TestGatewayWS_RegisterShare_PersistsRelayStaticPub(t *testing.T) {
	app, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	user, err := createTestUser(app, "relay@example.com")
	require.NoError(t, err)
	apiKey, err := createTestAPIKey(app, user.Id, "relaysecret")
	require.NoError(t, err)

	ctx := context.Background()
	conn := dialGatewayAndHello(t, serverURL, apiKey.Id+".relaysecret", "gateway-1")
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"register_share","code":"RELAYKEY1","relay_static_pub":"04abcd"}`)))
	_, _, err = conn.Read(ctx)
	require.NoError(t, err)

	session, err := getSessionByCode(app, "RELAYKEY1")
	require.NoError(t, err)
	require.Equal(t, "04abcd", session.GetString("relay_static_pub"))
}

func TestGatewayWS_RegisterShare_AcceptsImmichExternalCodeMetadata(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1) + "/ws/gateway?api_key=" + apiKey
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","gateway_id":"gateway-immich"}`)))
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

func TestGatewayWS_RegisterShare_ReclaimPreservesRelayOnlyWhenOmitted(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	gatewayConn := dialGatewayAndHello(t, serverURL, apiKey, "gateway-reclaim-relay")
	defer gatewayConn.CloseNow()

	require.NoError(t, gatewayConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMRELAY","relay_only":true,"relay_static_pub":"04abcd"}`)))
	_, _, err := gatewayConn.Read(context.Background())
	require.NoError(t, err)

	require.NoError(t, gatewayConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMRELAY","relay_static_pub":"04abcd"}`)))
	_, _, err = gatewayConn.Read(context.Background())
	require.NoError(t, err)

	session := findSessionByCode(t, testApp, "RECLAIMRELAY")
	require.True(t, session.GetBool("relay_only"))
}

func TestGatewayWS_RegisterShare_ReclaimAllowsExplicitRelayOnlyFalse(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	gatewayConn := dialGatewayAndHello(t, serverURL, apiKey, "gateway-reclaim-relay-false")
	defer gatewayConn.CloseNow()

	require.NoError(t, gatewayConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMFALSE","relay_only":true,"relay_static_pub":"04abcd"}`)))
	_, _, err := gatewayConn.Read(context.Background())
	require.NoError(t, err)

	require.NoError(t, gatewayConn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register_share","code":"RECLAIMFALSE","relay_only":false,"relay_static_pub":"04abcd"}`)))
	_, _, err = gatewayConn.Read(context.Background())
	require.NoError(t, err)

	session := findSessionByCode(t, testApp, "RECLAIMFALSE")
	require.False(t, session.GetBool("relay_only"))
}

func TestGatewayWS_RegisterShare_RejectsExternalCodeOver128Chars(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1) + "/ws/gateway?api_key=" + apiKey
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	defer conn.CloseNow()

	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","gateway_id":"gateway-immich"}`)))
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

func TestGatewayWS_UnregisterShareDeletesOwnedSession(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	conn := dialGatewayAndHello(t, serverURL, apiKey, "gateway-unregister")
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

func TestGatewayWS_UnregisterShareRejectsInvalidCodeFormat(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	apiKey := createTestGatewayAPIKey(t, testApp)
	conn := dialGatewayAndHello(t, serverURL, apiKey, "gateway-unregister-invalid")
	defer conn.CloseNow()

	ctx := context.Background()
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"unregister_share","code":"bad space!"}`)))
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"error"`)
	require.Contains(t, string(raw), "invalid external code format")
}

func TestGatewayWS_UnregisterShareRejectsDifferentAPIKeyOwner(t *testing.T) {
	testApp, serverURL, cleanup := setupGatewayWSTest(t)
	defer cleanup()

	owner, err := createTestUser(testApp, "unregister-owner@example.com")
	require.NoError(t, err)
	ownerAPIKey, err := createTestAPIKey(testApp, owner.Id, "ownersecret")
	require.NoError(t, err)
	ownerKey := ownerAPIKey.Id + ".ownersecret"
	ownerConn := dialGatewayAndHello(t, serverURL, ownerKey, "gateway-owner")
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
	otherConn := dialGatewayAndHello(t, serverURL, otherKey, "gateway-other")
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
	gatewayID      string
	relayStaticPub string
	enableRelay    bool
	configureUser  func(*core.Record)
}

func setupAuthOKFlow(t *testing.T, f authOKFixture) (*websocket.Conn, *websocket.Conn, string) {
	t.Helper()
	app, cleanup := setupGatewayTestApp(t)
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
	session.Set("gateway_id", f.gatewayID)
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
	mux.Handle("/ws/gateway", middleware.APIKeyAuth(app)(http.HandlerFunc(GatewayWS(app, h, reg, cfg))))
	mux.Handle("/ws/client", http.HandlerFunc(BrowserWS(app, h, cfg)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	ctx := context.Background()
	gatewayConn := dialGatewayAndHello(t, server.URL, apiKey.Id+".secret", f.gatewayID)
	t.Cleanup(func() { gatewayConn.CloseNow() })
	regMsg := `{"type":"register_share","code":"` + f.code + `"`
	if f.relayStaticPub != "" {
		regMsg += `,"relay_static_pub":"` + f.relayStaticPub + `"`
	}
	regMsg += `}`
	require.NoError(t, gatewayConn.Write(ctx, websocket.MessageText, []byte(regMsg)))
	_, _, err = gatewayConn.Read(ctx)
	require.NoError(t, err)

	browserConn := dialBrowser(t, server.URL, f.code)
	t.Cleanup(func() { browserConn.CloseNow() })
	_, _, err = browserConn.Read(ctx) // ice_config
	require.NoError(t, err)
	require.NoError(t, browserConn.Write(ctx, websocket.MessageText, []byte(`{"type":"knock"}`)))

	_, knockMsg, err := gatewayConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(knockMsg), `"type":"knock"`)
	connID := extractJSONField(t, knockMsg, "conn_id")
	require.NotEmpty(t, connID)

	require.NoError(t, gatewayConn.Write(ctx, websocket.MessageText, []byte(`{"type":"nonce","conn_id":"`+connID+`","value":"testnonce","has_password":false}`)))
	_, nonceMsg, err := browserConn.Read(ctx) // nonce
	require.NoError(t, err)
	assert.Contains(t, string(nonceMsg), `"type":"nonce"`)

	require.NoError(t, gatewayConn.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok","conn_id":"`+connID+`","code":"`+f.code+`"}`)))
	return gatewayConn, browserConn, connID
}

func TestGatewayWS_AuthOK_SendsRelayPrepareToGatewayAndRelayPolicyToBrowser(t *testing.T) {
	gatewayConn, browserConn, connID := setupAuthOKFlow(t, authOKFixture{
		email: "relayplan@example.com", code: "PLANA001", gatewayID: "gateway-1",
		relayStaticPub: "04abcd", enableRelay: true,
	})
	ctx := context.Background()

	_, gatewayRelayPrepare, err := gatewayConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(gatewayRelayPrepare), `"type":"relay_prepare"`)
	var gatewayMsg map[string]any
	require.NoError(t, json.Unmarshal(gatewayRelayPrepare, &gatewayMsg))
	assert.Equal(t, connID, gatewayMsg["conn_id"])
	assert.NotEmpty(t, gatewayMsg["sid"])
	assert.NotEmpty(t, gatewayMsg["relay_jwt"])
	assert.NotEmpty(t, gatewayMsg["expires_at"])

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":true`)
	var browserMsg map[string]any
	require.NoError(t, json.Unmarshal(browserRelayPolicy, &browserMsg))
	assert.NotEmpty(t, browserMsg["token"])
	assert.Equal(t, true, browserMsg["relay_allowed"])
}

func TestGatewayWS_AuthOK_WithoutRegistryDoesNotSendRelayMessages(t *testing.T) {
	_, _, _ = setupAuthOKFlow(t, authOKFixture{
		email: "norelay@example.com", code: "NORELAY01", gatewayID: "gateway-norelay",
	})
}

func TestGatewayWS_AuthOK_QuotaExceeded_DisablesRelayFallback(t *testing.T) {
	gatewayConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "overquota@example.com", code: "QUOTAAUTH", gatewayID: "gateway-overquota",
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
	_, _, err = gatewayConn.Read(readCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestGatewayWS_AuthOK_MissingRelayStaticPubDisablesRelayFallback(t *testing.T) {
	gatewayConn, browserConn, _ := setupAuthOKFlow(t, authOKFixture{
		email: "nostatic@example.com", code: "NOSTATIC1", gatewayID: "gateway-nostatic",
		enableRelay: true,
	})
	ctx := context.Background()

	_, browserRelayPolicy, err := browserConn.Read(ctx)
	require.NoError(t, err)
	assert.Contains(t, string(browserRelayPolicy), `"type":"relay_policy"`)
	assert.Contains(t, string(browserRelayPolicy), `"relay_allowed":false`)

	readCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = gatewayConn.Read(readCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestGatewayWS_AuthOK_RelayPrepareIncludesSessionCode(t *testing.T) {
	gatewayConn, _, _ := setupAuthOKFlow(t, authOKFixture{
		email: "codecheck@example.com", code: "TESTCODE1", gatewayID: "gateway-codecheck",
		relayStaticPub: "04abcd", enableRelay: true,
	})

	_, gatewayRelayPrepare, err := gatewayConn.Read(context.Background())
	require.NoError(t, err)
	var relayPrepare map[string]any
	require.NoError(t, json.Unmarshal(gatewayRelayPrepare, &relayPrepare))
	assert.Equal(t, "relay_prepare", relayPrepare["type"])
	assert.Equal(t, "TESTCODE1", relayPrepare["code"])
	assert.NotEmpty(t, relayPrepare["sid"])
	assert.NotEmpty(t, relayPrepare["relay_jwt"])
}
