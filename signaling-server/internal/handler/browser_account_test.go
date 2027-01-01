package handler

import (
	"context"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func createRecipientToken(t *testing.T, app core.App, email string, verified bool) string {
	t.Helper()
	user, err := createTestAccountWithQuota(app, email, 10, 0)
	require.NoError(t, err)
	user.SetVerified(verified)
	require.NoError(t, app.Save(user))
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	return token
}

func TestBrowserWSTellsGatewayWhetherAccountIsVerified(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	superusers, err := testApp.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	admin := core.NewRecord(superusers)
	admin.SetEmail("admin@example.com")
	admin.SetPassword("testpassword123")
	require.NoError(t, testApp.Save(admin))
	adminToken, err := admin.NewAuthToken()
	require.NoError(t, err)

	gatewayConn := dialGatewayAndHello(t, serverURL, createTestGatewayAPIKey(t, testApp), "gateway")
	defer gatewayConn.CloseNow()
	register := map[string]any{"type": "register_share", "share_url": "ocs://example", "code": "ACCOUNT01"}
	writeOwnershipMessage(t, context.Background(), gatewayConn, register)
	require.Equal(t, "share_registered", readOwnershipMessage(t, context.Background(), gatewayConn)["type"])

	for _, tc := range []struct {
		name, token, reply, reason, email string
	}{
		{name: "verified", token: createRecipientToken(t, testApp, "yes@example.com", true), reply: "account_ok", email: "yes@example.com"},
		{name: "unverified", token: createRecipientToken(t, testApp, "no@example.com", false), reply: "account_rejected", reason: "unverified"},
		{name: "invalid token", token: "nope", reply: "account_rejected", reason: "sign_in"},
		{name: "other collection", token: adminToken, reply: "account_rejected", reason: "sign_in"},
		{name: "browser claims an account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			browserConn := dialBrowser(t, serverURL, "ACCOUNT01")
			defer browserConn.CloseNow()
			require.Equal(t, "ice_config", readOwnershipMessage(t, ctx, browserConn)["type"])

			writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "knock"})
			knock := readOwnershipMessage(t, ctx, gatewayConn)
			writeOwnershipMessage(t, ctx, gatewayConn, map[string]any{"type": "nonce", "conn_id": knock["conn_id"], "value": "n", "account_required": true})
			require.Equal(t, true, readOwnershipMessage(t, ctx, browserConn)["account_required"])

			if tc.token != "" {
				writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "account", "token": tc.token})
				reply := readOwnershipMessage(t, ctx, browserConn)
				require.Equal(t, tc.reply, reply["type"])
				if tc.reason != "" {
					require.Equal(t, tc.reason, reply["reason"])
				} else {
					require.Equal(t, tc.email, reply["email"])
				}
			}
			writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "join", "account_verified": true, "account_email": "forged@example.com"})
			join := readOwnershipMessage(t, ctx, gatewayConn)
			require.Equal(t, "join", join["type"])
			require.Equal(t, tc.email != "", join["account_verified"])
			require.Equal(t, tc.email, join["account_email"])
			require.NotContains(t, join, "token")
		})
	}
}

func TestBrowserWSForgetsAccountAfterFailedCheck(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gatewayConn := dialGatewayAndHello(t, serverURL, createTestGatewayAPIKey(t, testApp), "gateway")
	defer gatewayConn.CloseNow()
	writeOwnershipMessage(t, ctx, gatewayConn, map[string]any{"type": "register_share", "share_url": "ocs://example", "code": "ACCOUNT02"})
	require.Equal(t, "share_registered", readOwnershipMessage(t, ctx, gatewayConn)["type"])
	browserConn := dialBrowser(t, serverURL, "ACCOUNT02")
	defer browserConn.CloseNow()
	require.Equal(t, "ice_config", readOwnershipMessage(t, ctx, browserConn)["type"])

	for _, check := range []struct{ token, reply, email string }{
		{createRecipientToken(t, testApp, "yes@example.com", true), "account_ok", "yes@example.com"},
		{createRecipientToken(t, testApp, "no@example.com", false), "account_rejected", ""},
	} {
		writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "account", "token": check.token})
		require.Equal(t, check.reply, readOwnershipMessage(t, ctx, browserConn)["type"])
		writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "join"})
		join := readOwnershipMessage(t, ctx, gatewayConn)
		require.Equal(t, check.email != "", join["account_verified"])
		require.Equal(t, check.email, join["account_email"])
	}
}
