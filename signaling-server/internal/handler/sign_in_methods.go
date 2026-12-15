package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

// SignInMethod describes one sign-in method for an account.
type SignInMethod struct {
	Provider  string `json:"provider"`
	Available bool   `json:"available"`
	Linked    bool   `json:"linked"`
}

// SignInMethodsResponse is the shared response body for sign-in method endpoints.
// Token is only set when a password mutation rotated the auth token key.
type SignInMethodsResponse struct {
	Methods []SignInMethod `json:"methods"`
	Token   string         `json:"token,omitempty"`
}

type handlerError struct {
	status  int
	message string
}

func (e *handlerError) Error() string {
	return e.message
}

func newHandlerError(status int, message string) error {
	return &handlerError{status: status, message: message}
}

func writeHandlerError(e *core.RequestEvent, err error, fallbackStatus int, fallbackMessage string) error {
	var he *handlerError
	if errors.As(err, &he) {
		return jsonErr(e, he.status, he.message)
	}
	return jsonErr(e, fallbackStatus, fallbackMessage)
}

// IsLastUsableSignInMethod reports whether removing provider would leave the
// account with no usable sign-in method. Rejection happens iff the removed
// method is usable (available and linked) and it is the only usable method.
func IsLastUsableSignInMethod(methods []SignInMethod, provider string) bool {
	var target SignInMethod
	found := false
	usable := 0
	for _, m := range methods {
		if m.Provider == provider {
			target = m
			found = true
		}
		if m.Available && m.Linked {
			usable++
		}
	}
	return found && target.Available && target.Linked && usable == 1
}

func loadSignInMethods(app core.App, user *core.Record) ([]SignInMethod, error) {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}

	externalAuths, err := app.FindAllExternalAuthsByRecord(user)
	if err != nil {
		return nil, err
	}
	linkedProviders := make(map[string]bool, len(externalAuths))
	for _, ea := range externalAuths {
		linkedProviders[ea.Provider()] = true
	}

	// PocketBase stores a random hashed password for OAuth2-created accounts,
	// so the explicit password_set flag (backed by a non-empty hash safety
	// belt) is the source of truth.
	passwordLinked := false
	if user.GetBool("password_set") {
		if pv, ok := user.GetRaw("password").(*core.PasswordFieldValue); ok && pv.Hash != "" {
			passwordLinked = true
		}
	}

	providerAvailable := func(name string) bool {
		if !usersCol.OAuth2.Enabled {
			return false
		}
		_, exists := usersCol.OAuth2.GetProviderConfig(name)
		return exists
	}

	return []SignInMethod{
		{Provider: providerPassword, Available: usersCol.PasswordAuth.Enabled, Linked: passwordLinked},
		{Provider: providerGoogle, Available: providerAvailable(providerGoogle), Linked: linkedProviders[providerGoogle]},
		{Provider: providerGitHub, Available: providerAvailable(providerGitHub), Linked: linkedProviders[providerGitHub]},
	}, nil
}

func authUserOrErr(app core.App, e *core.RequestEvent) (*core.Record, error, bool) {
	if e.Auth == nil {
		return nil, jsonErr(e, http.StatusUnauthorized, "authentication required"), true
	}
	user, err := app.FindRecordById("users", e.Auth.Id)
	if err != nil {
		return nil, jsonErr(e, http.StatusNotFound, "account not found"), true
	}
	return user, nil, false
}

func respondWithMethods(e *core.RequestEvent, app core.App, user *core.Record, token string) error {
	methods, err := loadSignInMethods(app, user)
	if err != nil {
		return jsonErr(e, http.StatusInternalServerError, "failed to load sign-in methods")
	}
	return e.JSON(http.StatusOK, SignInMethodsResponse{Methods: methods, Token: token})
}

// GetSignInMethods lists the sign-in methods and their linked state (GET /api/account/sign-in-methods).
func GetSignInMethods(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		user, errResp, handled := authUserOrErr(app, e)
		if handled {
			return errResp
		}
		return respondWithMethods(e, app, user, "")
	}
}

// SetSignInMethodPassword sets or changes the account password (POST /api/account/sign-in-methods/password).
func SetSignInMethodPassword(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		authUser, errResp, handled := authUserOrErr(app, e)
		if handled {
			return errResp
		}

		var req struct {
			CurrentPassword string `json:"current_password"`
			NewPassword     string `json:"new_password"`
		}
		if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
			return jsonErr(e, http.StatusBadRequest, "invalid request body")
		}

		var resp SignInMethodsResponse
		err := app.RunInTransaction(func(txApp core.App) error {
			user, err := txApp.FindRecordById("users", authUser.Id)
			if err != nil {
				return newHandlerError(http.StatusNotFound, "account not found")
			}
			methods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			passwordMethod := methodByProvider(methods, providerPassword)
			if !passwordMethod.Available {
				return newHandlerError(http.StatusForbidden, "Password sign-in is disabled.")
			}
			if passwordMethod.Linked {
				if req.CurrentPassword == "" || !user.ValidatePassword(req.CurrentPassword) {
					return newHandlerError(http.StatusBadRequest, "Current password is incorrect.")
				}
			}
			if req.NewPassword == "" {
				return newHandlerError(http.StatusBadRequest, "New password is required.")
			}

			user.SetPassword(req.NewPassword)
			user.Set("password_set", true)
			if err := txApp.Save(user); err != nil {
				return newHandlerError(http.StatusBadRequest, passwordSaveErrorMessage(err))
			}

			token, err := user.NewAuthToken()
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to issue auth token")
			}
			updatedMethods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			resp = SignInMethodsResponse{Methods: updatedMethods, Token: token}
			return nil
		})
		if err != nil {
			return writeHandlerError(e, err, http.StatusInternalServerError, "failed to update password")
		}
		return e.JSON(http.StatusOK, resp)
	}
}

