package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/auth"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/config"
)

func fullAuthConfig() *config.Config {
	return &config.Config{
		AuthPasswordEnabled: true,
		GoogleClientID:      "google-client-id",
		GoogleClientSecret:  "google-client-secret",
		GitHubClientID:      "github-client-id",
		GitHubClientSecret:  "github-client-secret",
	}
}

func linkTestExternalAuth(t *testing.T, app core.App, userID, provider, providerID string) {
	t.Helper()
	usersCol, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	ea := core.NewExternalAuth(app)
	ea.SetCollectionRef(usersCol.Id)
	ea.SetRecordRef(userID)
	ea.SetProvider(provider)
	ea.SetProviderId(providerID)
	require.NoError(t, app.Save(ea))
}

func invokeSignInMethodsHandler(
	t *testing.T,
	app core.App,
	user *core.Record,
	method, target, body string,
	pathValues map[string]string,
	handlerFn func(*core.RequestEvent) error,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	e := &core.RequestEvent{App: app, Auth: user}
	e.Request = req
	e.Response = rec
	require.NoError(t, handlerFn(e))
	return rec
}

func decodeSignInMethodsResponse(t *testing.T, rec *httptest.ResponseRecorder) SignInMethodsResponse {
	t.Helper()
	var resp SignInMethodsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func methodByName(t *testing.T, resp SignInMethodsResponse, provider string) SignInMethod {
	t.Helper()
	for _, m := range resp.Methods {
		if m.Provider == provider {
			return m
		}
	}
	t.Fatalf("missing sign-in method %q in %+v", provider, resp.Methods)
	return SignInMethod{}
}

// createOAuthTestUser mirrors an account created through PocketBase's OAuth2
// flow: the password field holds a random hashed password (so the required
// field is valid) while password_set is false because no real password exists.
func createOAuthTestUser(t *testing.T, app core.App, email string) *core.Record {
	t.Helper()
	usersCol, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	user := core.NewRecord(usersCol)
	user.SetEmail(email)
	user.SetRandomPassword()
	user.Set("password_set", false)
	user.Set("relay_quota_gb", 50.0)
	user.Set("current_period_usage_gb", 0.0)
	user.Set("quota_period_start", time.Now().UTC())
	user.Set("quota_period_end", time.Now().UTC().Add(30*24*time.Hour))
	require.NoError(t, app.Save(user))
	return user
}

func TestGetSignInMethods(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))
	user, err := createTestUser(app, "methods-list@example.com")
	require.NoError(t, err)
	linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-user-1")

	rec := invokeSignInMethodsHandler(t, app, user, http.MethodGet, "/api/account/sign-in-methods", "", nil, GetSignInMethods(app))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := decodeSignInMethodsResponse(t, rec)
	require.Len(t, resp.Methods, 3)
	require.Equal(t, SignInMethod{Provider: providerPassword, Available: true, Linked: true}, methodByName(t, resp, providerPassword))
	require.Equal(t, SignInMethod{Provider: providerGoogle, Available: true, Linked: true}, methodByName(t, resp, providerGoogle))
	require.Equal(t, SignInMethod{Provider: providerGitHub, Available: true, Linked: false}, methodByName(t, resp, providerGitHub))
	require.Empty(t, resp.Token)
}

func TestGetSignInMethods_AvailabilityFollowsCollectionConfig(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	cfg := &config.Config{
		AuthPasswordEnabled: false,
		GoogleClientID:      "google-client-id",
		GoogleClientSecret:  "google-client-secret",
	}
	require.NoError(t, ConfigureAuthMethods(app, cfg))
	user, err := createTestUser(app, "methods-availability@example.com")
	require.NoError(t, err)

	rec := invokeSignInMethodsHandler(t, app, user, http.MethodGet, "/api/account/sign-in-methods", "", nil, GetSignInMethods(app))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := decodeSignInMethodsResponse(t, rec)
	require.False(t, methodByName(t, resp, providerPassword).Available)
	require.True(t, methodByName(t, resp, providerGoogle).Available)
	require.False(t, methodByName(t, resp, providerGitHub).Available)
}

