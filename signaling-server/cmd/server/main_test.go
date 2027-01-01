package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	pbRouter.BindFunc(noReferrerOnOAuthCallback)
	account := pbRouter.Group("/api/account")
	account.Bind(apis.RequireAuth())
	handler.BindSignInMethods(account)

	// Direct link route - serves file client; JS reads code from window.location
	pbRouter.GET("/share/{code}", serveShareRedirect(app))
	pbRouter.GET("/s/{code}", handler.ServeSessionFileNoCache(app, "./web/index.html", "code", ""))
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
	reload := func(t *testing.T, user *core.Record) *core.Record {
		t.Helper()
		fresh, err := app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		return fresh
	}

	t.Run("only a chosen password sets the flag", func(t *testing.T) {
		user := createServerTestUser(t, app, "chosen@example.com")
		for _, chosen := range []bool{true, false} {
			if !chosen {
				user.SetRandomPassword()
				require.NoError(t, app.Save(user))
			}
			user = reload(t, user)
			require.Equal(t, chosen, user.GetBool("password_set"))
			user.Set("password_set", !chosen)
			require.NoError(t, app.Save(user))
			require.Equal(t, chosen, reload(t, user).GetBool("password_set"))
		}
	})

	// Every stale save should keep the fresh credentials and apply its own quota change.
	for _, tc := range []struct {
		name                   string
		partial, reuse, verify bool
		change                 func(*core.Record)
	}{
		{name: "change", change: func(u *core.Record) { u.SetPassword("newpassword456") }},
		{name: "partial", partial: true, change: func(u *core.Record) { u.SetPassword("newpassword456") }},
		{name: "remove", verify: true, change: func(u *core.Record) { u.SetRandomPassword() }},
		{name: "reuse", reuse: true, change: func(u *core.Record) { u.SetRandomPassword() }},
		{name: "email", change: func(u *core.Record) { u.SetEmail("changed@example.com") }},
		{name: "confirm", change: func(u *core.Record) { u.SetEmail("confirmed@example.com"); u.SetVerified(true) }},
	} {
		t.Run("stale save/"+tc.name, func(t *testing.T) {
			user := createServerTestUser(t, app, tc.name+"@example.com")
			stale := reload(t, user)
			if tc.reuse {
				stale.SetPassword("firstpassword123")
				require.NoError(t, app.Save(stale))
				require.Empty(t, stale.GetString("password"))
				require.Equal(t, stale.TokenKey(), stale.Original().TokenKey())
			}
			fresh := reload(t, user)
			oldToken, err := fresh.NewAuthToken()
			require.NoError(t, err)
			tc.change(fresh)
			require.NoError(t, app.Save(fresh))
			token, err := fresh.NewAuthToken()
			require.NoError(t, err)

			stale.IgnoreUnchangedFields(tc.partial)
			if tc.verify {
				stale.SetVerified(true)
			}
			stale.Set("current_period_usage_gb", 4.25)
			require.NoError(t, app.Save(stale))

			got, err := app.FindAuthRecordByToken(token, core.TokenTypeAuth)
			require.NoError(t, err)
			require.Equal(t, user.Id, got.Id)
			require.Equal(t, fresh.Email(), got.Email())
			require.Equal(t, tc.verify || fresh.Verified(), got.Verified())
			require.Equal(t, fresh.TokenKey(), got.TokenKey())
			require.Equal(t, fresh.GetString("password:hash"), got.GetString("password:hash"))
			require.Equal(t, fresh.GetBool("password_set"), got.GetBool("password_set"))
			require.Equal(t, 4.25, got.GetFloat("current_period_usage_gb"))
			if token != oldToken {
				_, err = app.FindAuthRecordByToken(oldToken, core.TokenTypeAuth)
				require.Error(t, err)
			}
		})
	}

	for _, verifyFirst := range []bool{false, true} {
		order := "email-first"
		if verifyFirst {
			order = "verification-first"
		}
		t.Run("verification stays with its email/"+order, func(t *testing.T) {
			user := createServerTestUser(t, app, order+"@example.com")
			verify, change := reload(t, user), reload(t, user)
			verify.SetVerified(true)
			change.SetEmail("new-" + order + "@example.com")
			first, second := change, verify
			if verifyFirst {
				first, second = verify, change
			}
			require.NoError(t, app.Save(first))
			require.NoError(t, app.Save(second))

			got := reload(t, user)
			require.Equal(t, "new-"+order+"@example.com", got.Email())
			require.False(t, got.Verified())
		})
	}
}

