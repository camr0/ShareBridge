package web

import (
	"fmt"
	"html/template"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/store"
)

type pageData struct {
	Activity      []activityRow
	Unprotected   bool
	HistoryLimits string
	Title         string
	ActivePage    string
	Version       string
	Uptime        string
	StatusChip    template.HTML
	GoVersion     string
	ConfigPath    string
	Config        config.Config

	ImmichHostEnv, ImmichIntervalEnv bool
	ServerURL, APIKey                textSetting
	Integrations                     []integrationRow
}

// textSetting is a typed-in setting with its own Save button.
type textSetting struct {
	Key, Label, Value, Placeholder, Help string
	Secret, NeedsRestart                 bool
	PairedKey                            string
	HasValue                             bool
}

// EnvVar names the environment variable that locks the setting, if any.
func (s textSetting) EnvVar() string { return settingLockedBy(s.Key) }

type shareData struct {
	Activity []activityRow
	store.SessionEntry
	DisplayName        string
	PublicURL          string
	ExpiresAtFormatted string
}

func (ws *WebServer) renderPage(w http.ResponseWriter, name string, data pageData) {
	tmpl, err := ws.layoutTmpl.Clone()
	if err != nil {
		http.Error(w, fmt.Sprintf("clone layout template: %v", err), http.StatusInternalServerError)
		return
	}
	if _, err = tmpl.ParseFS(embeddedFS, "templates/"+name); err != nil {
		http.Error(w, fmt.Sprintf("parse page template: %v", err), http.StatusInternalServerError)
		return
	}
	if data.Version == "" {
		data.Version = "dev"
	}
	if data.Uptime == "" {
		if ws.daemon != nil {
			data.Uptime = formatUptime(time.Now().Add(-ws.daemon.GetUptime()))
		} else {
			data.Uptime = "unknown"
		}
	}
	data.StatusChip = ws.statusChip()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		http.Error(w, fmt.Sprintf("execute template: %v", err), http.StatusInternalServerError)
	}
}

func (ws *WebServer) dashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" && ws.daemon != nil && ws.daemon.GetConfig().SetupPending {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	ws.renderPage(w, "dashboard.html", pageData{Title: "Dashboard", ActivePage: "dashboard"})
}

func (ws *WebServer) settingsHandler(w http.ResponseWriter, r *http.Request) {
	var cfg config.Config
	var configPath string
	if ws.daemon != nil {
		if c := ws.daemon.GetConfig(); c != nil {
			cfg = *c
		}
		configPath = ws.daemon.GetConfigPath()
	}
	w.Header().Set("Cache-Control", "no-store")
	ws.renderPage(w, "settings.html", pageData{
		Title:      "Settings",
		ActivePage: "settings",
		Config:     cfg,
		GoVersion:  runtime.Version(),
		ConfigPath: configPath,

		ImmichHostEnv:     os.Getenv("IMMICH_ALLOWED_HOST") != "",
		ImmichIntervalEnv: os.Getenv("IMMICH_POLL_INTERVAL") != "",

		ServerURL: textSetting{
			Key: "signaling_url", PairedKey: "api_key", Label: "Server URL", Value: cfg.SignalingURL, NeedsRestart: true,
			Placeholder: "wss://share.example.com",
		},
		APIKey: textSetting{
			Key: "api_key", Secret: true, Label: "API key", NeedsRestart: true,
			HasValue:    cfg.APIKey != "",
			Placeholder: secretPlaceholder(cfg.APIKey, "ocs_..."),
			Help:        "Create a key on the Account page of your ShareBridge signaling server. It is shown only once.",
		},
		Integrations: ws.integrationRows(&cfg),
	})
}

func formatUptime(start time.Time) string {
	d := time.Since(start)
	hours := int(d.Hours())
	if hours >= 24 {
		if rem := hours % 24; rem > 0 {
			return fmt.Sprintf("%dd %dh", hours/24, rem)
		}
		return fmt.Sprintf("%dd", hours/24)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes())%60)
}

func secretPlaceholder(current, emptyPlaceholder string) string {
	if current != "" {
		return "Saved — enter a new key to replace"
	}
	return emptyPlaceholder
}

func wsToHTTP(u string) string {
	if rest, ok := strings.CutPrefix(u, "wss://"); ok {
		u = "https://" + rest
	} else if rest, ok := strings.CutPrefix(u, "ws://"); ok {
		u = "http://" + rest
	}
	return strings.TrimSuffix(u, "/")
}

// derivePublicURL converts a signaling WebSocket URL to a public share URL.
func derivePublicURL(signalingURL, code, shareType string) string {
	base := strings.TrimSuffix(wsToHTTP(signalingURL), "/ws")
	prefix := "/s/"
	if shareType == "immich" {
		prefix = "/i/"
	}
	return base + prefix + code
}

type integrationRow struct {
	config.Integration
	Status      string
	Description string        `json:"-"`
	Switch      string        `json:"-"`
	TestURL     string        `json:"-"`
	Fields      []textSetting `json:"-"`
}

func (ws *WebServer) integrationRows(cfg *config.Config) []integrationRow {
	counts := make(map[string]int)
	if ws.daemon != nil {
		for _, session := range ws.daemon.ListSessions() {
			counts[session.ShareType]++
		}
	}
	rows := []integrationRow{
		{
			Integration: cfg.Integration("immich"),
			Description: "Shared photo and video albums",
			Switch:      "immich_enabled",
			TestURL:     "/api/settings/immich/test",
			Fields: []textSetting{
				{Key: "immich_url", PairedKey: "immich_api_key", Label: "Server URL", Value: cfg.ImmichURL, Placeholder: "https://photos.example.com"},
				{Key: "immich_api_key", Secret: true, Label: "API key", HasValue: cfg.ImmichAPIKey != "", Placeholder: secretPlaceholder(cfg.ImmichAPIKey, "Immich API key")},
			},
		},
	}
	for index := range rows {
		row := &rows[index]
		switch {
		case !row.Configured:
			row.Status = "Not set up"
		case !row.Enabled:
			row.Status = "Off"
		default:
			row.Status = ws.daemon.IntegrationStatus(row.ID)
			if row.Status == "" {
				row.Status = "Connecting…"
			}
			if row.Status != "Connected" && row.Status != "On" {
				continue
			}
			row.Status += fmt.Sprintf(", %d share", counts[row.ID])
			if counts[row.ID] != 1 {
				row.Status += "s"
			}
		}
	}
	return rows
}

func (ws *WebServer) integrationStatusHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Agent unavailable.", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, ws.integrationRows(ws.daemon.GetConfig()))
}
