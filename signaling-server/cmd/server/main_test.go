package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/auth"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/handler"
	"sharebridge/server/migrations"
)

func setupServerTestApp(t *testing.T) (core.App, func()) {
	t.Helper()

	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))
	require.NoError(t, migrations.AddPasswordSetField(testApp))

	return testApp, func() { testApp.Cleanup() }
}

func createServerTestUser(t *testing.T, app core.App, email string) *core.Record {
	t.Helper()

	usersCol, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	user := core.NewRecord(usersCol)
	user.SetEmail(email)
	user.SetPassword("testpassword123")
	require.NoError(t, app.Save(user))

	return user
}

func createServerTestAPIKey(t *testing.T, app core.App, userID string) *core.Record {
	t.Helper()

	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)

	record := core.NewRecord(apiKeysCol)
	record.Set("account_id", userID)
	record.Set("is_active", true)
	record.Set("label", "test key")
	require.NoError(t, app.Save(record))

	return record
}

func createServerTestSession(t *testing.T, app core.App, apiKeyID, code string, expiresAt *time.Time) *core.Record {
	t.Helper()

	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)

	record := core.NewRecord(sessionsCol)
	record.Set("code", code)
	record.Set("api_key_id", apiKeyID)
	record.Set("agent_id", "test-agent")
	if expiresAt != nil {
		dt, err := types.ParseDateTime(*expiresAt)
		require.NoError(t, err)
		record.Set("expires_at", dt)
	}
	require.NoError(t, app.Save(record))

	return record
}

func testSessionExists(t *testing.T, app core.App, code string) bool {
	t.Helper()

	records, err := app.FindRecordsByFilter(
		"sessions",
		"code = {:code}",
		"",
		1,
		0,
		map[string]any{"code": code},
	)
	require.NoError(t, err)
	return len(records) == 1
}

func setupRouterForTest(t *testing.T) (core.App, http.Handler) {
	t.Helper()
	t.Chdir("../..")

	app, cleanup := setupServerTestApp(t)
	t.Cleanup(cleanup)

	pbRouter, err := apis.NewRouter(app)
	require.NoError(t, err)
	pbRouter.BindFunc(noIndexExceptHomepage)

	// Direct link route - serves file client; JS reads code from window.location
	pbRouter.GET("/share/{code}", serveShareRedirect(app))
	pbRouter.GET("/s/{code}", handler.ServeFileNoCache("./web/index.html"))
	pbRouter.GET("/i/{key}", handler.ServeSessionFileNoCache(app, "./web/index.html", "key", "immich"))

	// Homepage (marketing)
	pbRouter.GET("/", handler.ServeFileNoCache("./web/home.html"))

	// File transfer client (manual join)
	pbRouter.GET("/join", handler.ServeFileNoCache("./web/index.html"))

	mux, err := pbRouter.BuildMux()
	require.NoError(t, err)
	return app, mux
}

