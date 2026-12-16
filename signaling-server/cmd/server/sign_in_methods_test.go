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

func signInRequest(mux http.Handler, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/account/sign-in-methods"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	return res
}

func addGoogle(t *testing.T, app core.App, user *core.Record) {
	t.Helper()
	link := core.NewExternalAuth(app)
	link.SetCollectionRef(user.Collection().Id)
	link.SetRecordRef(user.Id)
	link.SetProvider("google")
	link.SetProviderId(user.Id)
	require.NoError(t, app.Save(link))
}

func TestSignInMethods(t *testing.T) {
	app, mux := setupRouterForTest(t)
	bindPasswordSetHooks(app)
	cfg := &config.Config{
		AuthPasswordEnabled: true,
		GoogleClientID:      "google", GoogleClientSecret: "fixture",
		GitHubClientID: "github", GitHubClientSecret: "fixture",
	}
	require.NoError(t, handler.ConfigureAuthMethods(app, cfg))
	user := createServerTestUser(t, app, "methods@example.com")
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	const current = `{"current_password":"testpassword123"}`
	const change = `{"current_password":"testpassword123","new_password":"newpassword123"}`
	const last = "At least one sign-in method is required."
	request := func(method, path, body string, status int, message string) handler.SignInMethodsResponse {
		t.Helper()
		res := signInRequest(mux, token, method, path, body)
		require.Equal(t, status, res.Code, "%s %s: %s", method, path, res.Body)
		var result handler.SignInMethodsResponse
		if status != 200 {
			require.Contains(t, res.Body.String(), message)
			return result
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &result))
		if path == "/password" {
			_, err := app.FindAuthRecordByToken(token, core.TokenTypeAuth)
			require.Error(t, err)
			token = result.Token
		} else {
			require.Empty(t, result.Token)
		}
		fresh, err := app.FindAuthRecordByToken(token, core.TokenTypeAuth)
		require.NoError(t, err)
		require.Equal(t, user.Id, fresh.Id)
		user = fresh
		return result
	}
	require.Equal(t, 401, signInRequest(mux, "", "GET", "", "").Code)
	request("DELETE", "/password", current, 409, last)
	request("DELETE", "/github", "", 409, "not connected")
	request("DELETE", "/gitlab", "", 404, "not found")
	addGoogle(t, app, user)
	expected := []handler.SignInMethod{
		{Provider: "password", Available: true, Linked: true},
		{Provider: "google", Available: true, Linked: true},
		{Provider: "github", Available: true},
	}
	require.Equal(t, expected, request("GET", "", "", 200, "").Methods)
	for _, method := range []string{"POST", "DELETE"} {
		request(method, "/password", `{"current_password":"wrong","new_password":"newpassword123"}`, 400, "Current password is incorrect.")
	}
	request("POST", "/password", current, 400, "New password is required.")
	request("POST", "/password", `{"current_password":"testpassword123","new_password":"short"}`, 400, "8 character")
	require.Equal(t, expected, request("POST", "/password", change, 200, "").Methods)
	require.True(t, user.ValidatePassword("newpassword123"))
	require.False(t, user.ValidatePassword("testpassword123"))

	expected[0].Linked = false
	require.Equal(t, expected, request("DELETE", "/password", `{"current_password":"newpassword123"}`, 200, "").Methods)
	require.False(t, user.ValidatePassword("newpassword123"))
	require.NotEmpty(t, user.GetString("password:hash"))
	require.False(t, user.GetBool("password_set"))
	user.Set("relay_quota_gb", 75)
	user.Set("password_set", true)
	require.NoError(t, app.Save(user))
	request("DELETE", "/password", current, 409, "Password sign-in is not set.")
	request("DELETE", "/google", "", 409, last)
	require.Equal(t, expected, request("GET", "", "", 200, "").Methods)
	require.Equal(t, 75.0, user.GetFloat("relay_quota_gb"))

	expected[0].Linked = true
	require.Equal(t, expected, request("POST", "/password", `{"new_password":"testpassword123"}`, 200, "").Methods)
	require.True(t, user.ValidatePassword("testpassword123"))
	require.True(t, user.GetBool("password_set"))
	expected[1].Linked = false
	require.Equal(t, expected, request("DELETE", "/google", "", 200, "").Methods)
	cfg.AuthPasswordEnabled = false
	cfg.GitHubClientID = ""
	require.NoError(t, handler.ConfigureAuthMethods(app, cfg))
	expected[0].Available = false
	expected[2].Available = false
	require.Equal(t, expected, request("GET", "", "", 200, "").Methods)
	request("POST", "/password", change, 403, "Password sign-in is disabled.")
}

func TestConcurrentSignInMethodRemovalsKeepOneMethod(t *testing.T) {
	app, mux := setupRouterForTest(t)
	bindPasswordSetHooks(app)
	require.NoError(t, handler.ConfigureAuthMethods(app, &config.Config{AuthPasswordEnabled: true,
		GoogleClientID: "google", GoogleClientSecret: "fixture"}))
	user := createServerTestUser(t, app, "race@example.com")
	addGoogle(t, app, user)
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, path := range []string{"/password", "/google"} {
		go func() {
			<-start
			results <- signInRequest(mux, token, "DELETE", path, `{"current_password":"testpassword123"}`)
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.ElementsMatch(t, []int{200, 409}, []int{a.Code, b.Code}, "%s %s", a.Body, b.Body)
	require.Contains(t, a.Body.String()+b.Body.String(), "At least one sign-in method is required.")
	fresh, err := app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	links, err := app.FindAllExternalAuthsByRecord(fresh)
	require.NoError(t, err)
	if fresh.GetBool("password_set") {
		require.Empty(t, links)
	} else {
		require.Len(t, links, 1)
	}
}