// DeleteSignInMethodPassword removes password sign-in (DELETE /api/account/sign-in-methods/password).
func DeleteSignInMethodPassword(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		authUser, errResp, handled := authUserOrErr(app, e)
		if handled {
			return errResp
		}

		var req struct {
			CurrentPassword string `json:"current_password"`
		}
		if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
			return jsonErr(e, http.StatusBadRequest, "invalid request body")
		}

		var resp SignInMethodsResponse
		err := app.RunInTransaction(func(txApp core.App) error {
			user, err := txApp.FindRecordById("users", authUser.Id)
			if err != nil {
				return newHandlerError(http.StatusNotFound, "account not found")
			}
			methods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			if !methodByProvider(methods, providerPassword).Linked {
				return newHandlerError(http.StatusConflict, "Password sign-in is not set.")
			}
			if req.CurrentPassword == "" || !user.ValidatePassword(req.CurrentPassword) {
				return newHandlerError(http.StatusBadRequest, "Current password is incorrect.")
			}
			if IsLastUsableSignInMethod(methods, providerPassword) {
				return newHandlerError(http.StatusConflict, "At least one sign-in method is required.")
			}

			// Keep the record valid: PocketBase's password field is required, so
			// removing the password replaces it with a random unusable one (and
			// rotates the token key) while password_set records that no real
			// password is configured.
			user.SetRandomPassword()
			user.Set("password_set", false)
			if err := txApp.Save(user); err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to remove password")
			}

			token, err := user.NewAuthToken()
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to issue auth token")
			}
			updatedMethods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			resp = SignInMethodsResponse{Methods: updatedMethods, Token: token}
			return nil
		})
		if err != nil {
			return writeHandlerError(e, err, http.StatusInternalServerError, "failed to remove password")
		}
		return e.JSON(http.StatusOK, resp)
	}
}

// DeleteSignInMethodOAuth2 unlinks an external OAuth2 account (DELETE /api/account/sign-in-methods/{provider}).
func DeleteSignInMethodOAuth2(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		authUser, errResp, handled := authUserOrErr(app, e)
		if handled {
			return errResp
		}

		provider := e.Request.PathValue("provider")
		if provider != providerGoogle && provider != providerGitHub {
			return jsonErr(e, http.StatusNotFound, "sign-in method not found")
		}

		var resp SignInMethodsResponse
		err := app.RunInTransaction(func(txApp core.App) error {
			user, err := txApp.FindRecordById("users", authUser.Id)
			if err != nil {
				return newHandlerError(http.StatusNotFound, "account not found")
			}
			methods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			if !methodByProvider(methods, provider).Linked {
				return newHandlerError(http.StatusConflict, fmt.Sprintf("%s sign-in is not connected.", providerLabel(provider)))
			}
			if IsLastUsableSignInMethod(methods, provider) {
				return newHandlerError(http.StatusConflict, "At least one sign-in method is required.")
			}

			externalAuths, err := txApp.FindAllExternalAuthsByRecord(user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load linked accounts")
			}
			for _, ea := range externalAuths {
				if ea.Provider() != provider {
					continue
				}
				if err := txApp.Delete(ea); err != nil {
					return newHandlerError(http.StatusInternalServerError, "failed to disconnect sign-in method")
				}
			}

			updatedMethods, err := loadSignInMethods(txApp, user)
			if err != nil {
				return newHandlerError(http.StatusInternalServerError, "failed to load sign-in methods")
			}
			resp = SignInMethodsResponse{Methods: updatedMethods}
			return nil
		})
		if err != nil {
			return writeHandlerError(e, err, http.StatusInternalServerError, "failed to disconnect sign-in method")
		}
		return e.JSON(http.StatusOK, resp)
	}
}

func methodByProvider(methods []SignInMethod, provider string) SignInMethod {
	for _, m := range methods {
		if m.Provider == provider {
			return m
		}
	}
	return SignInMethod{Provider: provider}
}

func providerLabel(provider string) string {
	switch provider {
	case providerGoogle:
		return "Google"
	case providerGitHub:
		return "GitHub"
	default:
		return provider
	}
}

func passwordSaveErrorMessage(err error) string {
	apiErr := apis.ToApiError(err)
	if data, ok := apiErr.Data["password"].(map[string]any); ok {
		if msg, ok := data["message"].(string); ok && msg != "" {
			return msg
		}
	}
	for _, item := range apiErr.Data {
		if data, ok := item.(map[string]any); ok {
			if msg, ok := data["message"].(string); ok && msg != "" {
				return msg
			}
		}
	}
	return "Failed to update password."
}