func TestPasswordSetHooks(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()
	bindPasswordSetHooks(app)

	usersCol, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	createOAuthUser := func(email string) *core.Record {
		user := core.NewRecord(usersCol)
		user.SetEmail(email)
		user.SetRandomPassword()
		require.NoError(t, app.Save(user))
		return user
	}

	t.Run("create with user-chosen password sets password_set", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-password-create@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.GetBool("password_set"))
	})

	t.Run("create with random OAuth password leaves password_set false", func(t *testing.T) {
		user := createOAuthUser("hook-oauth-create@example.com")
		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.GetBool("password_set"))
	})

	t.Run("create simulating OAuth2 signup with cleared plain password", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-oauth-cleared@example.com")
		user.SetPassword("random-generated-password")
		pv, ok := user.GetRaw("password").(*core.PasswordFieldValue)
		require.True(t, ok)
		pv.Plain = ""
		require.NoError(t, app.Save(user))

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.GetBool("password_set"))
	})

	t.Run("update password hash with plain password sets password_set", func(t *testing.T) {
		user := createOAuthUser("hook-update-set@example.com")
		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.GetBool("password_set"))

		reloaded.SetPassword("newpassword123")
		require.NoError(t, app.Save(reloaded))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, again.GetBool("password_set"))
		require.True(t, again.ValidatePassword("newpassword123"))
	})

	t.Run("update with SetRandomPassword clears password_set", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-update-random@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.GetBool("password_set"))

		reloaded.SetRandomPassword()
		require.NoError(t, app.Save(reloaded))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, again.GetBool("password_set"))
	})

	t.Run("update unrelated field leaves password_set untouched", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-update-unrelated@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.GetBool("password_set"))

		reloaded.SetEmailVisibility(true)
		require.NoError(t, app.Save(reloaded))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, again.GetBool("password_set"))
	})

	t.Run("tampering with password_set on an OAuth-only account is overwritten", func(t *testing.T) {
		user := createOAuthUser("hook-tamper-oauth@example.com")
		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, reloaded.GetBool("password_set"))

		reloaded.Set("password_set", true)
		require.NoError(t, app.Save(reloaded))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, again.GetBool("password_set"))

		req := httptest.NewRequest(http.MethodGet, "/api/account/sign-in-methods", nil)
		rec := httptest.NewRecorder()
		e := &core.RequestEvent{App: app, Auth: again}
		e.Request, e.Response = req, rec
		require.NoError(t, handler.GetSignInMethods(app)(e))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp handler.SignInMethodsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		for _, method := range resp.Methods {
			if method.Provider == "password" {
				require.False(t, method.Linked)
				return
			}
		}
		t.Fatal("password sign-in method missing from response")
	})

	t.Run("clearing password_set on a password account is overwritten", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-tamper-password@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		reloaded, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, reloaded.GetBool("password_set"))

		reloaded.Set("password_set", false)
		require.NoError(t, app.Save(reloaded))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, again.GetBool("password_set"))
	})

	t.Run("stale save with IgnoreUnchangedFields preserves concurrent password change", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-stale-ignore@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		copyA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		copyB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		copyA.SetPassword("newpassword456")
		require.NoError(t, app.Save(copyA))

		afterA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, afterA.GetBool("password_set"))
		tokenKeyAfterA := afterA.GetString("tokenKey")

		copyB.Set("current_period_usage_gb", 1.25)
		require.NoError(t, app.Save(copyB.IgnoreUnchangedFields(true)))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, again.ValidatePassword("newpassword456"))
		require.False(t, again.ValidatePassword("testpassword123"))
		require.True(t, again.GetBool("password_set"))
		require.Equal(t, tokenKeyAfterA, again.GetString("tokenKey"))
		require.InDelta(t, 1.25, again.GetFloat("current_period_usage_gb"), 0.0001)
	})

	t.Run("stale full save does not clobber concurrent password change", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-stale-full@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		initialToken, err := user.NewAuthToken()
		require.NoError(t, err)

		copyA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		copyB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		// A performs a real password change, which rotates the token key.
		copyA.SetPassword("newpassword456")
		require.NoError(t, app.Save(copyA))
		tokenKeyAfterA := copyA.TokenKey()
		tokenAfterA, err := copyA.NewAuthToken()
		require.NoError(t, err)

		// B is a stale snapshot: it changes only an unrelated field and saves
		// the whole record (no IgnoreUnchangedFields), like PocketBase's OAuth2
		// flow does after its provider network calls.
		copyB.Set("current_period_usage_gb", 2.0)
		require.NoError(t, app.Save(copyB))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.True(t, again.ValidatePassword("newpassword456"))
		require.False(t, again.ValidatePassword("testpassword123"))
		require.Equal(t, tokenKeyAfterA, again.GetString("tokenKey"))
		require.True(t, again.GetBool("password_set"))
		require.InDelta(t, 2.0, again.GetFloat("current_period_usage_gb"), 0.0001)

		// A's fresh token still authenticates; the pre-change one does not.
		authRecord, err := app.FindAuthRecordByToken(tokenAfterA, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
		_, err = app.FindAuthRecordByToken(initialToken, core.TokenTypeAuth)
		require.Error(t, err)
	})

	t.Run("stale full save does not clobber concurrent password removal", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-stale-remove@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		copyA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		copyB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		// A removes the password the way the account endpoint does.
		copyA.SetRandomPassword()
		copyA.Set("password_set", false)
		require.NoError(t, app.Save(copyA))
		tokenKeyAfterA := copyA.TokenKey()
		tokenAfterA, err := copyA.NewAuthToken()
		require.NoError(t, err)

		// B is a stale snapshot loaded before the removal.
		copyB.SetVerified(true)
		require.NoError(t, app.Save(copyB))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, again.ValidatePassword("testpassword123"))
		require.Equal(t, tokenKeyAfterA, again.GetString("tokenKey"))
		require.False(t, again.GetBool("password_set"))
		require.True(t, again.Verified())

		authRecord, err := app.FindAuthRecordByToken(tokenAfterA, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
	})

	t.Run("stale OAuth full save cannot revert concurrent email change", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-oauth-email-old@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		copyA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		staleB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		freshEmail := "hook-oauth-email-new@example.com"
		copyA.SetEmail(freshEmail)
		require.NoError(t, app.Save(copyA))
		tokenKeyAfterA := copyA.TokenKey()
		tokenAfterA, err := copyA.NewAuthToken()
		require.NoError(t, err)

		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       staleB,
			OAuth2User:   &auth.AuthUser{Id: "provider-user-1", Email: freshEmail},
		}
		require.NoError(t, handler.GuardOAuth2Linking(event))
		require.Equal(t, freshEmail, event.Record.Email())

		// Simulate oauth2Submit's verified update and full save of the record.
		if !event.Record.Verified() && (event.Record.Email() == "" || event.Record.Email() == event.OAuth2User.Email) {
			event.Record.SetVerified(true)
			require.NoError(t, app.Save(event.Record))
		}

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, persisted.Email())
		require.Equal(t, tokenKeyAfterA, persisted.TokenKey())
		require.True(t, persisted.Verified())

		authRecord, err := app.FindAuthRecordByToken(tokenAfterA, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
	})

	t.Run("stale full save does not clobber concurrent email change", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-stale-email-old@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		copyA, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		copyB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		freshEmail := "hook-stale-email-new@example.com"
		copyA.SetEmail(freshEmail)
		require.NoError(t, app.Save(copyA))
		tokenKeyAfterA := copyA.TokenKey()
		tokenAfterA, err := copyA.NewAuthToken()
		require.NoError(t, err)

		copyB.Set("current_period_usage_gb", 3.5)
		require.NoError(t, app.Save(copyB))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, again.Email())
		require.Equal(t, tokenKeyAfterA, again.TokenKey())
		require.InDelta(t, 3.5, again.GetFloat("current_period_usage_gb"), 0.0001)

		authRecord, err := app.FindAuthRecordByToken(tokenAfterA, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
	})

	t.Run("repeated save of same instance does not clobber concurrent password removal", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-repeated-save@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		x, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		// X changes its password and saves; the saved baseline must refresh so
		// that earlier change is not mistaken for an intentional change later.
		x.SetPassword("firstpassword123")
		require.NoError(t, app.Save(x))
		require.Equal(t, x.GetString("password:hash"), x.Original().GetString("password:hash"))
		require.Equal(t, x.TokenKey(), x.Original().TokenKey())

		// Y removes the password the way the account endpoint does.
		y, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		y.SetRandomPassword()
		y.Set("password_set", false)
		require.NoError(t, app.Save(y))
		tokenKeyAfterY := y.TokenKey()
		tokenAfterY, err := y.NewAuthToken()
		require.NoError(t, err)

		// X updates an unrelated field and saves the whole record again.
		x.Set("current_period_usage_gb", 4.25)
		require.NoError(t, app.Save(x))

		again, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, again.ValidatePassword("firstpassword123"))
		require.Equal(t, tokenKeyAfterY, again.GetString("tokenKey"))
		require.False(t, again.GetBool("password_set"))
		require.InDelta(t, 4.25, again.GetFloat("current_period_usage_gb"), 0.0001)

		authRecord, err := app.FindAuthRecordByToken(tokenAfterY, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
	})
}

