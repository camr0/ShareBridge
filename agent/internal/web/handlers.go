package web

import (
	"fmt"
	"net/http"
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
	GoVersion     string
	ConfigPath    string
	Config        config.Config

	ServerURL, APIKey, OpenCloudHost, NextcloudHost textSetting
}

// textSetting is a typed-in setting with its own Save button.
type textSetting struct {
	Key, Label, Value, Placeholder, Help string
	NeedsRestart                         bool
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
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		http.Error(w, fmt.Sprintf("execute template: %v", err), http.StatusInternalServerError)
	}
}

func (ws *WebServer) pageHandler(title, activePage, tmpl string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ws.renderPage(w, tmpl, pageData{Title: title, ActivePage: activePage})
	}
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
	ws.renderPage(w, "settings.html", pageData{
		Title:      "Settings",
		ActivePage: "settings",
		Config:     cfg,
		GoVersion:  runtime.Version(),
		ConfigPath: configPath,

		ServerURL: textSetting{
			Key: "signaling_url", Label: "Server URL", Value: cfg.SignalingURL, NeedsRestart: true,
			Placeholder: "wss://share.example.com",
		},
		APIKey: textSetting{
			Key: "api_key", Label: "API key", Value: cfg.APIKey, NeedsRestart: true,
			Placeholder: "ocs_...",
			Help:        "Create a key on the Account page of your ShareBridge signaling server. It is shown only once.",
		},
		OpenCloudHost: textSetting{
			Key: "allowed_host", Label: "OpenCloud allowed host", Value: cfg.AllowedHost,
			Placeholder: "opencloud.example.com",
			Help:        "Hostname of your OpenCloud instance. Also required to create OpenCloud shares from the dashboard.",
		},
		NextcloudHost: textSetting{
			Key: "nc_allowed_host", Label: "Nextcloud allowed host", Value: cfg.NCAllowedHost,
			Placeholder: "nextcloud.example.com",
			Help:        "Hostname of your Nextcloud instance. Also required to create Nextcloud shares from the dashboard.",
		},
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
