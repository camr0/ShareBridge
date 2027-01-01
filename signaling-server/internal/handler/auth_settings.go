package handler

import (
	"database/sql"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"sharebridge/server/internal/config"
)

const (
	providerPassword = "password"
	providerGoogle   = "google"
	providerGitHub   = "github"
)

// ConfigureAuthMethods makes the environment authoritative at startup.
func ConfigureAuthMethods(app core.App, cfg *config.Config) error {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}

	var providers []core.OAuth2ProviderConfig
	for _, p := range []core.OAuth2ProviderConfig{
		{Name: providerGoogle, ClientId: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret},
		{Name: providerGitHub, ClientId: cfg.GitHubClientID, ClientSecret: cfg.GitHubClientSecret},
	} {
		if p.ClientId != "" && p.ClientSecret != "" {
			providers = append(providers, p)
		}
	}
	oauthEnabled := len(providers) > 0
	if !cfg.AuthPasswordEnabled && !oauthEnabled {
		app.Logger().Warn("no sign-in methods are enabled; users will not be able to sign in")
	}
	sameProviders := (!oauthEnabled && len(usersCol.OAuth2.Providers) == 0) ||
		reflect.DeepEqual(usersCol.OAuth2.Providers, providers)
	signupsOpen := usersCol.CreateRule != nil
	sameSignups := cfg.SignupsEnabled == nil || *cfg.SignupsEnabled == signupsOpen
	if sameSignups && sameProviders && usersCol.PasswordAuth.Enabled == cfg.AuthPasswordEnabled && usersCol.OAuth2.Enabled == oauthEnabled {
		return nil
	}
	if !sameSignups {
		usersCol.CreateRule = nil
		if *cfg.SignupsEnabled {
			usersCol.CreateRule = types.Pointer("")
		}
	}
	usersCol.PasswordAuth.Enabled = cfg.AuthPasswordEnabled
	usersCol.OAuth2.Enabled = oauthEnabled
	usersCol.OAuth2.Providers = providers
	return app.Save(usersCol)
}

// GuardOAuth2Linking keeps account selection and PocketBase's submission in
// one transaction so an intervening email change cannot be overwritten.
func GuardOAuth2Linking(e *core.RecordAuthWithOAuth2RequestEvent) error {
	if e.RequestEvent == nil || e.App == nil {
		return apis.NewApiError(http.StatusInternalServerError, "Unable to verify your account. Please try again.", errors.New("missing app in oauth2 request event"))
	}
	expectedLinkUser := ""
	hasAuthHeader := false
	if e.Request != nil {
		expectedLinkUser = strings.TrimSpace(e.Request.Header.Get("X-ShareBridge-Link-User"))
		hasAuthHeader = len(e.Request.Header.Values("Authorization")) > 0
	}
	if (hasAuthHeader || expectedLinkUser != "") && e.Auth == nil {
		return apis.NewApiError(http.StatusUnauthorized, "Your session expired. Sign in again to link this provider.", nil)
	}
	if expectedLinkUser != "" && e.Auth.Id != expectedLinkUser {
		return apis.NewApiError(http.StatusConflict, "Your active ShareBridge account changed during sign-in. Return to Account and try again.", nil)
	}

	app := e.App
	err := app.RunInTransaction(func(txApp core.App) error {
		e.App = txApp

		if e.Record == nil {
			return e.Next()
		}
		if e.Auth != nil && e.Record.Id != e.Auth.Id {
			return apis.NewApiError(http.StatusConflict, "This sign-in account is already linked to another ShareBridge account.", nil)
		}

		fresh, err := txApp.FindRecordById("users", e.Record.Id)
		if err != nil {
			return apis.NewApiError(http.StatusInternalServerError, "Unable to verify your account. Please try again.", err)
		}

		// A different email is valid for an explicit link or an existing provider ID.
		if e.Auth == nil && e.OAuth2User != nil && e.OAuth2User.Email != "" &&
			!strings.EqualFold(fresh.Email(), e.OAuth2User.Email) {
			externalAuth, lookupErr := txApp.FindFirstExternalAuthByExpr(dbx.HashExp{
				"collectionRef": fresh.Collection().Id,
				"provider":      e.ProviderName,
				"providerId":    e.OAuth2User.Id,
			})
			if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
				return apis.NewApiError(http.StatusInternalServerError, "Unable to verify your account. Please try again.", lookupErr)
			}
			if externalAuth == nil || externalAuth.RecordRef() != fresh.Id {
				return apis.NewApiError(http.StatusConflict, "This account's email changed during sign-in. Please try again.", nil)
			}
		}

		e.Record = fresh
		return e.Next()
	})
	e.App = app
	return err
}
