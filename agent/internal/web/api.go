package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
	"sharebridge/agent/internal/immich"
	"sharebridge/agent/internal/store"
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

func renderFragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := fragmentTemplates.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, fmt.Sprintf("render %s: %v", name, err), http.StatusInternalServerError)
	}
}

func newShareData(signalingURL string, share store.SessionEntry) shareData {
	name := share.Name
	if strings.TrimSpace(name) == "" {
		name = share.ShareURL
	}
	return shareData{
		SessionEntry:       share,
		DisplayName:        name,
		PublicURL:          derivePublicURL(signalingURL, share.Code, share.ShareType),
		ExpiresAtFormatted: formatExpiry(share.ExpiresAt),
	}
}

func (ws *WebServer) listSharesHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		writeHTML(w, `<p class="placeholder">No daemon available</p>`)
		return
	}
	sessions := ws.daemon.ListSessions()
	if len(sessions) == 0 {
		writeHTML(w, `<p class="placeholder">No active shares</p>`)
		return
	}
	shares := make([]store.SessionEntry, len(sessions))
	for i, session := range sessions {
		shares[i] = session.Snapshot()
	}
	// The daemon lists shares in random order, which would reshuffle them on every refresh.
	slices.SortFunc(shares, func(a, b store.SessionEntry) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.Code, b.Code))
	})
	sigURL := ws.daemon.GetConfig().SignalingURL
	for _, share := range shares {
		renderFragment(w, "share-row", newShareData(sigURL, share))
	}
}

func (ws *WebServer) shareDetailsHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Daemon not available", http.StatusInternalServerError)
		return
	}
	session := ws.daemon.GetSession(r.PathValue("code"))
	if session == nil {
		http.Error(w, "Share not found", http.StatusNotFound)
		return
	}
	data := newShareData(ws.daemon.GetConfig().SignalingURL, session.Snapshot())
	w.Header().Set("Cache-Control", "no-store")
	data.Activity = ws.activity(session.Code, "", 5)
	renderFragment(w, "share-details", data)
}

func (ws *WebServer) setShareModeHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Daemon not available", http.StatusInternalServerError)
		return
	}
	mode := r.PostFormValue("relay_only")
	if mode != "true" && mode != "false" {
		http.Error(w, "Choose Relay or Direct.", http.StatusBadRequest)
		return
	}
	err := ws.daemon.SetRelayOnly(r.Context(), r.PathValue("code"), mode == "true")
	if errors.Is(err, daemon.ErrShareNotFound) {
		http.Error(w, "This share no longer exists.", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("Could not change the connection mode: %v.", err), http.StatusBadGateway)
		return
	}
	w.Header().Set("HX-Trigger", "shareChanged")
	w.WriteHeader(http.StatusNoContent)
}

func validateShareType(shareType string, cfg *config.Config) error {
	integration := cfg.Integration(shareType)
	if integration.Name == "" {
		return fmt.Errorf("share_type must be 'opencloud', 'nextcloud', or 'immich'")
	}
	if !integration.Configured {
		return fmt.Errorf("%s is not configured", shareType)
	}
	if !integration.Enabled {
		return fmt.Errorf("%s is off", shareType)
	}
	return nil
}

func isValidationError(err error) bool {
	var validation interface{ IsValidationError() bool }
	return errors.As(err, &validation) && validation.IsValidationError()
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
	"immich_url":      "IMMICH_URL",
	"immich_api_key":  "IMMICH_API_KEY",
	"signaling_url":   "SIGNALING_SERVER",
	"api_key":         "SHAREBRIDGE_API_KEY",
	"allowed_host":        "ALLOWED_SHAREBRIDGE_HOST",
	"nc_allowed_host":     "NC_ALLOWED_SHAREBRIDGE_HOST",
	"direct_webtransport": "SB_DIRECT_WT",
}