func TestSetSignInMethodPassword(t *testing.T) {
	t.Run("sets password on OAuth-only account without current password", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user := createOAuthTestUser(t, app, "set-password-none@example.com")
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-set-1")

		pv, ok := user.GetRaw("password").(*core.PasswordFieldValue)
		require.True(t, ok)
		require.NotEmpty(t, pv.Hash, "OAuth-created account should still have a random password hash")

		listRec := invokeSignInMethodsHandler(t, app, user, http.MethodGet, "/api/account/sign-in-methods", "", nil, GetSignInMethods(app))
		require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
		require.False(t, methodByName(t, decodeSignInMethodsResponse(t, listRec), providerPassword).Linked)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"","new_password":"newpassword123"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.NotEmpty(t, resp.Token)
		require.True(t, methodByName(t, resp, providerPassword).Linked)

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.GetBool("password_set"))
		require.True(t, reloaded.ValidatePassword("newpassword123"))
	})

	t.Run("rejects wrong current password", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "set-password-wrong@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"wrongpassword","new_password":"newpassword123"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Current password is incorrect.")

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.ValidatePassword("testpassword123"))
	})

	t.Run("rejects empty new password", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "set-password-empty@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123","new_password":""}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("changes password with correct current password and returns token", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "set-password-change@example.com")
		require.NoError(t, err)
		oldToken, err := user.NewAuthToken()
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123","new_password":"newpassword123"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.NotEmpty(t, resp.Token)
		require.True(t, methodByName(t, resp, providerPassword).Linked)

		// The returned token must work after the tokenKey rotation, and the old
		// token from before the password change must be invalidated.
		_, err = app.FindAuthRecordByToken(oldToken, core.TokenTypeAuth)
		require.Error(t, err)
		reloadedByToken, err := app.FindAuthRecordByToken(resp.Token, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, reloadedByToken.Id)

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.ValidatePassword("newpassword123"))
		require.False(t, reloaded.ValidatePassword("testpassword123"))
	})

	t.Run("maps password validation errors to readable 400", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "set-password-short@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123","new_password":"short"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, strings.ToLower(rec.Body.String()), "8 character")
	})

	t.Run("rejects when password auth is disabled", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		cfg := fullAuthConfig()
		cfg.AuthPasswordEnabled = false
		require.NoError(t, ConfigureAuthMethods(app, cfg))

		user, err := createTestUser(app, "set-password-disabled@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123","new_password":"newpassword123"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Password sign-in is disabled.")
	})
}

func TestDeleteSignInMethodPassword(t *testing.T) {
	t.Run("blocked when password is the last usable method", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "delete-password-last@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123"}`, nil, DeleteSignInMethodPassword(app))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "At least one sign-in method is required.")

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.ValidatePassword("testpassword123"))
	})

	t.Run("allowed once Google is linked and leaves a valid record with rotated tokens", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "delete-password-allowed@example.com")
		require.NoError(t, err)
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-delete-1")
		oldToken, err := user.NewAuthToken()
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123"}`, nil, DeleteSignInMethodPassword(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.NotEmpty(t, resp.Token)
		require.False(t, methodByName(t, resp, providerPassword).Linked)
		require.True(t, methodByName(t, resp, providerGoogle).Linked)

		// The pre-removal token is rejected; the returned token authenticates.
		_, err = app.FindAuthRecordByToken(oldToken, core.TokenTypeAuth)
		require.Error(t, err)
		reloadedByToken, err := app.FindAuthRecordByToken(resp.Token, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, reloadedByToken.Id)

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.GetBool("password_set"))
		require.False(t, reloaded.ValidatePassword("testpassword123"))
		pv, ok := reloaded.GetRaw("password").(*core.PasswordFieldValue)
		require.True(t, ok)
		require.NotEmpty(t, pv.Hash, "record should keep a random unusable password hash")

		// The record stays valid for subsequent ordinary saves (e.g. quota rollover).
		reloaded.Set("relay_quota_gb", 75.0)
		require.NoError(t, app.Save(reloaded))
		updated, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, 75.0, updated.GetFloat("relay_quota_gb"))
	})

	t.Run("rejects when password is not linked", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user := createOAuthTestUser(t, app, "delete-password-unset@example.com")
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-delete-2")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/password",
			`{"current_password":""}`, nil, DeleteSignInMethodPassword(app))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Password sign-in is not set.")
	})

	t.Run("rejects wrong current password", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "delete-password-wrong@example.com")
		require.NoError(t, err)
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-delete-3")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/password",
			`{"current_password":"wrongpassword"}`, nil, DeleteSignInMethodPassword(app))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Current password is incorrect.")
	})
}

