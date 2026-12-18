package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
)

func writeHTML(w http.ResponseWriter, html string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(html))
}

func parseFormInt(r *http.Request, key string, fallback, minVal int) int {
	if val := r.FormValue(key); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed >= minVal {
			return parsed
		}
	}
	return fallback
}

func (ws *WebServer) renderShareCards(w http.ResponseWriter, sessions []*daemon.Session) {
	sigURL := ws.daemon.GetConfig().SignalingURL
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	for _, s := range sessions {
		data := sessionData{
			Code:               s.Code,
			ShareURL:           s.ShareURL,
			PublicURL:          derivePublicURL(sigURL, s.Code, s.ShareType),
			Downloads:          s.Downloads,
			MaxDownloads:       s.MaxDownloads,
			RelayOnly:          s.RelayOnly,
			ExpiresAtFormatted: formatExpiry(s.ExpiresAt),
		}
		if err := fragmentTemplates.ExecuteTemplate(w, "share-card", data); err != nil {
			http.Error(w, fmt.Sprintf("render share card: %v", err), http.StatusInternalServerError)
			return
		}
	}
}

func (ws *WebServer) listSharesHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		writeHTML(w, "<p><em>No daemon available</em></p>")
		return
	}
	sessions := ws.daemon.ListSessions()
	if len(sessions) == 0 {
		writeHTML(w, "<p><em>No active shares</em></p>")
		return
	}
	ws.renderShareCards(w, sessions)
}

func (ws *WebServer) createShareHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Daemon not available", http.StatusInternalServerError)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parse form: %v", err), http.StatusBadRequest)
		return
	}

	shareType := r.FormValue("share_type")
	if shareType == "" {
		http.Error(w, "share_type is required", http.StatusBadRequest)
		return
	}
	if err := validateShareType(shareType, ws.daemon.GetConfig()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	expiryHours := parseFormInt(r, "expiry_hours", 24, 1)
	maxDownloads := parseFormInt(r, "max_downloads", 10, 0)
	relayOnly := r.FormValue("relay_only") == "true"

	code, err := ws.daemon.CreateSession(
		r.Context(), r.FormValue("share_url"), shareType, r.FormValue("password"),
		time.Duration(expiryHours)*time.Hour, maxDownloads, relayOnly,
	)
	if err != nil {
		status := http.StatusInternalServerError
		if isValidationError(err) {
			status = http.StatusBadRequest
		}
		http.Error(w, fmt.Sprintf("create session: %v", err), status)
		return
	}

	session := ws.daemon.GetSession(code)
	if session == nil {
		http.Error(w, "Session not found after creation", http.StatusInternalServerError)
		return
	}
	ws.renderShareCards(w, []*daemon.Session{session})
}

func validateShareType(shareType string, cfg *config.Config) error {
	switch shareType {
	case "opencloud", "nextcloud":
		return nil
	case "immich":
		if cfg == nil || cfg.ImmichURL == "" || cfg.ImmichAllowedHost == "" || cfg.ImmichAPIKey == "" {
			return fmt.Errorf("immich is not configured")
		}
		return nil
	default:
		return fmt.Errorf("share_type must be 'opencloud', 'nextcloud', or 'immich'")
	}
}

func isValidationError(err error) bool {
	var validation interface{ IsValidationError() bool }
	return errors.As(err, &validation) && validation.IsValidationError()
}

