package handler

import (
	"net/http"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/middleware"
)

type QuotaInfo struct {
	LimitGB        float64   `json:"limit_gb"`
	UsedGB         float64   `json:"used_gb"`
	RemainingGB    float64   `json:"remaining_gb"`
	PeriodStart    time.Time `json:"period_start"`
	PeriodEnd      time.Time `json:"period_end"`
	PercentageUsed int       `json:"percentage_used"`
}

type AccountResponse struct {
	ID    string    `json:"id"`
	Email string    `json:"email"`
	Quota QuotaInfo `json:"quota"`
	// False while the account still needs a hosting invite.
	CanHost bool `json:"can_host"`
}

func buildQuotaResponse(limitGB, usedGB float64, periodStart, periodEnd time.Time) QuotaInfo {
	remainingGB := max(0, limitGB-usedGB)
	percentageUsed := 0
	if limitGB > 0 {
		percentageUsed = min(100, int((usedGB/limitGB)*100.0))
	}
	return QuotaInfo{
		LimitGB:        limitGB,
		UsedGB:         usedGB,
		RemainingGB:    remainingGB,
		PeriodStart:    periodStart,
		PeriodEnd:      periodEnd,
		PercentageUsed: percentageUsed,
	}
}

func quotaFromRecord(user *core.Record) QuotaInfo {
	var periodStart, periodEnd time.Time
	if dt := user.GetDateTime("quota_period_start"); !dt.IsZero() {
		periodStart = dt.Time()
	}
	if dt := user.GetDateTime("quota_period_end"); !dt.IsZero() {
		periodEnd = dt.Time()
	}
	return buildQuotaResponse(
		user.GetFloat("relay_quota_gb"),
		user.GetFloat("current_period_usage_gb"),
		periodStart,
		periodEnd,
	)
}

// GetAccount returns account information for the JWT-authenticated user (GET /api/account).
func GetAccount(app core.App, cfg *config.Config) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		return e.JSON(http.StatusOK, AccountResponse{
			ID:      e.Auth.Id,
			Email:   e.Auth.Email(),
			Quota:   quotaFromRecord(e.Auth),
			CanHost: canHost(e.Auth, cfg),
		})
	}
}

// GetAccountQuota returns quota info for the API-key-authenticated account (GET /api/account/quota).
func GetAccountQuota(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		accountID := middleware.GetAccountID(e.Request.Context())
		if accountID == "" {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		user, err := app.FindRecordById("users", accountID)
		if err != nil {
			return jsonErr(e, http.StatusNotFound, "account not found")
		}
		return e.JSON(http.StatusOK, quotaFromRecord(user))
	}
}
