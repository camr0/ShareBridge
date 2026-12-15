package handler

import (
	"encoding/json"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/auth"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/config"
)

func TestIsLastUsableSignInMethod(t *testing.T) {
	methods := []SignInMethod{{"password", true, true}, {"google", true, false}, {"github", false, true}}
	require.True(t, isLastUsableSignInMethod(methods, "password"))
	for _, name := range []string{"google", "github", "unknown"} {
		require.False(t, isLastUsableSignInMethod(methods, name))
	}
	methods[1].Linked = true
	require.False(t, isLastUsableSignInMethod(methods, "google"))
}

func TestConfigureAuthMethods(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()
	check := func(cfg config.Config, count int) *core.Collection {
		t.Helper()
		require.NoError(t, ConfigureAuthMethods(app, &cfg))
		col, err := app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		require.Equal(t, cfg.AuthPasswordEnabled, col.PasswordAuth.Enabled)
		require.Equal(t, count > 0, col.OAuth2.Enabled)
		require.Len(t, col.OAuth2.Providers, count)
		return col
	}
	full := config.Config{AuthPasswordEnabled: true,
		GoogleClientID: "google", GoogleClientSecret: "g-secret",
		GitHubClientID: "github", GitHubClientSecret: "gh-secret",
	}
	check(full, 2)
	col := check(full, 2)
	for name, secret := range map[string]string{"google": "g-secret", "github": "gh-secret"} {
		p, ok := col.OAuth2.GetProviderConfig(name)
		require.True(t, ok)
		require.Equal(t, name, p.ClientId)
		require.Equal(t, secret, p.ClientSecret)
	}
	check(config.Config{AuthPasswordEnabled: true, GoogleClientID: "google", GitHubClientSecret: "fixture"}, 0)
	check(config.Config{}, 0)
}

func TestGuardOAuth2Linking(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()
	app.OnRecordAuthWithOAuth2Request().BindFunc(GuardOAuth2Linking)
	stale, err := createTestUser(app, "old@example.com")
	require.NoError(t, err)
	user, err := app.FindRecordById("users", stale.Id)
	require.NoError(t, err)
	user.SetEmail("new@example.com")
	require.NoError(t, app.Save(user))
	other, err := createTestUser(app, "other@example.com")
	require.NoError(t, err)
	link := core.NewExternalAuth(app)
	link.SetCollectionRef(user.Collection().Id)
	link.SetRecordRef(user.Id)
	link.SetProvider("google")
	link.SetProviderId("linked")
	require.NoError(t, app.Save(link))

	for _, tc := range []struct {
		name              string
		loggedIn, matched *core.Record
		providerID, email string
		conflict          string
	}{
		{"new signup", nil, nil, "new", "signup@example.com", ""},
		{"no match", user, nil, "new", "signup@example.com", ""},
		{"link to self", user, stale, "new", "another@example.com", ""},
		{"known link", nil, stale, "linked", "another@example.com", ""},
		{"email match", nil, stale, "new", user.Email(), ""},
		{"email changed", nil, stale, "new", stale.Email(), "This account's email changed during sign-in. Please try again."},
		{"different user", other, stale, "linked", user.Email(), "This sign-in account is already linked to another ShareBridge account."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := &core.RecordAuthWithOAuth2RequestEvent{
				RequestEvent: &core.RequestEvent{App: app, Auth: tc.loggedIn}, Record: tc.matched,
				ProviderName: "google", OAuth2User: &auth.AuthUser{Id: tc.providerID, Email: tc.email},
			}
			called := false
			err := app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
				called = true
				require.True(t, e.App.IsTransactional())
				if tc.matched != nil {
					require.Equal(t, user.Email(), e.Record.Email())
					require.Equal(t, user.TokenKey(), e.Record.TokenKey())
				}
				return nil
			})
			require.Equal(t, tc.conflict == "", called)
			if tc.conflict == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			apiErr := apis.ToApiError(err)
			require.Equal(t, 409, apiErr.Status)
			require.Equal(t, tc.conflict, apiErr.Message)
			payload, err := json.Marshal(apiErr)
			require.NoError(t, err)
			require.JSONEq(t, `{"status":409,"message":"`+tc.conflict+`","data":{}}`, string(payload))
		})
	}
	require.Equal(t, 500, apis.ToApiError(GuardOAuth2Linking(&core.RecordAuthWithOAuth2RequestEvent{})).Status)
}