// settingLockedBy returns the environment variable managing a setting, or "".
func settingLockedBy(key string) string {
	if name := settingEnvVars[key]; name != "" && os.Getenv(name) != "" {
		return name
	}
	return ""
}

func parseWithin(value string, maxVal int) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maxVal {
		return 0, fmt.Errorf("Enter a whole number from 1 to %d.", maxVal)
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
	case "immich_url":
		value = strings.TrimSpace(value)
		if _, err := immich.New(immich.Config{BaseURL: value, AllowedHost: cfg.ImmichAllowedHost}); err != nil {
			return errors.New("Enter an HTTP or HTTPS URL that matches the allowed Immich host.")
		}
		if os.Getenv("IMMICH_API_KEY") != "" && cfg.ImmichAllowedHost == "" && value != cfg.ImmichURL {
			return errors.New("Set IMMICH_URL or IMMICH_ALLOWED_HOST before using an environment API key.")
		}
		cfg.ImmichURL = value
	case "immich_api_key":
		if cfg.ImmichAPIKey = strings.TrimSpace(value); cfg.ImmichAPIKey == "" || strings.ContainsAny(cfg.ImmichAPIKey, "\r\n") {
			return errors.New("Enter an Immich API key.")
		}
	case "immich_enabled", "nextcloud_enabled", "opencloud_enabled":
		enabled, err := parseSwitch(value)
		if err != nil {
			return err
		}
		switch key {
		case "immich_enabled":
			cfg.ImmichEnabled = &enabled
		case "nextcloud_enabled":
			cfg.NextcloudEnabled = &enabled
		case "opencloud_enabled":
			cfg.OpenCloudEnabled = &enabled
		}
	case "allowed_host":
		cfg.AllowedHost = strings.TrimSpace(value)
	case "nc_allowed_host":
		cfg.NCAllowedHost = strings.TrimSpace(value)
	case "default_relay_only":
		cfg.DefaultRelayOnly, err = parseSwitch(value)
	case "direct_webtransport":
		enabled, parseErr := parseSwitch(value)
		if parseErr != nil {
			return parseErr
		}
		cfg.DirectWebTransport = &enabled
	case "history_entries":
		cfg.HistoryEntries, err = parseWithin(value, 10000)
	case "history_days":
		cfg.HistoryDays, err = parseWithin(value, 365)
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
	// A registration already in progress can take ten seconds.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(14 * time.Second))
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
	writeUnavailable := func(msg string) {
		writeHTML(w, fmt.Sprintf(`<div class="quota-unavailable">%s</div>`, msg))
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
	periodEnd := quota.PeriodEnd.Format("Jan 2")
	if quota.PeriodEnd.Year() != time.Now().Year() {
		periodEnd = quota.PeriodEnd.Format("Jan 2, 2006")
	}

	writeHTML(w, fmt.Sprintf(`<div class="quota-info">
    <div class="quota-bar-container">
        <div class="quota-bar-used %s" style="width: %.1f%%;"></div>
    </div>
    <div class="quota-text">
        <span class="quota-remaining">%.2f GB remaining / %.0f GB quota</span>
        <span>%.0f%%</span>
    </div>
    <div class="quota-period">Resets %s</div>
</div>`,
		barClass, remainingPct, quota.RemainingGB, quota.LimitGB, remainingPct, periodEnd))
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

func (ws *WebServer) testImmichHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Agent unavailable.", http.StatusServiceUnavailable)
		return
	}
	cfg := ws.daemon.GetConfig()
	if !cfg.Integration("immich").Configured {
		http.Error(w, "Save the Immich URL and API key first.", http.StatusBadRequest)
		return
	}
	client, err := immich.New(immich.Config{BaseURL: cfg.ImmichURL, AllowedHost: cfg.ImmichAllowedHost, APIKey: cfg.ImmichAPIKey})
	if err != nil {
		http.Error(w, "Check the Immich URL and allowed host.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if _, err := client.PollShares(ctx); err != nil {
		http.Error(w, "Could not read shared links. Check the URL and API key.", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