func TestGuardOAuth2LinkingRunsSubmissionInTransaction(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()
	bindPasswordSetHooks(app)

	hook := app.OnRecordAuthWithOAuth2Request()
	hook.BindFunc(handler.GuardOAuth2Linking)

	t.Run("refresh and rollback", func(t *testing.T) {
		stale := createServerTestUser(t, app, "before@example.com")
		fresh, err := app.FindRecordById("users", stale.Id)
		require.NoError(t, err)
		fresh.SetEmail("after@example.com")
		fresh.SetVerified(true)
		require.NoError(t, app.Save(fresh))
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app, Auth: fresh}, Record: stale,
			ProviderName: "google", OAuth2User: &auth.AuthUser{Id: "provider", Email: fresh.Email()},
		}
		sentinel := errors.New("submission failed")
		err = hook.Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
			require.True(t, e.App.IsTransactional())
			require.Equal(t, fresh.Email(), e.Record.Email())
			require.True(t, e.Record.Verified())
			require.Equal(t, fresh.TokenKey(), e.Record.TokenKey())
			e.Record.SetEmail("rolled-back@example.com")
			if err := e.App.Save(e.Record); err != nil {
				return err
			}
			return sentinel
		})
		require.ErrorIs(t, err, sentinel)
		persisted, err := app.FindRecordById("users", stale.Id)
		require.NoError(t, err)
		require.Equal(t, fresh.Email(), persisted.Email())
		require.Equal(t, fresh.TokenKey(), persisted.TokenKey())
	})

	t.Run("concurrent email change wins over a stale submission", func(t *testing.T) {
		user := createServerTestUser(t, app, "guard-race@example.com")
		changedEmail := "guard-race-changed@example.com"
		concurrentTokenKey := "concurrenttokenkey1234567890abcd"
		event := &core.RecordAuthWithOAuth2RequestEvent{
			RequestEvent: &core.RequestEvent{App: app},
			ProviderName: "google",
			Record:       user,
			OAuth2User:   &auth.AuthUser{Id: "provider-race", Email: "guard-race@example.com"},
		}

		err := hook.Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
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
	createServerTestSession(t, app, apiKey.Id, "FILECODE", nil)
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

func TestOAuthCallbackSecurityHeaders(t *testing.T) {
	_, router := setupRouterForTest(t)
	for _, path := range []string{"/login", "/register", "/account", "/oauth2/callback", "/join"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, "same-origin", rec.Header().Get("Cross-Origin-Opener-Policy"), path)
		if path == "/oauth2/callback" {
			require.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"), path)
		} else {
			require.Empty(t, rec.Header().Get("Referrer-Policy"), path)
		}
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

func TestExpiredSharesDoNotPromptForPassword(t *testing.T) {
	app, router := setupRouterForTest(t)
	user := createServerTestUser(t, app, "expired-gallery@example.com")
	apiKey := createServerTestAPIKey(t, app, user.Id)
	past := time.Now().Add(-time.Hour)
	createServerTestSession(t, app, apiKey.Id, "EXPIREDFILE", &past)
	session := createServerTestSession(t, app, apiKey.Id, "EXPIREDALBUM", &past)
	session.Set("share_type", "immich")
	require.NoError(t, app.Save(session))
	for _, tc := range []struct {
		name     string
		path     string
		wantWait bool
	}{
		{name: "expired file", path: "/s/EXPIREDFILE"},
		{name: "expired album", path: "/i/EXPIREDALBUM"},
		{name: "unknown", path: "/i/REMOVEDALBUM", wantWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			require.Equal(t, http.StatusNotFound, rec.Code)
			require.Contains(t, rec.Body.String(), "Ask the sender for a new link")
			if tc.wantWait {
				require.Contains(t, rec.Body.String(), `<h1 id="link-title">This link is unavailable</h1>`)
				require.Contains(t, rec.Body.String(), "wait 5 seconds and try again")
			} else {
				require.Contains(t, rec.Body.String(), `<h1 id="link-title">Share Expired</h1>`)
				require.NotContains(t, rec.Body.String(), "wait 5 seconds")
			}
			require.Contains(t, rec.Body.String(), `data-view="link-expired"`)
			require.NotContains(t, rec.Body.String(), `id="step-0"`)
			require.NotContains(t, rec.Body.String(), `id="password-section"`)
			require.NotContains(t, rec.Body.String(), `src="/src/app.js"`)
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.Equal(t, "noindex", rec.Header().Get("X-Robots-Tag"))
		})
	}
}

func TestUsersQuotaFieldsLockedOnUpdateRequest(t *testing.T) {
	app, mux := setupRouterForTest(t)
	bindPasswordSetHooks(app)
	bindQuotaFieldLockHooks(app)

	user := createServerTestUser(t, app, "quota-lock@example.com")
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(30 * 24 * time.Hour)
	user.SetVerified(true)
	user.Set("relay_quota_gb", 50.0)
	user.Set("current_period_usage_gb", 12.5)
	user.Set("quota_period_start", start)
	user.Set("quota_period_end", end)
	user.Set("turn_baseline_bytes", 1024.0)
	require.NoError(t, app.Save(user))

	userToken, err := user.NewAuthToken()
	require.NoError(t, err)

	// Non-superuser PATCH attempting to overwrite and increment quota fields.
	body := `{"relay_quota_gb":9999,"current_period_usage_gb":0,"quota_period_start":"2030-01-01 00:00:00.000Z","quota_period_end":"2030-02-01 00:00:00.000Z","turn_baseline_bytes":0}`
	req := httptest.NewRequest(http.MethodPatch, "/api/collections/users/records/"+user.Id, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+userToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	reloaded, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, 50.0, reloaded.GetFloat("relay_quota_gb"))
	require.Equal(t, 12.5, reloaded.GetFloat("current_period_usage_gb"))
	require.Equal(t, start.Unix(), reloaded.GetDateTime("quota_period_start").Time().Unix())
	require.Equal(t, end.Unix(), reloaded.GetDateTime("quota_period_end").Time().Unix())
	require.Equal(t, 1024.0, reloaded.GetFloat("turn_baseline_bytes"))

	// PocketBase numeric modifier syntax must also be blocked for non-superusers.
	modReq := httptest.NewRequest(http.MethodPatch, "/api/collections/users/records/"+user.Id, strings.NewReader(`{"relay_quota_gb+":500,"current_period_usage_gb-":12.5}`))
	modReq.Header.Set("Authorization", "Bearer "+userToken)
	modReq.Header.Set("Content-Type", "application/json")
	modRec := httptest.NewRecorder()
	mux.ServeHTTP(modRec, modReq)
	require.Equal(t, http.StatusOK, modRec.Code, modRec.Body.String())

	reloaded, err = app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, 50.0, reloaded.GetFloat("relay_quota_gb"))
	require.Equal(t, 12.5, reloaded.GetFloat("current_period_usage_gb"))

	// Superuser updates remain allowed.
	superusersCol, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	superuser := core.NewRecord(superusersCol)
	superuser.SetEmail("admin-quota@example.com")
	superuser.SetPassword("adminpassword123")
	require.NoError(t, app.Save(superuser))
	suToken, err := superuser.NewAuthToken()
	require.NoError(t, err)

	suReq := httptest.NewRequest(http.MethodPatch, "/api/collections/users/records/"+user.Id, strings.NewReader(`{"relay_quota_gb":200,"current_period_usage_gb":0}`))
	suReq.Header.Set("Authorization", "Bearer "+suToken)
	suReq.Header.Set("Content-Type", "application/json")
	suRec := httptest.NewRecorder()
	mux.ServeHTTP(suRec, suReq)
	require.Equal(t, http.StatusOK, suRec.Code, suRec.Body.String())

	reloaded, err = app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, 200.0, reloaded.GetFloat("relay_quota_gb"))
	require.Equal(t, 0.0, reloaded.GetFloat("current_period_usage_gb"))
}

