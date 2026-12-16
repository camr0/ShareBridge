package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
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

var providerLabels = map[string]string{providerGoogle: "Google", providerGitHub: "GitHub"}

// BindSignInMethods registers the routes on the authenticated account group.
func BindSignInMethods(account *router.RouterGroup[*core.RequestEvent]) {
	account.GET("/sign-in-methods", getSignInMethods)
	account.POST("/sign-in-methods/password", changeSignInMethod)
	account.DELETE("/sign-in-methods/{provider}", changeSignInMethod)
}

func isLastUsableSignInMethod(methods []SignInMethod, provider string) bool {
	last := false
	for _, m := range methods {
		if m.Linked && m.Available {
			if m.Provider != provider {
				return false
			}
			last = true
		}
	}
	return last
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

func getSignInMethods(e *core.RequestEvent) error {
	links, err := e.App.FindAllExternalAuthsByRecord(e.Auth)
	if err != nil {
		return jsonErr(e, http.StatusInternalServerError, "failed to load sign-in methods")
	}
	return e.JSON(http.StatusOK, SignInMethodsResponse{Methods: signInMethods(e.Auth, links)})
}

type passwordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func changeSignInMethod(e *core.RequestEvent) error {
	remove := e.Request.Method == http.MethodDelete
	provider := providerPassword
	if remove {
		provider = e.Request.PathValue("provider")
	}
	var req passwordRequest
	if provider == providerPassword {
		if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
			return jsonErr(e, http.StatusBadRequest, "invalid request body")
		}
	}

	var resp SignInMethodsResponse
	// Check the last usable method and write in one transaction so concurrent removals cannot both succeed.
	err := e.App.RunInTransaction(func(tx core.App) error {
		user, err := tx.FindRecordById("users", e.Auth.Id)
		if err != nil {
			return apis.NewApiError(http.StatusNotFound, "account not found", nil)
		}
		links, err := tx.FindAllExternalAuthsByRecord(user)
		if err != nil {
			return err
		}
		resp.Methods = signInMethods(user, links)
		index := slices.IndexFunc(resp.Methods, func(m SignInMethod) bool { return m.Provider == provider })
		if index < 0 {
			return apis.NewApiError(http.StatusNotFound, "sign-in method not found", nil)
		}
		target := &resp.Methods[index]
		if err := validateMethodChange(*target, remove, user, req); err != nil {
			return err
		}
		if remove && isLastUsableSignInMethod(resp.Methods, provider) {
			return apis.NewApiError(http.StatusConflict, "At least one sign-in method is required.", nil)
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
				return apis.NewApiError(http.StatusBadRequest, passwordSaveErrorMessage(err), nil)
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
		target.Linked = !remove
		return nil
	})
	if err != nil {
		var apiErr *router.ApiError
		if errors.As(err, &apiErr) {
			return jsonErr(e, apiErr.Status, apiErr.Message)
		}
		return jsonErr(e, http.StatusInternalServerError, "failed to update sign-in methods")
	}
	return e.JSON(http.StatusOK, resp)
}

func validateMethodChange(target SignInMethod, remove bool, user *core.Record, req passwordRequest) error {
	if target.Provider != providerPassword {
		if !target.Linked {
			return apis.NewApiError(http.StatusConflict, providerLabels[target.Provider]+" sign-in is not connected.", nil)
		}
		return nil
	}
	if !remove && !target.Available {
		return apis.NewApiError(http.StatusForbidden, "Password sign-in is disabled.", nil)
	}
	if remove && !target.Linked {
		return apis.NewApiError(http.StatusConflict, "Password sign-in is not set.", nil)
	}
	if target.Linked && (req.CurrentPassword == "" || !user.ValidatePassword(req.CurrentPassword)) {
		return apis.NewApiError(http.StatusBadRequest, "Current password is incorrect.", nil)
	}
	if !remove && req.NewPassword == "" {
		return apis.NewApiError(http.StatusBadRequest, "New password is required.", nil)
	}
	return nil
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
