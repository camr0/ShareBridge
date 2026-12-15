package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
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

func clearTestPassword(t *testing.T, app core.App, user *core.Record) {
	t.Helper()
	user.SetPassword("")
	require.NoError(t, app.SaveNoValidate(user))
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
	t.Run("sets password when none is linked", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "set-password-none@example.com")
		require.NoError(t, err)
		clearTestPassword(t, app, user)
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-set-1")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodPost, "/api/account/sign-in-methods/password",
			`{"current_password":"","new_password":"newpassword123"}`, nil, SetSignInMethodPassword(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.NotEmpty(t, resp.Token)
		require.True(t, methodByName(t, resp, providerPassword).Linked)

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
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

	t.Run("allowed once Google is linked", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "delete-password-allowed@example.com")
		require.NoError(t, err)
		linkTestExternalAuth(t, app, user.Id, providerGoogle, "google-delete-1")

		rec := invokeSignInMethodsHandler(t, app, user, http.MethodDelete, "/api/account/sign-in-methods/password",
			`{"current_password":"testpassword123"}`, nil, DeleteSignInMethodPassword(app))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		resp := decodeSignInMethodsResponse(t, rec)
		require.NotEmpty(t, resp.Token)
		require.False(t, methodByName(t, resp, providerPassword).Linked)
		require.True(t, methodByName(t, resp, providerGoogle).Linked)

		reloadedByToken, err := app.FindAuthRecordByToken(resp.Token, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, reloadedByToken.Id)

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.ValidatePassword("testpassword123"))
	})

	t.Run("rejects when password is not linked", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "delete-password-unset@example.com")
		require.NoError(t, err)
		clearTestPassword(t, app, user)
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

	t.Run("blocked when provider is the last usable method", func(t *testing.T) {
		app, cleanup := setupAgentTestApp(t)
		defer cleanup()
		require.NoError(t, ConfigureAuthMethods(app, fullAuthConfig()))

		user, err := createTestUser(app, "unlink-google-last@example.com")
		require.NoError(t, err)
		clearTestPassword(t, app, user)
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
		{name: "logged-in account matching another account", auth: userA, record: userB, wantError: true},
		{name: "signed-out sign-in", auth: nil, record: userB, wantError: false},
		{name: "no matched record", auth: userA, record: nil, wantError: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &core.RecordAuthWithOAuth2RequestEvent{
				RequestEvent: &core.RequestEvent{Auth: tt.auth},
				Record:       tt.record,
			}
			err := GuardOAuth2Linking(event)
			if tt.wantError {
				require.ErrorContains(t, err, "already linked to another ShareBridge account")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
