package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	app, cleanup := setupGatewayTestApp(t)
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
	app, cleanup := setupGatewayTestApp(t)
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

	t.Run("rejects expired or invalid Authorization header with 401 and creates no user", func(t *testing.T) {
		beforeUsers, err := app.FindAllRecords("users")
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-oauth2", nil)
		req.Header.Set("Authorization", "Bearer expired-or-invalid-token")
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: nil, Request: req},
			Record:       nil,
			ProviderName: "google",
			OAuth2User:   &auth.AuthUser{Id: "expired-link-id", Email: "expired-link@example.com"},
		}
		called := false
		err = app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			called = true
			return nil
		})
		require.False(t, called)
		require.Error(t, err)
		apiErr := apis.ToApiError(err)
		require.Equal(t, http.StatusUnauthorized, apiErr.Status)
		require.Equal(t, "Your session expired. Sign in again to link this provider.", apiErr.Message)

		afterUsers, err := app.FindAllRecords("users")
		require.NoError(t, err)
		require.Len(t, afterUsers, len(beforeUsers))
	})

	t.Run("rejects account switch during explicit linking before e.Next", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-oauth2", nil)
		req.Header.Set("Authorization", "Bearer user-b-token")
		req.Header.Set("X-ShareBridge-Link-User", user.Id)
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: other, Request: req},
			Record:       nil,
			ProviderName: "google",
			OAuth2User:   &auth.AuthUser{Id: "switched-provider-id", Email: "switched@example.com"},
		}
		called := false
		err := app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			called = true
			return nil
		})
		require.False(t, called)
		require.Error(t, err)
		apiErr := apis.ToApiError(err)
		require.Equal(t, http.StatusConflict, apiErr.Status)
		require.Equal(t, "Your active ShareBridge account changed during sign-in. Return to Account and try again.", apiErr.Message)
	})

	t.Run("allows explicit linking when X-ShareBridge-Link-User matches authenticated user", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-oauth2", nil)
		req.Header.Set("Authorization", "Bearer user-a-token")
		req.Header.Set("X-ShareBridge-Link-User", user.Id)
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: user, Request: req},
			Record:       nil,
			ProviderName: "github",
			OAuth2User:   &auth.AuthUser{Id: "matching-link-id", Email: "matching@example.com"},
		}
		called := false
		err := app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			called = true
			return nil
		})
		require.True(t, called)
		require.NoError(t, err)
	})
}
