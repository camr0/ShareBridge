package web

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"sharebridge/agent/internal/config"
)

type pageData struct {
	Title      string
	ActivePage string
	Version    string
	Uptime     string
	GoVersion  string
	ConfigPath string
	Config     config.Config
	EnvManaged envManagedData
}

type envManagedField struct {
	ID  string
	Var string
}

type envManagedData struct {
	SignalingURL  envManagedField
	APIKey        envManagedField
	AllowedHost   envManagedField
	NCAllowedHost envManagedField
}

type sessionData struct {
	Code               string
	ShareURL           string
	PublicURL          string
	Downloads          int
	MaxDownloads       int
	RelayOnly          bool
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
		EnvManaged: envManagedData{
			SignalingURL:  envManagedIfSet("signaling-url-managed", "SIGNALING_SERVER"),
			APIKey:        envManagedIfSet("api-key-managed", "SHAREBRIDGE_API_KEY"),
			AllowedHost:   envManagedIfSet("allowed-host-managed", "ALLOWED_SHAREBRIDGE_HOST"),
			NCAllowedHost: envManagedIfSet("nc-allowed-host-managed", "NC_ALLOWED_SHAREBRIDGE_HOST"),
		},
		GoVersion:  runtime.Version(),
		ConfigPath: configPath,
	})
}

func envManagedIfSet(id, name string) envManagedField {
	if os.Getenv(name) != "" {
		return envManagedField{ID: id, Var: name}
	}
	return envManagedField{}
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
