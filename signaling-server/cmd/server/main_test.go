package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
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
		user.SetVerified(true)
		require.NoError(t, app.Save(user))

		staleB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		loggedIn, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		freshEmail := "hook-oauth-email-new@example.com"
		loggedIn.SetEmail(freshEmail)
		require.NoError(t, app.Save(loggedIn))
		tokenKeyAfterA := loggedIn.TokenKey()
		tokenAfterA, err := loggedIn.NewAuthToken()
		require.NoError(t, err)

		// Logged-in linking: the account is verified and e.Auth matches the
		// persisted record, so PocketBase never takes the unverified
		// random-password path.
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: loggedIn},
			ProviderName: "google",
			Record:       staleB,
			OAuth2User:   &auth.AuthUser{Id: "provider-user-1", Email: freshEmail},
		}
		require.NoError(t, handler.GuardOAuth2Linking(event))
		require.Equal(t, freshEmail, event.Record.Email())
		require.True(t, event.Record.Verified())
		require.Equal(t, tokenKeyAfterA, event.Record.TokenKey())

		// Even a full save of the refreshed record must not clobber the token.
		require.NoError(t, app.Save(event.Record))

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, persisted.Email())
		require.Equal(t, tokenKeyAfterA, persisted.TokenKey())
		require.True(t, persisted.Verified())

		authRecord, err := app.FindAuthRecordByToken(tokenAfterA, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, authRecord.Id)
	})

	t.Run("signed-out unverified OAuth sign-in resets credentials without reverting concurrent email change", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-oauth-unverified-old@example.com")
		user.SetPassword("testpassword123")
		require.False(t, user.Verified())
		require.NoError(t, app.Save(user))

		staleB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		freshEmail := "hook-oauth-unverified-new@example.com"
		emailChange, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		emailChange.SetEmail(freshEmail)
		require.NoError(t, app.Save(emailChange))
		tokenKeyAfterChange := emailChange.TokenKey()
		require.False(t, emailChange.Verified())

		// The provider email matches the concurrently persisted email, so this
		// is a signed-out, email-matched sign-in to an unverified account.
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       staleB,
			OAuth2User:   &auth.AuthUser{Id: "provider-user-2", Email: freshEmail},
		}
		require.NoError(t, handler.GuardOAuth2Linking(event))

		// Emulate PocketBase's oauth2Submit for a signed-out, unverified
		// email-matched account: it replaces the password with a random one
		// before marking the email verified.
		loggedIn := event.Auth != nil && event.Auth.Id == event.Record.Id
		require.False(t, loggedIn)
		if !loggedIn && event.Record.Email() != "" && !event.Record.Verified() {
			event.Record.SetRandomPassword()
		}
		if !event.Record.Verified() && event.Record.Email() == event.OAuth2User.Email {
			event.Record.SetVerified(true)
		}
		require.NoError(t, app.Save(event.Record))

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, persisted.Email())
		require.True(t, persisted.Verified())
		require.False(t, persisted.ValidatePassword("testpassword123"))
		require.False(t, persisted.GetBool("password_set"))
		// PocketBase rotated the token key when it reset the password.
		require.NotEqual(t, tokenKeyAfterChange, persisted.TokenKey())
	})

	t.Run("stale full save preserves verification status alongside restored email", func(t *testing.T) {
		user := core.NewRecord(usersCol)
		user.SetEmail("hook-verify-email-old@example.com")
		user.SetPassword("testpassword123")
		require.NoError(t, app.Save(user))

		staleB, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.False(t, staleB.Verified())

		// Email-change confirmation saves the new email and verified=true.
		confirm, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshEmail := "hook-verify-email-new@example.com"
		confirm.SetEmail(freshEmail)
		confirm.SetVerified(true)
		require.NoError(t, app.Save(confirm))
		tokenKeyAfterConfirm := confirm.TokenKey()
		tokenAfterConfirm, err := confirm.NewAuthToken()
		require.NoError(t, err)

		// A stale full save from the originally unverified snapshot updates an
		// unrelated field and saves the whole record.
		staleB.Set("current_period_usage_gb", 5.5)
		require.NoError(t, app.Save(staleB))

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, persisted.Email())
		require.True(t, persisted.Verified())
		require.Equal(t, tokenKeyAfterConfirm, persisted.TokenKey())
		require.InDelta(t, 5.5, persisted.GetFloat("current_period_usage_gb"), 0.0001)

		authRecord, err := app.FindAuthRecordByToken(tokenAfterConfirm, core.TokenTypeAuth)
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

func TestGuardOAuth2LinkingRunsSubmissionInTransaction(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()
	bindPasswordSetHooks(app)

	usersCol, err := app.FindCollectionByNameOrId("users")
	require.NoError(t, err)

	newUser := func(email string) *core.Record {
		user := core.NewRecord(usersCol)
		user.SetEmail(email)
		user.SetPassword("testpassword123")
		user.SetVerified(true)
		require.NoError(t, app.Save(user))
		return user
	}

	t.Run("next handler runs in the guard transaction and rolls back on error", func(t *testing.T) {
		app.OnRecordAuthWithOAuth2Request().UnbindAll()
		app.OnRecordAuthWithOAuth2Request().BindFunc(handler.GuardOAuth2Linking)

		user := newUser("guard-tx@example.com")
		stale, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshSave, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		freshEmail := "guard-tx-new@example.com"
		freshSave.SetEmail(freshEmail)
		require.NoError(t, app.Save(freshSave))
		tokenKeyAfterChange := freshSave.TokenKey()

		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: freshSave},
			ProviderName: "google",
			Record:       stale,
			OAuth2User:   &auth.AuthUser{Id: "provider-tx", Email: freshEmail},
		}

		sentinel := errors.New("submission failed")
		submissionRan := false
		transactional := false
		var seenEmail, seenTokenKey string
		err = app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			submissionRan = true
			transactional = e.App.IsTransactional()
			seenEmail = e.Record.Email()
			seenTokenKey = e.Record.TokenKey()

			// A write performed through the event's app inside Next must be
			// part of the same transaction and rolled back on error.
			e.Record.SetEmail("guard-tx-rolled-back@example.com")
			if err := e.App.Save(e.Record); err != nil {
				return err
			}
			return sentinel
		})

		require.True(t, submissionRan)
		require.True(t, transactional, "submission must run inside the guard transaction")
		require.Equal(t, freshEmail, seenEmail)
		require.Equal(t, tokenKeyAfterChange, seenTokenKey)
		require.ErrorIs(t, err, sentinel)

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, freshEmail, persisted.Email())
		require.Equal(t, tokenKeyAfterChange, persisted.TokenKey())
	})

	t.Run("concurrent email change cannot be clobbered by unverified OAuth submission", func(t *testing.T) {
		app.OnRecordAuthWithOAuth2Request().UnbindAll()
		// Mirrors the pre-fix main.go wiring: the wrapper still calls e.Next()
		// after GuardOAuth2Linking. With the fix the guard consumes Next inside
		// its transaction, so the wrapper's call is a no-op; on d1a8b24 the
		// submission ran outside the guard's transaction.
		app.OnRecordAuthWithOAuth2Request().BindFunc(func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			if err := handler.GuardOAuth2Linking(e); err != nil {
				return err
			}
			return e.Next()
		})

		user := newUser("guard-race@example.com")
		pending, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		pending.SetVerified(false)
		require.NoError(t, app.Save(pending))

		stale, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)

		changedEmail := "guard-race-changed@example.com"
		concurrentTokenKey := "concurrenttokenkey1234567890abcd"
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       stale,
			OAuth2User:   &auth.AuthUser{Id: "provider-race", Email: "guard-race@example.com"},
		}

		err = app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			// Another request confirms an email change while this request's
			// transaction is paused between the guard refresh and submission.
			_, execErr := app.ConcurrentDB().NewQuery(
				"UPDATE users SET email = {:email}, tokenKey = {:tokenKey}, verified = 1 WHERE id = {:id}",
			).Bind(dbx.Params{
				"email":    changedEmail,
				"tokenKey": concurrentTokenKey,
				"id":       user.Id,
			}).Execute()
			require.NoError(t, execErr)

			// Emulate PocketBase's oauth2Submit for a signed-out, unverified,
			// email-matched account using the event's transactional app.
			return e.App.RunInTransaction(func(txApp core.App) error {
				e.App = txApp
				if !e.Record.Verified() && e.Record.Email() != "" {
					e.Record.SetRandomPassword()
				}
				if !e.Record.Verified() && e.Record.Email() == e.OAuth2User.Email {
					e.Record.SetVerified(true)
				}
				return txApp.Save(e.Record)
			})
		})
		require.Error(t, err, "submission write must fail against a stale transaction snapshot")

		persisted, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		require.Equal(t, changedEmail, persisted.Email())
		require.Equal(t, concurrentTokenKey, persisted.TokenKey())
		require.True(t, persisted.Verified())
		require.True(t, persisted.ValidatePassword("testpassword123"))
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
