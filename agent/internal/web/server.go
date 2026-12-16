package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
	"sharebridge/agent/internal/history"
	"sharebridge/agent/internal/traffic"
)

//go:embed static/* templates/*
var embeddedFS embed.FS

var fragmentTemplates = template.Must(template.ParseFS(embeddedFS, "templates/share-row.html", "templates/share-details.html", "templates/activity.html"))

// daemonProvider is the set of Daemon methods used by web handlers.
type daemonProvider interface {
	ListSessions() []*daemon.Session
	GetSession(code string) *daemon.Session
	GetConfig() *config.Config
	CreateSession(ctx context.Context, shareURL, shareType, password string, expiry time.Duration, maxDownloads int, relayOnly bool) (string, error)
	RevokeSession(code string) error
	SetRelayOnly(ctx context.Context, code string, relayOnly bool) error
	HasTURN() bool
	IsConnected() bool
	IntegrationStatus(string) string
	GetUptime() time.Duration
	GetConfigPath() string
	SaveConfig(cfg *config.Config) error
	Traffic() traffic.Snapshot
	History() *history.Store
}

// WebServer provides the HTTP server for the agent admin UI.
type WebServer struct {
	settingsMu sync.Mutex
	daemon     daemonProvider
	addr       string
	port       int
	password   string
	server     *http.Server
	layoutTmpl *template.Template
	staticFS   http.FileSystem
}

// NewWebServer creates a new web server instance.
func NewWebServer(d daemonProvider, addr string, port int, password string) (*WebServer, error) {
	layoutTmpl, err := template.ParseFS(embeddedFS, "templates/layout.html", "templates/activity.html")
	if err != nil {
		return nil, fmt.Errorf("parse layout template: %w", err)
	}
	staticSubFS, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return nil, fmt.Errorf("create static sub-filesystem: %w", err)
	}
	return &WebServer{
		daemon:     d,
		addr:       addr,
		port:       port,
		password:   password,
		layoutTmpl: layoutTmpl,
		staticFS:   http.FS(staticSubFS),
	}, nil
}

// SetDaemon sets the daemon reference to resolve circular initialization.
func (ws *WebServer) SetDaemon(d *daemon.Daemon) { ws.daemon = d }

// Start registers routes and starts the HTTP server until ctx is cancelled or Stop is called.
func (ws *WebServer) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	ws.registerRoutes(mux)

	var handler http.Handler = mux
	if ws.password != "" {
		handler = ws.authMiddleware(handler)
	}

	listenAddr := fmt.Sprintf("%s:%d", ws.addr, ws.port)
	ws.server = &http.Server{
		Addr:         listenAddr,
		Handler:      handler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	errChan := make(chan error, 1)
	go func() {
		log.Printf("web server starting on http://%s", listenAddr)
		if err := ws.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	select {
	case err := <-errChan:
		return fmt.Errorf("web server error: %w", err)
	case <-ctx.Done():
		log.Println("web server shutting down due to context cancellation")
		return ws.Stop()
	}
}

// Stop gracefully shuts down the HTTP server.
func (ws *WebServer) Stop() error {
	if ws.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.server.Shutdown(ctx); err != nil {
		return fmt.Errorf("web server shutdown: %w", err)
	}
	log.Println("web server stopped")
	return nil
}

func (ws *WebServer) registerRoutes(mux *http.ServeMux) {
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(ws.staticFS)))

	mux.HandleFunc("GET /", ws.pageHandler("Dashboard", "dashboard", "dashboard.html"))
	mux.HandleFunc("GET /settings", ws.settingsHandler)
	mux.HandleFunc("GET /history", ws.historyHandler)
	mux.HandleFunc("GET /api/recent-downloads", ws.recentDownloadsHandler)
	mux.Handle("DELETE /api/history", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.clearHistoryHandler)))

	mux.HandleFunc("GET /api/shares", ws.listSharesHandler)
	mux.HandleFunc("GET /api/shares/{code}/details", ws.shareDetailsHandler)
	mux.Handle("PUT /api/shares/{code}/mode", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.setShareModeHandler)))
	mux.HandleFunc("GET /api/status", ws.statusHandler)
	mux.HandleFunc("GET /api/turn-status", ws.turnStatusHandler)
	mux.Handle("POST /api/settings/immich/test", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.testImmichHandler)))
	mux.HandleFunc("GET /api/settings/integrations", ws.integrationStatusHandler)
	mux.Handle("PUT /api/settings", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.saveSettingsHandler)))
	mux.HandleFunc("GET /api/relay-quota", ws.relayQuotaHandler)
	mux.HandleFunc("GET /api/quota-inline", ws.quotaInlineHandler)
	mux.HandleFunc("GET /api/traffic-widget", ws.trafficWidgetHandler)

	v1 := func(h http.HandlerFunc) http.HandlerFunc {
		return ws.corsMiddleware(ws.apiKeyMiddleware(h))
	}
	mux.HandleFunc("GET /api/v1/shares", v1(ws.v1ListSharesHandler))
	mux.HandleFunc("POST /api/v1/shares", v1(ws.v1CreateShareHandler))
	mux.HandleFunc("DELETE /api/v1/shares/{code}", v1(ws.v1RevokeShareHandler))
	mux.HandleFunc("GET /api/v1/settings", v1(ws.v1SettingsHandler))
	mux.HandleFunc("OPTIONS /api/v1/{path...}", ws.corsMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
}

// csrfMiddleware verifies HX-Request or X-Requested-With on non-GET/HEAD requests.
func (ws *WebServer) csrfMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("HX-Request") != "true" && r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
				http.Error(w, "Forbidden - CSRF check failed", http.StatusForbidden)
				return
			}
		}
		next(w, r)
	}
}

func (ws *WebServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		_, password, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(password), []byte(ws.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (ws *WebServer) corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ws.requireDaemonV1(w) {
			return
		}
		cfg := ws.daemon.GetConfig()
		origin := r.Header.Get("Origin")
		allowedOrigin := ""
		for _, id := range []string{"opencloud", "nextcloud"} {
			integration := cfg.Integration(id)
			if !integration.Enabled {
				continue
			}
			candidate := "https://" + integration.Host
			if allowedOrigin == "" || origin == candidate {
				allowedOrigin = candidate
			}
		}
		if allowedOrigin == "" {
			writeV1Error(w, http.StatusServiceUnavailable, "No extension is enabled", "MISCONFIGURED")
			return
		}
		if origin != "" && allowedOrigin != origin {
			writeV1Error(w, http.StatusForbidden, "Origin is not allowed", "FORBIDDEN")
			return
		}
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func (ws *WebServer) apiKeyMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ws.requireDaemonV1(w) {
			return
		}
		provided := r.Header.Get("X-API-Key")
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(ws.daemon.GetConfig().AgentAPIKey)) != 1 {
			writeV1Error(w, http.StatusUnauthorized, "Invalid API key", "UNAUTHORIZED")
			return
		}
		next(w, r)
	}
}
