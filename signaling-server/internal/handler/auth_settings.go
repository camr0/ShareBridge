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
	"sharebridge/server/internal/config"
)

const (
	providerPassword = "password"
	providerGoogle   = "google"
	providerGitHub   = "github"
)

// ConfigureAuthMethods applies the environment-driven sign-in method settings to
// the users auth collection. It is the single source of truth for which sign-in
// methods are available at runtime.
func ConfigureAuthMethods(app core.App, cfg *config.Config) error {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}

	providers := make([]core.OAuth2ProviderConfig, 0, 2)
	if cfg.GoogleConfigured() {
		providers = append(providers, core.OAuth2ProviderConfig{
			Name:         providerGoogle,
			ClientId:     cfg.GoogleClientID,
			ClientSecret: cfg.GoogleClientSecret,
		})
	}
	if cfg.GitHubConfigured() {
		providers = append(providers, core.OAuth2ProviderConfig{
			Name:         providerGitHub,
			ClientId:     cfg.GitHubClientID,
			ClientSecret: cfg.GitHubClientSecret,
		})
	}

	oauthEnabled := len(providers) > 0
	changed := usersCol.PasswordAuth.Enabled != cfg.AuthPasswordEnabled ||
		usersCol.OAuth2.Enabled != oauthEnabled ||
		!oauthProvidersEqual(usersCol.OAuth2.Providers, providers)

	if changed {
		usersCol.PasswordAuth.Enabled = cfg.AuthPasswordEnabled
		usersCol.OAuth2.Enabled = oauthEnabled
		usersCol.OAuth2.Providers = providers
		if err := app.Save(usersCol); err != nil {
			return err
		}
	}

	if !cfg.AuthPasswordEnabled && !oauthEnabled {
		app.Logger().Warn("no sign-in methods are enabled; users will not be able to sign in")
	}

	return nil
}

func oauthProvidersEqual(current, desired []core.OAuth2ProviderConfig) bool {
	if len(current) != len(desired) {
		return false
	}
	for i := range current {
		if !reflect.DeepEqual(current[i], desired[i]) {
			return false
		}
	}
	return true
}

// GuardOAuth2Linking prevents a logged-in account from silently switching to a
// different account when its OAuth2 provider matches another user, and rejects
// stale OAuth2 saves that would revert a concurrent email change.
//
// PocketBase resolves the auth record before triggering this hook and saves
// that same snapshot after its provider network calls. This hook wraps the
// record refresh, validation and the rest of the request (the next handler,
// which includes PocketBase's oauth2Submit) in a single transaction. Running
// the submission inside the same transaction as the refresh means a concurrent
// write cannot slip in between them: either it committed before the refresh
// snapshot, or the submission's write fails with a serialization conflict and
// the whole transaction rolls back.
func GuardOAuth2Linking(e *core.RecordAuthWithOAuth2RequestEvent) error {
	if e.RequestEvent == nil || e.App == nil {
		return apis.NewApiError(http.StatusInternalServerError, "Unable to verify your account. Please try again.", errors.New("missing app in oauth2 request event"))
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

		// An email-matched sign-in only happens when the user is not logged in and
		// has no existing external-auth link. If the persisted email no longer
		// matches the provider email, another request changed it concurrently and
		// continuing would revert that change.
		loggedInLink := e.Auth != nil && e.Auth.Id == fresh.Id
		if !loggedInLink && e.OAuth2User != nil && e.OAuth2User.Email != "" &&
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
