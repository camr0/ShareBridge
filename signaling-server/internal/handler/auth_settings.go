package handler

import (
	"net/http"
	"reflect"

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
// different account when its OAuth2 provider matches another user.
func GuardOAuth2Linking(e *core.RecordAuthWithOAuth2RequestEvent) error {
	if e.Auth != nil && e.Record != nil && e.Record.Id != e.Auth.Id {
		return apis.NewApiError(http.StatusConflict, "This sign-in account is already linked to another ShareBridge account.", nil)
	}
	return nil
}