func TestOnlyHomepageIsIndexable(t *testing.T) {
	app, router := setupRouterForTest(t)
	user := createServerTestUser(t, app, "indexing@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)
	const key = "ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ"
	session := createServerTestSession(t, app, apiKey.Id, key, nil)
	session.Set("share_type", "immich")
	require.NoError(t, app.Save(session))

	for _, tc := range []struct {
		path   string
		status int
		robots string
	}{
		{"/", http.StatusOK, ""},
		{"/join", http.StatusOK, "noindex"},
		{"/s/FILECODE", http.StatusOK, "noindex"},
		{"/i/" + key, http.StatusOK, "noindex"},
		{"/share/" + key, http.StatusFound, "noindex"},
		{"/share/MISSING1", http.StatusNotFound, "noindex"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.robots, rec.Result().Header.Get("X-Robots-Tag"))
		})
	}
}

func TestServerRoutesImmichLinksToBrowserApp(t *testing.T) {
	app, router := setupRouterForTest(t)
	user := createServerTestUser(t, app, "immich-route@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)
	session := createServerTestSession(t, app, apiKey.Id, "ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ", nil)
	session.Set("share_type", "immich")
	require.NoError(t, app.Save(session))

	req := httptest.NewRequest(http.MethodGet, "/i/ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "ShareBridge")
}

func TestServerRoutesImmichLinks404ForUnknownSession(t *testing.T) {
	_, router := setupRouterForTest(t)
	req := httptest.NewRequest(http.MethodGet, "/i/ffSw63qnIYMt_aBcDeFgHiJkLmNoPqRsTuVwXyZ", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestDeleteExpiredSessions_PreservesSessionsWithoutExpiry(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()

	user := createServerTestUser(t, app, "noexpiry@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)
	createServerTestSession(t, app, apiKey.Id, "NOEXPIRY1", nil)

	require.NoError(t, deleteExpiredSessions(app))
	require.True(t, testSessionExists(t, app, "NOEXPIRY1"))
}

func TestDeleteExpiredSessions_DeletesOnlyExpiredSessions(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()

	user := createServerTestUser(t, app, "expired@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)

	expiredAt := time.Now().UTC().Add(-1 * time.Hour)
	futureAt := time.Now().UTC().Add(1 * time.Hour)

	createServerTestSession(t, app, apiKey.Id, "EXPIRED1", &expiredAt)
	createServerTestSession(t, app, apiKey.Id, "FUTURE01", &futureAt)

	require.NoError(t, deleteExpiredSessions(app))
	require.False(t, testSessionExists(t, app, "EXPIRED1"))
	require.True(t, testSessionExists(t, app, "FUTURE01"))
}

func TestExpiredGalleryDoesNotPromptForPassword(t *testing.T) {
	app, router := setupRouterForTest(t)
	user := createServerTestUser(t, app, "expired-gallery@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)
	past := time.Now().Add(-time.Hour)
	session := createServerTestSession(t, app, apiKey.Id, "EXPIREDALBUM", &past)
	session.Set("share_type", "immich")
	require.NoError(t, app.Save(session))
	for _, path := range []string{"/i/EXPIREDALBUM", "/i/REMOVEDALBUM"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotFound, rec.Code)
		require.Contains(t, rec.Body.String(), "Ask the sender for a new link")
		require.NotContains(t, rec.Body.String(), "password-section")
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		require.Equal(t, "noindex", rec.Header().Get("X-Robots-Tag"))
	}
}
