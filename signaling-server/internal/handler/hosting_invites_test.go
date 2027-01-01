package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/config"
	"sharebridge/server/migrations"
)

type inviteTestServer struct {
	app core.App
	mux http.Handler
}

func newInviteTestServer(t *testing.T, cfg *config.Config) *inviteTestServer {
	t.Helper()
	app, cleanup := setupAgentTestApp(t)
	t.Cleanup(cleanup)
	require.NoError(t, migrations.AddHostingInvites(app))
	app.OnRecordCreate("users").BindFunc(GrantHostingToNewUsers(cfg))

	router, err := apis.NewRouter(app)
	require.NoError(t, err)
	authed := router.Group("")
	authed.Bind(apis.RequireAuth())
	authed.POST("/api/keys", CreateAPIKey(app)).BindFunc(RequireHostingAccess(cfg))
	authed.POST("/api/account/invite", RedeemInvite)
	mux, err := router.BuildMux()
	require.NoError(t, err)
	return &inviteTestServer{app, mux}
}

func (s *inviteTestServer) user(t *testing.T, email string) (*core.Record, string) {
	t.Helper()
	user, err := createTestUser(s.app, email)
	require.NoError(t, err)
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	return user, token
}

func (s *inviteTestServer) invite(t *testing.T, code string, maxUses int, expires time.Time) *core.Record {
	t.Helper()
	col, err := s.app.FindCollectionByNameOrId("invites")
	require.NoError(t, err)
	invite := core.NewRecord(col)
	invite.Set("code", code)
	invite.Set("max_uses", maxUses)
	invite.Set("expires_at", expires)
	require.NoError(t, s.app.Save(invite))
	return invite
}

func (s *inviteTestServer) send(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func TestRedeemInviteUnlocksHosting(t *testing.T) {
	s := newInviteTestServer(t, &config.Config{HostingInviteOnly: true})
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	s.invite(t, "VALID-CODE", 1, future)
	s.invite(t, "NO-EXPIRY", 1, time.Time{})
	s.invite(t, "EXPIRED", 1, past)
	used := s.invite(t, "USED-UP", 1, future)
	used.Set("uses", 1)
	require.NoError(t, s.app.Save(used))

	for i, tc := range []struct {
		name, code string
		unverified bool
		want       int
	}{
		{"valid, any case and spacing", " valid-code ", false, http.StatusOK},
		{"no expiry", "NO-EXPIRY", false, http.StatusOK},
		{"expired", "EXPIRED", false, http.StatusBadRequest},
		{"used up", "USED-UP", false, http.StatusBadRequest},
		{"unknown", "MISSING", false, http.StatusBadRequest},
		{"empty", "", false, http.StatusBadRequest},
		{"unverified account", "NO-EXPIRY", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := s.user(t, fmt.Sprintf("user%d@example.com", i))
			if tc.unverified {
				user.SetVerified(false)
				require.NoError(t, s.app.Save(user))
			}
			require.Equal(t, http.StatusForbidden, s.send("POST", "/api/keys", token, `{}`).Code)

			rec := s.send("POST", "/api/account/invite", token, `{"code":"`+tc.code+`"}`)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())

			wantKey := http.StatusForbidden
			if tc.want == http.StatusOK {
				wantKey = http.StatusCreated
			}
			require.Equal(t, wantKey, s.send("POST", "/api/keys", token, `{}`).Code)
		})
	}
}

func TestInviteUsesAreSpentOncePerAccount(t *testing.T) {
	s := newInviteTestServer(t, &config.Config{HostingInviteOnly: true})
	invite := s.invite(t, "TWO-USES", 2, time.Time{})

	// Three accounts race for two uses, and each sends the code twice.
	var wg sync.WaitGroup
	var users []*core.Record
	for _, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		user, token := s.user(t, email)
		users = append(users, user)
		for range 2 {
			wg.Go(func() { s.send("POST", "/api/account/invite", token, `{"code":"TWO-USES"}`) })
		}
	}
	wg.Wait()

	hosts := 0
	for _, user := range users {
		fresh, err := s.app.FindRecordById("users", user.Id)
		require.NoError(t, err)
		if fresh.GetBool("can_host") {
			hosts++
			require.Equal(t, invite.Id, fresh.GetString("invite"))
		}
	}
	require.Equal(t, 2, hosts)
	invite, err := s.app.FindRecordById("invites", invite.Id)
	require.NoError(t, err)
	require.Equal(t, 2, invite.GetInt("uses"))
}

func TestUsersCannotGrantThemselvesHosting(t *testing.T) {
	s := newInviteTestServer(t, &config.Config{HostingInviteOnly: true})
	s.invite(t, "SECRET-CODE", 1, time.Time{})
	users, err := s.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	users.CreateRule = types.Pointer("")
	require.NoError(t, s.app.Save(users))

	rec := s.send("POST", "/api/collections/users/records", "",
		`{"email":"signup@example.com","password":"password123","passwordConfirm":"password123","can_host":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	created, err := s.app.FindAuthRecordByEmail("users", "signup@example.com")
	require.NoError(t, err)
	require.False(t, created.GetBool("can_host"))

	user, token := s.user(t, "patch@example.com")
	s.send("PATCH", "/api/collections/users/records/"+user.Id, token, `{"can_host":true}`)
	require.Equal(t, http.StatusForbidden, s.send("POST", "/api/keys", token, `{}`).Code)

	rec = s.send("GET", "/api/collections/invites/records", token, "")
	require.NotContains(t, rec.Body.String(), "SECRET-CODE")
}

func TestHostingStaysOpenWithoutInviteOnly(t *testing.T) {
	cfg := &config.Config{}
	s := newInviteTestServer(t, cfg)
	_, token := s.user(t, "open@example.com")
	require.Equal(t, http.StatusCreated, s.send("POST", "/api/keys", token, `{}`).Code)

	// Turning invite-only on later must not lock out accounts created before.
	cfg.HostingInviteOnly = true
	require.Equal(t, http.StatusCreated, s.send("POST", "/api/keys", token, `{}`).Code)
}

func TestSignupsEnabledControlsCreateRule(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()
	for _, tc := range []struct {
		env    string
		before *string
		open   bool
	}{
		{"", nil, false},
		{"", types.Pointer(""), true},
		{"true", nil, true},
		{"false", types.Pointer(""), false},
	} {
		t.Setenv("SIGNUPS_ENABLED", tc.env)
		users, err := app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		users.CreateRule = tc.before
		require.NoError(t, app.Save(users))

		require.NoError(t, ConfigureAuthMethods(app, config.Load()))
		users, err = app.FindCollectionByNameOrId("users")
		require.NoError(t, err)
		require.Equal(t, tc.open, users.CreateRule != nil, "%+v", tc)
	}
}