func TestDeleteSignInMethodOAuth2(t *testing.T) {
	t.Run("unlinks provider when another usable method exists", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "unlink-google-ok@example.com")
		require.NoError(t, err)
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-unlink-1")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/google",
			`{}`, map[string]string{"provider": providerGoogle}, DeleteSignInMethodOAuth2(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.False(t, methodByName(t, resp, providerGoogle).Linked)
		require.True(t, methodByName(t, resp, providerPassword).Linked)
		require.Empty(t, resp.Token)
	})

	t.Run("blocked when provider is the last usable method on an OAuth-only account", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user := createOAuthTestUser(t, app, "unlink-google-last@example.com")
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-unlink-2")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/google",
			`{}`, map[string]string{"provider": providerGoogle}, DeleteSignInMethodOAuth2(app))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "At least one sign-in method is required.")

		externalAuths, err := app.FindAllExternalAuthsByRecord(user)
		require.NoError(t, err)
		require.Len(t, externalAuths, 1)
		require.Equal(t, providerGoogle, externalAuths[0].Provider())
	})

	t.Run("rejects provider that is not linked", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "unlink-github-unset@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/github",
			`{}`, map[string]string{"provider": providerGitHub}, DeleteSignInMethodOAuth2(app))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "not connected")
	})

	t.Run("rejects unknown provider with 404", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "unlink-unknown@example.com")
		require.NoError(t, err)

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/gitlab",
			`{}`, map[string]string{"provider": "gitlab"}, DeleteSignInMethodOAuth2(app))
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

func TestConcurrentSignInMethodRemovalsKeepOneMethod(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()
	require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

	user, err := createTestUser(app, "concurrent-remove@example.com")
	require.NoError(t, err)
	linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-concurrent-1")

	type result struct {
		code int
		body string
		err  error
	}
	run := func(fn func(*core.RequestEvent) error, method, target, body string, pathValues map[string]string) result {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		for k, v := range pathValues {
			req.SetPathValue(k, v)
		}
		rec := httptest.NewRecorder()
		ev := &core.RequestEvent{App: app, Auth: user}
		ev.Request = req
		ev.Response = rec
		err := fn(ev)
		return result{code: rec.Code, body: rec.Body.String(), err: err}
	}

	start := make(chan struct{})
	passwordResult := make(chan result, 1)
	oauthResult := make(chan result, 1)
	go func() {
		<-start
		passwordResult <- run(DeleteSignInMethodPassword(app), http.MethodDelete,
			"/api/account/sign-in-methods/password", `{"current_password":"testpassword123"}`, nil)
	}()
	go func() {
		<-start
		oauthResult <- run(DeleteSignInMethodOAuth2(app), http.MethodDelete,
			"/api/account/sign-in-methods/google", `{}`, map[string]string{"provider": providerGoogle})
	}()
	close(start)

	pw := <-passwordResult
	oa := <-oauthResult
	require.NoError(t, pw.err, pw.body)
	require.NoError(t, oa.err, oa.body)
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{pw.code, oa.code},
		"password body: %s; oauth body: %s", pw.body, oa.body)
	conflictBody := pw.body
	if pw.code == http.StatusOK {
		conflictBody = oa.body
	}
	require.Contains(t, conflictBody, "At least one sign-in method is required.")

	reloaded, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	methods, err := loadSignInMethods(app, reloaded)
	require.NoError(t, err)
	usable := 0
	for _, m := range methods {
		if m.Available && m.Linked {
			usable++
		}
	}
	require.GreaterOrEqual(t, usable, 1, "at least one usable sign-in method must remain: %+v", methods)
}