func (ws *WebServer) revokeShareHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Daemon not available", http.StatusInternalServerError)
		return
	}
	code := r.PathValue("code")
	if code == "" {
		http.Error(w, "Missing share code", http.StatusBadRequest)
		return
	}
	if err := ws.daemon.RevokeSession(code); err != nil {
		http.Error(w, fmt.Sprintf("revoke session: %v", err), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

type shareFormData struct {
	DefaultRelayOnly bool
}

func (ws *WebServer) shareFormHandler(w http.ResponseWriter, r *http.Request) {
	data := shareFormData{DefaultRelayOnly: true}
	if ws.daemon != nil {
		if cfg := ws.daemon.GetConfig(); cfg != nil {
			data.DefaultRelayOnly = cfg.DefaultRelayOnly
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := fragmentTemplates.ExecuteTemplate(w, "share-form", data); err != nil {
		http.Error(w, fmt.Sprintf("render share form: %v", err), http.StatusInternalServerError)
	}
}

func (ws *WebServer) statusHandler(w http.ResponseWriter, r *http.Request) {
	switch {
	case ws.daemon == nil:
		writeHTML(w, `<span class="status-chip status-chip-offline">● Offline</span>`)
	case ws.daemon.IsConnected():
		writeHTML(w, `<span class="status-chip status-chip-online">● Connected</span>`)
	default:
		writeHTML(w, `<span class="status-chip status-chip-unknown">● Connecting...</span>`)
	}
}

func (ws *WebServer) turnStatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"available": ws.daemon != nil && ws.daemon.HasTURN()})
}

// settingEnvVars names the environment variable that can lock each setting.
var settingEnvVars = map[string]string{
	"signaling_url":   "SIGNALING_SERVER",
	"api_key":         "SHAREBRIDGE_API_KEY",
	"allowed_host":    "ALLOWED_SHAREBRIDGE_HOST",
	"nc_allowed_host": "NC_ALLOWED_SHAREBRIDGE_HOST",
}

// settingLockedBy returns the environment variable managing a setting, or "".
func settingLockedBy(key string) string {
	if name := settingEnvVars[key]; name != "" && os.Getenv(name) != "" {
		return name
	}
	return ""
}

func parseWholeNumber(value string, minVal int) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < minVal {
		return 0, fmt.Errorf("Enter a whole number, %d or more.", minVal)
	}
	return n, nil
}

func parseSwitch(value string) (bool, error) {
	if value != "true" && value != "false" {
		return false, errors.New("Use true or false.")
	}
	return value == "true", nil
}

// applySetting validates one submitted field and writes it to cfg.
func applySetting(cfg *config.Config, key, value string) error {
	if name := settingLockedBy(key); name != "" {
		return fmt.Errorf("This is set by %s and cannot be changed here.", name)
	}
	var err error
	switch key {
	case "signaling_url":
		u, parseErr := url.Parse(strings.TrimSpace(value))
		if parseErr != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Hostname() == "" {
			return errors.New("Enter a server URL that starts with wss:// or ws://.")
		}
		cfg.SignalingURL = u.String()
	case "api_key":
		if cfg.APIKey = strings.TrimSpace(value); cfg.APIKey == "" {
			return errors.New("Enter an API key.")
		}
	case "allowed_host":
		cfg.AllowedHost = strings.TrimSpace(value)
	case "nc_allowed_host":
		cfg.NCAllowedHost = strings.TrimSpace(value)
	case "default_expiry_hours":
		cfg.DefaultExpiry, err = parseWholeNumber(value, 1)
	case "default_max_downloads":
		cfg.DefaultMaxDownloads, err = parseWholeNumber(value, 0)
	case "default_relay_only":
		cfg.DefaultRelayOnly, err = parseSwitch(value)
	case "require_account":
		cfg.RequireAccount, err = parseSwitch(value)
	case "share_password":
		cfg.SharePassword, err = config.HashSharePassword(value)
	case "clear_share_password":
		var remove bool
		if remove, err = parseSwitch(value); remove {
			cfg.SharePassword = ""
		}
	default:
		return fmt.Errorf("Unknown setting %q.", key)
	}
	return err
}

