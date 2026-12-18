package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/handler"
)

// Exercise PocketBase's real provider adapters, router and persistence. Only
// the external token and user-info endpoints are replaced by local fixtures.
func TestOAuthProviderSignIn(t *testing.T) {
	app, mux := setupRouterForTest(t)
	bindPasswordSetHooks(app)
	app.OnRecordAuthWithOAuth2Request().BindFunc(handler.GuardOAuth2Linking)
	require.NoError(t, handler.ConfigureAuthMethods(app, &config.Config{
		GoogleClientID: "test-google", GoogleClientSecret: "fixture",
		GitHubClientID: "test-github", GitHubClientSecret: "fixture",
	}))

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			if r.FormValue("code_verifier") == "" || r.FormValue("redirect_uri") != "https://example.com/oauth2/callback" {
				http.Error(w, "missing verifier or redirect", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"fixture","token_type":"Bearer"}`))
		case "/google":
			_, _ = w.Write([]byte(`{"sub":"123","email":"google@example.com","email_verified":true}`))
		case "/github":
			_, _ = w.Write([]byte(`{"id":456,"login":"test-user"}`))
		case "/github/emails":
			_, _ = w.Write([]byte(`[{"email":"github@example.com","primary":true,"verified":true}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	users, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	for i := range users.OAuth2.Providers {
		p := &users.OAuth2.Providers[i]
		p.TokenURL = provider.URL + "/token"
		p.UserInfoURL = provider.URL + "/" + p.Name
	}
	require.NoError(t, app.Save(users))

	for _, name := range []string{"google", "github"} {
		t.Run(name, func(t *testing.T) {
			// Start with a clean signup, then unlink and repeat against the
			// same unverified email. Both paths must return the same user.
			var id, previousKey string
			for attempt := range 3 {
				body := `{"provider":"` + name + `","code":"test-code","codeVerifier":"test-verifier","redirectURL":"https://example.com/oauth2/callback"}`
				req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-oauth2", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				require.Equal(t, http.StatusOK, res.Code, res.Body.String())
				var result struct{ Token string }
				require.NoError(t, json.Unmarshal(res.Body.Bytes(), &result))
				user, err := app.FindAuthRecordByToken(result.Token, core.TokenTypeAuth)
				require.NoError(t, err)
				require.Equal(t, name+"@example.com", user.Email())
				require.True(t, user.Verified())
				require.False(t, user.GetBool("password_set"))
				if id == "" {
					id = user.Id
				}
				require.Equal(t, id, user.Id)
				links, err := app.FindAllExternalAuthsByRecord(user)
				require.NoError(t, err)
				require.Len(t, links, 1)
				require.Equal(t, name, links[0].Provider())
				if attempt == 1 {
					require.NoError(t, app.Delete(links[0]))
					user.SetVerified(false)
					user.SetPassword("temporary-password")
					require.NoError(t, app.Save(user))
					previousKey = user.TokenKey()
				} else if attempt == 2 {
					require.False(t, user.ValidatePassword("temporary-password"))
					require.NotEqual(t, previousKey, user.TokenKey())
				}
			}
		})
	}
}