func TestIsLastUsableSignInMethod(t *testing.T) {
	methods := []SignInMethod{
		{Provider: providerPassword, Available: true, Linked: true},
		{Provider: providerGoogle, Available: true, Linked: false},
		{Provider: providerGitHub, Available: false, Linked: true},
	}

	tests := []struct {
		name     string
		methods  []SignInMethod
		provider string
		expected bool
	}{
		{
			name:     "sole usable linked method is last",
			methods:  methods,
			provider: providerPassword,
			expected: true,
		},
		{
			name:     "unlinked available method is not last",
			methods:  methods,
			provider: providerGoogle,
			expected: false,
		},
		{
			name:     "unavailable linked method is not usable and not last",
			methods:  methods,
			provider: providerGitHub,
			expected: false,
		},
		{
			name: "two usable linked methods allow removal",
			methods: []SignInMethod{
				{Provider: providerPassword, Available: true, Linked: true},
				{Provider: providerGoogle, Available: true, Linked: true},
			},
			provider: providerGoogle,
			expected: false,
		},
		{
			name:     "unknown provider",
			methods:  methods,
			provider: "gitlab",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, IsLastUsableSignInMethod(tt.methods, tt.provider))
		})
	}
}

func TestConfigureAuthMethods(t *testing.T) {
	t.Run("disables password auth", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()

		require.NoError(t, ConfigureAuthMethods(app, &config.Config{AuthPasswordEnabled: false}))

		usersCol, err := app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		require.False(t, usersCol.PasswordAuth.Enabled)
		require.False(t, usersCol.OAuth2.Enabled)
		require.Empty(t, usersCol.OAuth2.Providers)
	})

	t.Run("writes google and github providers from config", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()

		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))
		// A second call with unchanged config must also succeed (no-op save).
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		usersCol, err := app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		require.True(t, usersCol.PasswordAuth.Enabled)
		require.True(t, usersCol.OAuth2.Enabled)
		require.Len(t, usersCol.OAuth2.Providers, 2)

		google, ok := usersCol.OAuth2.GetProviderConfig(providerGoogle)
		require.True(t, ok)
		require.Equal(t, "google-client-id", google.ClientId)
		require.Equal(t, "google-client-secret", google.ClientSecret)

		github, ok := usersCol.OAuth2.GetProviderConfig(providerGitHub)
		require.True(t, ok)
		require.Equal(t, "github-client-id", github.ClientId)
		require.Equal(t, "github-client-secret", github.ClientSecret)
	})

	t.Run("ignores partially configured providers", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()

		require.NoError(t, ConfigureAuthMethods(app, &config.Config{
			AuthPasswordEnabled: true,
			GoogleClientID:      "google-client-id",
			GitHubClientSecret:  "github-client-secret",
		}))

		usersCol, err := app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		require.True(t, usersCol.PasswordAuth.Enabled)
		require.False(t, usersCol.OAuth2.Enabled)
		require.Empty(t, usersCol.OAuth2.Providers)
	})
}