func TestAPIKeysHiddenKeyHashAndDeleteDenied(t *testing.T) {
	app, mux := setupRouterForTest(t)

	user := createServerTestUser(t, app, "apikeys-hardened@example.com")
	user.SetVerified(true)
	require.NoError(t, app.Save(user))
	token, err := user.NewAuthToken()
	require.NoError(t, err)

	apiKey := createServerTestAPIKey(t, app, user.Id)
	apiKey.Set("key_hash", "$2a$10$hiddenhashvalue00000000000000000000000000000000000000")
	require.NoError(t, app.Save(apiKey))

	// GET single key must not expose key_hash.
	viewReq := httptest.NewRequest(http.MethodGet, "/api/collections/api_keys/records/"+apiKey.Id, nil)
	viewReq.Header.Set("Authorization", "Bearer "+token)
	viewRec := httptest.NewRecorder()
	mux.ServeHTTP(viewRec, viewReq)
	require.Equal(t, http.StatusOK, viewRec.Code, viewRec.Body.String())
	require.NotContains(t, viewRec.Body.String(), "key_hash")
	require.NotContains(t, viewRec.Body.String(), "hiddenhashvalue")

	// GET list must not expose key_hash.
	listReq := httptest.NewRequest(http.MethodGet, "/api/collections/api_keys/records", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	require.NotContains(t, listRec.Body.String(), "key_hash")
	require.NotContains(t, listRec.Body.String(), "hiddenhashvalue")

	// Direct REST DELETE must be denied and leave the record intact.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/collections/api_keys/records/"+apiKey.Id, nil)
	delReq.Header.Set("Authorization", "Bearer "+token)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	require.NotEqual(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
	require.NotEqual(t, http.StatusOK, delRec.Code, delRec.Body.String())

	stillThere, err := app.FindRecordById("api_keys", apiKey.Id)
	require.NoError(t, err)
	require.Equal(t, apiKey.Id, stillThere.Id)
}

func TestUnverifiedUserCannotPasswordLogin(t *testing.T) {
	app, mux := setupRouterForTest(t)

	user := createServerTestUser(t, app, "unverified-login@example.com")
	require.False(t, user.Verified())

	login := func() (int, string) {
		body := `{"identity":"unverified-login@example.com","password":"testpassword123"}`
		req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-password", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var resp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.Token
	}

	code, token := login()
	require.Equal(t, http.StatusForbidden, code)
	require.Empty(t, token)

	user.SetVerified(true)
	require.NoError(t, app.Save(user))

	code, token = login()
	require.Equal(t, http.StatusOK, code)
	require.NotEmpty(t, token)
}

func TestStaleUserSaveKeepsRedeemedInvite(t *testing.T) {
	app, cleanup := setupServerTestApp(t)
	defer cleanup()
	require.NoError(t, migrations.AddHostingInvites(app))
	bindPasswordSetHooks(app)
	user := createServerTestUser(t, app, "race@example.com")
	stale, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)

	invites, err := app.FindCollectionByNameOrId("invites")
	require.NoError(t, err)
	invite := core.NewRecord(invites)
	invite.Set("max_uses", 1)
	require.NoError(t, app.Save(invite))
	user.Set("can_host", true)
	user.Set("invite", invite.Id)
	require.NoError(t, app.Save(user))

	stale.Set("name", "New name")
	require.NoError(t, app.Save(stale))
	fresh, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.True(t, fresh.GetBool("can_host"))
	require.Equal(t, invite.Id, fresh.GetString("invite"))
	require.Equal(t, "New name", fresh.GetString("name"))

	// An admin can still take access away.
	fresh.Set("can_host", false)
	require.NoError(t, app.Save(fresh))
	fresh, err = app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.False(t, fresh.GetBool("can_host"))
}
