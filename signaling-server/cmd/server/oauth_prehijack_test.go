package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/handler"
)

// CVE-2026-44166: an attacker registers the victim's email through their own
// provider account, then waits for the victim to verify it by signing in.
func TestOAuthSignInEvictsPreHijacker(t *testing.T) {
	app, mux := setupRouterForTest(t)
	bindPasswordSetHooks(app)
	app.OnRecordAuthWithOAuth2Request().BindFunc(handler.GuardOAuth2Linking)
	require.NoError(t, handler.ConfigureAuthMethods(app, &config.Config{
		GoogleClientID: "test-google", GoogleClientSecret: "fixture",
		GitHubClientID: "test-github", GitHubClientSecret: "fixture",
	}))
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := map[string]string{
			"/token":         `{"access_token":"fixture","token_type":"Bearer"}`,
			"/google":        `{"sub":"victim","email":"victim@example.com","email_verified":true}`,
			"/github":        `{"id":666,"login":"attacker"}`,
			"/github/emails": `[{"email":"attacker@example.com","primary":true,"verified":true}]`,
		}[r.URL.Path]
		_, _ = w.Write([]byte(body))
	}))
	defer provider.Close()
	users, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	for i := range users.OAuth2.Providers {
		p := &users.OAuth2.Providers[i]
		p.TokenURL, p.UserInfoURL = provider.URL+"/token", provider.URL+"/"+p.Name
	}
	signIn := func(name, createData string) (int, *core.Record, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-oauth2", strings.NewReader(
			`{"provider":"`+name+`","code":"c","codeVerifier":"v","redirectURL":"https://example.com/cb","createData":`+createData+`}`))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		var result struct{ Token string }
		_ = json.Unmarshal(res.Body.Bytes(), &result)
		user, _ := app.FindAuthRecordByToken(result.Token, core.TokenTypeAuth)
		return res.Code, user, result.Token
	}
	const hijack = `{"email":"victim@example.com","password":"attacker-password","passwordConfirm":"attacker-password"}`

	// Production locks sign-up, which already stops the attacker's first step.
	users.CreateRule = nil
	require.NoError(t, app.Save(users))
	code, _, _ := signIn("github", hijack)
	require.NotEqual(t, http.StatusOK, code)

	// With verified-only AuthRule, an unverified account planted via OAuth2
	// cannot sign in (and the transaction rolls back the unverified create).
	users.CreateRule = types.Pointer("")
	require.NoError(t, app.Save(users))
	code, _, attackerToken := signIn("github", hijack)
	require.Equal(t, http.StatusForbidden, code)
	require.Empty(t, attackerToken)
	_, err = app.FindAuthRecordByEmail("users", "victim@example.com")
	require.Error(t, err)

	// If an unverified account already exists in DB (e.g. pre-existing signup
	// or attacker's prior provider link), the victim's verified OAuth2 sign-in
	// still evicts the attacker's password and rotates tokens.
	planted := core.NewRecord(users)
	planted.SetEmail("victim@example.com")
	planted.SetPassword("attacker-password")
	require.NoError(t, app.Save(planted))
	attackerLink := core.NewExternalAuth(app)
	attackerLink.SetCollectionRef(users.Id)
	attackerLink.SetRecordRef(planted.Id)
	attackerLink.SetProvider("github")
	attackerLink.SetProviderId("666")
	require.NoError(t, app.Save(attackerLink))
	preToken, err := planted.NewAuthToken()
	require.NoError(t, err)

	code, victim, _ := signIn("google", `{}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, planted.Id, victim.Id)
	require.True(t, victim.Verified())
	require.False(t, victim.ValidatePassword("attacker-password"))
	_, err = app.FindAuthRecordByToken(preToken, core.TokenTypeAuth)
	require.Error(t, err)

	_, attacker, _ := signIn("github", `{}`)
	if attacker != nil {
		require.NotEqual(t, victim.Id, attacker.Id, "attacker's GitHub account still opens the victim's account")
	}
}
