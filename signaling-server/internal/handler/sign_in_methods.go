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
	for _, m := range methods {
		if m.Available && m.Linked && m.Provider != provider {
			return false
		}
	}
	target := methodByProvider(methods, provider)
	return target.Available && target.Linked
}

func signInMethods(user *core.Record, links []*core.ExternalAuth) []SignInMethod {
	col := user.Collection()
	methods := []SignInMethod{{
		Provider: providerPassword, Available: col.PasswordAuth.Enabled,
		Linked: user.GetBool("password_set") && user.GetString("password:hash") != "",
	}}
	for _, provider := range []string{providerGoogle, providerGitHub} {
		_, configured := col.OAuth2.GetProviderConfig(provider)
		method := SignInMethod{Provider: provider, Available: col.OAuth2.Enabled && configured}
		for _, link := range links {
			if link.Provider() == provider {
				method.Linked = true
				break
			}
		}
		methods = append(methods, method)
	}
	return methods
}

func GetSignInMethods(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		links, err := app.FindAllExternalAuthsByRecord(e.Auth)
		if err != nil {
			return jsonErr(e, http.StatusInternalServerError, "failed to load sign-in methods")
		}
		return e.JSON(http.StatusOK, SignInMethodsResponse{Methods: signInMethods(e.Auth, links)})
	}
}

type passwordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func SetSignInMethodPassword(app core.App) func(*core.RequestEvent) error {
	return changeSignInMethod(app, providerPassword, false)
}

func DeleteSignInMethodPassword(app core.App) func(*core.RequestEvent) error {
	return changeSignInMethod(app, providerPassword, true)
}

func DeleteSignInMethodOAuth2(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		provider := e.Request.PathValue("provider")
		if provider != providerGoogle && provider != providerGitHub {
			return jsonErr(e, http.StatusNotFound, "sign-in method not found")
		}
		return changeSignInMethod(app, provider, true)(e)
	}
}

// Read and validate inside the same transaction as the write. Two concurrent
// removals must never both count the other method as their fallback.
func changeSignInMethod(app core.App, provider string, remove bool) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		var req passwordRequest
		if provider == providerPassword {
			if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
				return jsonErr(e, http.StatusBadRequest, "invalid request body")
			}
		}

		var resp SignInMethodsResponse
		err := app.RunInTransaction(func(tx core.App) error {
			user, err := tx.FindRecordById("users", e.Auth.Id)
			if err != nil {
				return newHandlerError(http.StatusNotFound, "account not found")
			}
			links, err := tx.FindAllExternalAuthsByRecord(user)
			if err != nil {
				return err
			}
			methods := signInMethods(user, links)
			target := methodByProvider(methods, provider)
			if err := validateMethodChange(target, remove, user, req); err != nil {
				return err
			}
			if remove && IsLastUsableSignInMethod(methods, provider) {
				return newHandlerError(http.StatusConflict, "At least one sign-in method is required.")
			}

			if provider == providerPassword {
				if remove {
					// PocketBase requires a password even for OAuth-only records.
					user.SetRandomPassword()
				} else {
					user.SetPassword(req.NewPassword)
				}
				user.Set("password_set", !remove)
				if err := tx.Save(user); err != nil {
					if remove {
						return err
					}
					return newHandlerError(http.StatusBadRequest, passwordSaveErrorMessage(err))
				}
				resp.Token, err = user.NewAuthToken()
				if err != nil {
					return err
				}
			} else {
				for _, link := range links {
					if link.Provider() == provider {
						if err := tx.Delete(link); err != nil {
							return err
						}
					}
				}
			}
			// Only the requested method changed. Reuse the transaction snapshot.
			for i := range methods {
				if methods[i].Provider == provider {
					methods[i].Linked = !remove
				}
			}
			resp.Methods = methods
			return nil
		})
		if err != nil {
			return writeHandlerError(e, err, http.StatusInternalServerError, "failed to update sign-in methods")
		}
		return e.JSON(http.StatusOK, resp)
	}
}

func validateMethodChange(target SignInMethod, remove bool, user *core.Record, req passwordRequest) error {
	if target.Provider != providerPassword {
		if !target.Linked {
			return newHandlerError(http.StatusConflict, fmt.Sprintf("%s sign-in is not connected.", providerLabel(target.Provider)))
		}
		return nil
	}
	if !remove && !target.Available {
		return newHandlerError(http.StatusForbidden, "Password sign-in is disabled.")
	}
	if remove && !target.Linked {
		return newHandlerError(http.StatusConflict, "Password sign-in is not set.")
	}
	if target.Linked && (req.CurrentPassword == "" || !user.ValidatePassword(req.CurrentPassword)) {
		return newHandlerError(http.StatusBadRequest, "Current password is incorrect.")
	}
	if !remove && req.NewPassword == "" {
		return newHandlerError(http.StatusBadRequest, "New password is required.")
	}
	return nil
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
