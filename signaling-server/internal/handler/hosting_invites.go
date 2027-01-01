package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"sharebridge/server/internal/config"
)

var errInviteUnusable = errors.New("This invite code is invalid, expired, or already used.")

func canHost(user *core.Record, cfg *config.Config) bool {
	return !cfg.HostingInviteOnly || user.GetBool("can_host")
}

// GrantHostingToNewUsers gives accounts created while hosting is open lasting
// access, so switching to invite-only later does not lock them out.
func GrantHostingToNewUsers(cfg *config.Config) func(*core.RecordEvent) error {
	return func(e *core.RecordEvent) error {
		if !cfg.HostingInviteOnly {
			e.Record.Set("can_host", true)
		}
		return e.Next()
	}
}

// RequireHostingAccess rejects accounts that still need a hosting invite.
func RequireHostingAccess(cfg *config.Config) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth != nil && !canHost(e.Auth, cfg) {
			return jsonErr(e, http.StatusForbidden, "Hosting is in private beta. Enter an invite code first.")
		}
		return e.Next()
	}
}

// RedeemInvite spends one use of an invite and grants hosting access
// (POST /api/account/invite). Accounts that already have access spend nothing.
func RedeemInvite(e *core.RequestEvent) error {
	if !e.Auth.Verified() {
		return jsonErr(e, http.StatusForbidden, "email verification required")
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
		return jsonErr(e, http.StatusBadRequest, "invalid request body")
	}
	code := strings.ToUpper(strings.TrimSpace(req.Code))

	// Check and spend in one transaction so the last use cannot be redeemed twice.
	err := e.App.RunInTransaction(func(tx core.App) error {
		user, err := tx.FindRecordById("users", e.Auth.Id)
		if err != nil {
			return err
		}
		if user.GetBool("can_host") {
			return nil
		}
		invite, err := tx.FindFirstRecordByFilter("invites", "code = {:code}", dbx.Params{"code": code})
		if err != nil {
			return errInviteUnusable
		}
		expires := invite.GetDateTime("expires_at")
		if invite.GetInt("uses") >= invite.GetInt("max_uses") ||
			(!expires.IsZero() && !expires.Time().After(time.Now())) {
			return errInviteUnusable
		}
		invite.Set("uses", invite.GetInt("uses")+1)
		if err := tx.Save(invite); err != nil {
			return err
		}
		user.Set("can_host", true)
		user.Set("invite", invite.Id)
		return tx.Save(user)
	})
	if errors.Is(err, errInviteUnusable) {
		return jsonErr(e, http.StatusBadRequest, err.Error())
	}
	if err != nil {
		e.App.Logger().Error("failed to redeem invite", "error", err)
		return jsonErr(e, http.StatusInternalServerError, "Could not redeem the invite. Please try again.")
	}
	return e.JSON(http.StatusOK, map[string]bool{"can_host": true})
}