// saveSettingsHandler updates only the submitted fields, all or none.
func (ws *WebServer) saveSettingsHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Daemon not available", http.StatusInternalServerError)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("parse form: %v", err), http.StatusBadRequest)
		return
	}
	if len(r.PostForm) == 0 {
		http.Error(w, "No settings were submitted.", http.StatusBadRequest)
		return
	}
	if r.PostForm.Has("share_password") && r.PostForm.Has("clear_share_password") {
		http.Error(w, "Choose either a new password or removal.", http.StatusBadRequest)
		return
	}

	ws.settingsMu.Lock()
	defer ws.settingsMu.Unlock()
	cfg := *ws.daemon.GetConfig()
	for key := range r.PostForm {
		if err := applySetting(&cfg, key, r.PostForm.Get(key)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := ws.daemon.SaveConfig(&cfg); err != nil {
		http.Error(w, fmt.Sprintf("save config: %v", err), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func formatExpiry(expiresAt time.Time) string {
	if expiresAt.IsZero() {
		return "Never"
	}
	d := time.Until(expiresAt)
	if d <= 0 {
		return "Expired"
	}
	if hours := int(d.Hours()); hours >= 24 {
		if days := hours / 24; days == 1 {
			return "1 day"
		} else {
			return fmt.Sprintf("%d days", days)
		}
	} else if hours >= 1 {
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	if mins := int(d.Minutes()); mins <= 1 {
		return "<1 min"
	} else {
		return fmt.Sprintf("%d min", mins)
	}
}

type quotaResponse struct {
	LimitGB        float64   `json:"limit_gb"`
	UsedGB         float64   `json:"used_gb"`
	RemainingGB    float64   `json:"remaining_gb"`
	PeriodStart    time.Time `json:"period_start"`
	PeriodEnd      time.Time `json:"period_end"`
	PercentageUsed float64   `json:"percentage_used"`
}

func (ws *WebServer) fetchQuotaFromSignalingServer(ctx context.Context, cfg *config.Config) (*quotaResponse, error) {
	quotaURL := wsToHTTP(cfg.SignalingURL) + "/api/account/quota?api_key=" + cfg.APIKey
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, quotaURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var quota quotaResponse
	if err := json.NewDecoder(resp.Body).Decode(&quota); err != nil {
		return nil, err
	}
	return &quota, nil
}

func (ws *WebServer) quotaInlineHandler(w http.ResponseWriter, r *http.Request) {
	ws.renderQuotaHTML(w, r, false)
}

func (ws *WebServer) quotaWidgetHandler(w http.ResponseWriter, r *http.Request) {
	ws.renderQuotaHTML(w, r, true)
}

func (ws *WebServer) renderQuotaHTML(w http.ResponseWriter, r *http.Request, asWidget bool) {
	writeUnavailable := func(msg string) {
		inner := fmt.Sprintf(`<div class="quota-unavailable">%s</div>`, msg)
		if asWidget {
			inner = `<div class="quota-widget">` + inner + `</div>`
		}
		writeHTML(w, inner)
	}

	if ws.daemon == nil {
		writeUnavailable("Agent not ready")
		return
	}
	cfg := ws.daemon.GetConfig()
	if cfg.SignalingURL == "" || cfg.APIKey == "" {
		writeUnavailable("No signaling server or API key configured")
		return
	}
	quota, err := ws.fetchQuotaFromSignalingServer(r.Context(), cfg)
	if err != nil {
		writeUnavailable("Unable to load quota")
		return
	}

	remainingPct := 100.0 - quota.PercentageUsed
	barClass := ""
	if remainingPct <= 10 {
		barClass = "quota-bar-critical"
	} else if remainingPct <= 30 {
		barClass = "quota-bar-warning"
	}
	periodEnd := quota.PeriodEnd.Format("Jan 7")
	if quota.PeriodEnd.Year() != time.Now().Year() {
		periodEnd = quota.PeriodEnd.Format("Jan 7, 2006")
	}

	body := fmt.Sprintf(`
    <div class="quota-bar-container">
        <div class="quota-bar-used %s" style="width: %.1f%%;"></div>
    </div>
    <div class="quota-text">
        <span class="quota-remaining">%.2f GB remaining / %.0f GB quota</span>
        <span>%.0f%%</span>
    </div>
    <div class="quota-period">Resets %s</div>`,
		barClass, remainingPct, quota.RemainingGB, quota.LimitGB, remainingPct, periodEnd)

	if asWidget {
		writeHTML(w, `<div class="quota-widget"><div class="quota-widget-header"><span class="quota-widget-title">Relay Quota <small>(TURN bandwidth)</small></span></div>`+body+`</div>`)
		return
	}
	writeHTML(w, `<div class="quota-info">`+body+`</div>`)
}

func (ws *WebServer) relayQuotaHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cfg := ws.daemon.GetConfig()
	if cfg.SignalingURL == "" || cfg.APIKey == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	quota, err := ws.fetchQuotaFromSignalingServer(r.Context(), cfg)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, quota)
}
