package handler

import (
	"context"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestBrowserWSTellsAgentWhetherAccountIsVerified(t *testing.T) {
	testApp, serverURL, cleanup := setupBrowserWSTest(t)
	defer cleanup()
	owner, err := createTestAccountWithQuota(testApp, "owner@example.com", 10, 0)
	require.NoError(t, err)
	apiKey, err := createTestAPIKeyForUser(testApp, owner.Id, "secret")
	require.NoError(t, err)
	_, err = createTestSessionWithAPIKey(testApp, apiKey.Id, "agent", "ACCOUNT01")
	require.NoError(t, err)

	token := func(email string, verified bool) string {
		user, err := createTestAccountWithQuota(testApp, email, 10, 0)
		require.NoError(t, err)
		user.SetVerified(verified)
		require.NoError(t, testApp.Save(user))
		value, err := user.NewAuthToken()
		require.NoError(t, err)
		return value
	}
	superusers, err := testApp.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	admin := core.NewRecord(superusers)
	admin.SetEmail("admin@example.com")
	admin.SetPassword("testpassword123")
	require.NoError(t, testApp.Save(admin))
	adminToken, err := admin.NewAuthToken()
	require.NoError(t, err)

	agentConn := dialAgentAndHello(t, serverURL, apiKey.Id+".secret", "agent")
	defer agentConn.CloseNow()
	register := map[string]any{"type": "register_share", "share_url": "ocs://example", "code": "ACCOUNT01"}
	writeOwnershipMessage(t, context.Background(), agentConn, register)
	require.Equal(t, "share_registered", readOwnershipMessage(t, context.Background(), agentConn)["type"])

	for _, tc := range []struct {
		name, token, reply, reason string
		verified                   bool
	}{
		{name: "verified", token: token("yes@example.com", true), reply: "account_ok", verified: true},
		{name: "unverified", token: token("no@example.com", false), reply: "account_rejected", reason: "unverified"},
		{name: "invalid token", token: "nope", reply: "account_rejected", reason: "sign_in"},
		{name: "other collection", token: adminToken, reply: "account_rejected", reason: "sign_in"},
		{name: "browser claims it is verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			browserConn := dialBrowser(t, serverURL, "ACCOUNT01")
			defer browserConn.CloseNow()
			require.Equal(t, "ice_config", readOwnershipMessage(t, ctx, browserConn)["type"])

			writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "knock"})
			knock := readOwnershipMessage(t, ctx, agentConn)
			writeOwnershipMessage(t, ctx, agentConn, map[string]any{"type": "nonce", "conn_id": knock["conn_id"], "value": "n", "account_required": true})
			require.Equal(t, true, readOwnershipMessage(t, ctx, browserConn)["account_required"])

			if tc.token != "" {
				writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "account", "token": tc.token})
				reply := readOwnershipMessage(t, ctx, browserConn)
				require.Equal(t, tc.reply, reply["type"])
				if tc.reason != "" {
					require.Equal(t, tc.reason, reply["reason"])
				}
			}
			writeOwnershipMessage(t, ctx, browserConn, map[string]any{"type": "join", "account_verified": true})
			join := readOwnershipMessage(t, ctx, agentConn)
			require.Equal(t, "join", join["type"])
			require.Equal(t, tc.verified, join["account_verified"])
			require.NotContains(t, join, "token")
		})
	}
}