func TestGuardOAuth2Linking(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	userA, err := createTestUser(app, "guard-a@example.com")
	require.NoError(t, err)
	userB, err := createTestUser(app, "guard-b@example.com")
	require.NoError(t, err)

	tests := []struct {
		name      string
		auth      *core.Record
		record    *core.Record
		wantError bool
	}{
		{name: "logged-in account linking itself", auth: userA, record: userA, wantError: false},
		{name: "signed-out sign-in", auth: nil, record: userB, wantError: false},
		{name: "no matched record", auth: userA, record: nil, wantError: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &core.RecordAuthWithOAuth2RequestEvent{
				RequestEvent: &core.RequestEvent{App: app, Auth: tt.auth},
				Record:       tt.record,
			}
			require.NoError(t, GuardOAuth2Linking(event))
		})
	}

	t.Run("logged-in account matching another account returns 409 ApiError", func(t *testing.T) {
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: userA},
			Record:       userB,
		}
		err := GuardOAuth2Linking(event)
		require.Error(t, err)

		apiErr := apis.ToApiError(err)
		require.Equal(t, http.StatusConflict, apiErr.Status)
		require.Equal(t, "This sign-in account is already linked to another ShareBridge account.", apiErr.Message)

		payload, jsonErr := json.Marshal(apiErr)
		require.NoError(t, jsonErr)
		require.JSONEq(t,
			`{"status":409,"message":"This sign-in account is already linked to another ShareBridge account.","data":{}}`,
			string(payload))
	})

	t.Run("missing app returns 500 ApiError", func(t *testing.T) {
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{},
			Record:       userA,
		}
		err := GuardOAuth2Linking(event)
		require.Error(t, err)

		apiErr := apis.ToApiError(err)
		require.Equal(t, http.StatusInternalServerError, apiErr.Status)
	})

	t.Run("new OAuth signup still runs the next handler inside the transaction", func(t *testing.T) {
		app.OnRecordAuthWithOAuth2Request().UnbindAll()
		app.OnRecordAuthWithOAuth2Request().BindFunc(GuardOAuth2Linking)
		defer app.OnRecordAuthWithOAuth2Request().UnbindAll()

		called := false
		transactional := false
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			OAuth2User:   &auth.AuthUser{Id: "provider-new", Email: "guard-new@example.com"},
		}
		require.NoError(t, app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			called = true
			transactional = e.App.IsTransactional()
			return nil
		}))
		require.True(t, called)
		require.True(t, transactional)
	})
}

func TestGuardOAuth2LinkingEmailChange(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	t.Run("email-matched sign-in rejects a conflicting concurrent email change", func(t *testing.T) {
		user, err := createTestUser(app, "guard-email-old@example.com")
		require.NoError(t, err)
		stale, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		// Another request changes the account email after the stale snapshot
		// was loaded.
		freshSave, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshSave.SetEmail("guard-email-new@example.com")
		require.NoError(t, app.Save(freshSave))
		tokenKeyAfterChange := freshSave.TokenKey()

		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       stale,
			OAuth2User:   &auth.AuthUser{Id: "provider-email-1", Email: "guard-email-old@example.com"},
		}
		err = GuardOAuth2Linking(event)
		require.Error(t, err)

		apiErr := apis.ToApiError(err)
		require.Equal(t, http.StatusConflict, apiErr.Status)
		require.Equal(t, "This account's email changed during sign-in. Please try again.", apiErr.Message)

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, "guard-email-new@example.com", persisted.Email())
		require.Equal(t, tokenKeyAfterChange, persisted.TokenKey())
	})

	t.Run("logged-in linking with a differing provider email refreshes the record", func(t *testing.T) {
		user, err := createTestUser(app, "guard-link-old@example.com")
		require.NoError(t, err)
		loggedIn, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		stale, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		loggedIn.SetEmail("guard-link-new@example.com")
		require.NoError(t, app.Save(loggedIn))

		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: loggedIn},
			ProviderName: "google",
			Record:       stale,
			OAuth2User:   &auth.AuthUser{Id: "provider-email-2", Email: "other-provider@example.com"},
		}
		require.NoError(t, GuardOAuth2Linking(event))
		require.Equal(t, "guard-link-new@example.com", event.Record.Email())
	})

	t.Run("existing external auth re-login with a differing provider email refreshes the record", func(t *testing.T) {
		user, err := createTestUser(app, "guard-external-old@example.com")
		require.NoError(t, err)
		linkTestExternalAuth(t, app, user.Id, "google", "provider-email-3")

		stale, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshSave, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshSave.SetEmail("guard-external-new@example.com")
		require.NoError(t, app.Save(freshSave))

		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       stale,
			OAuth2User:   &auth.AuthUser{Id: "provider-email-3", Email: "other-provider@example.com"},
		}
		require.NoError(t, GuardOAuth2Linking(event))
		require.Equal(t, "guard-external-new@example.com", event.Record.Email())
	})
}
