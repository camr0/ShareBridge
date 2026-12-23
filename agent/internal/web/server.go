package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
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

const (
	authMaxFailures = 10
	authWindow      = 5 * time.Minute
	authMaxEntries  = 4096
)

type authAttempt struct {
	failures int
	resetAt  time.Time
}

type authRateLimiter struct {
	mu       sync.Mutex
	attempts map[string]authAttempt
	now      func() time.Time
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{
		attempts: make(map[string]authAttempt),
		now:      time.Now,
	}
}

func (l *authRateLimiter) pruneLocked(now time.Time) {
	for ip, entry := range l.attempts {
		if now.After(entry.resetAt) {
			delete(l.attempts, ip)
		}
	}
}

func (l *authRateLimiter) evictIfFullLocked(now time.Time) {
	if len(l.attempts) < authMaxEntries {
		return
	}
	l.pruneLocked(now)
	if len(l.attempts) < authMaxEntries {
		return
	}
	var oldestIP string
	var oldestReset time.Time
	first := true
	for ip, entry := range l.attempts {
		if first || entry.resetAt.Before(oldestReset) {
			oldestIP = ip
			oldestReset = entry.resetAt
			first = false
		}
	}
	if !first {
		delete(l.attempts, oldestIP)
	}
}

func (l *authRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	entry, ok := l.attempts[ip]
	if !ok || now.After(entry.resetAt) {
		delete(l.attempts, ip)
		return true
	}
	return entry.failures < authMaxFailures
}

func (l *authRateLimiter) fail(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	entry, ok := l.attempts[ip]
	if !ok || now.After(entry.resetAt) {
		l.evictIfFullLocked(now)
		entry = authAttempt{resetAt: now.Add(authWindow)}
	}
	entry.failures++
	l.attempts[ip] = entry
	return entry.failures >= authMaxFailures
}

func (l *authRateLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.attempts, ip)
	l.mu.Unlock()
}

func isLoopbackAddr(addr string) bool {
	host := strings.TrimSuffix(strings.TrimSpace(addr), ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isLoopbackHost(hostHeader string) bool {
	host := strings.TrimSpace(hostHeader)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	return isLoopbackAddr(host)
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// WebServer provides the HTTP server for the agent admin UI.
type WebServer struct {
	settingsMu  sync.Mutex
	daemon      daemonProvider
	addr        string
	port        int
	password    string
	authLimiter *authRateLimiter
	server      *http.Server
	layoutTmpl  *template.Template
	staticFS    http.FileSystem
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
		daemon:      d,
		addr:        addr,
		port:        port,
		password:    password,
		authLimiter: newAuthRateLimiter(),
		layoutTmpl:  layoutTmpl,
		staticFS:    http.FS(staticSubFS),
	}, nil
}

// SetDaemon sets the daemon reference to resolve circular initialization.
func (ws *WebServer) SetDaemon(d *daemon.Daemon) { ws.daemon = d }

// Start registers routes and starts the HTTP server until ctx is cancelled or Stop is called.
func (ws *WebServer) Start(ctx context.Context) error {
	if !isLoopbackAddr(ws.addr) && ws.password == "" {
		return fmt.Errorf("refusing to bind admin UI to non-loopback address %q without UI_PASSWORD", ws.addr)
	}

	mux := http.NewServeMux()
	ws.registerRoutes(mux)

	var handler http.Handler = mux
	if isLoopbackAddr(ws.addr) {
		handler = hostCheckMiddleware(handler)
	}
	if ws.password != "" {
		handler = ws.authMiddleware(handler)
	}

	listenAddr := net.JoinHostPort(ws.addr, fmt.Sprintf("%d", ws.port))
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

func hostCheckMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "Forbidden - invalid Host header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (ws *WebServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		ip := clientIP(r.RemoteAddr)
		if ws.authLimiter != nil && !ws.authLimiter.allow(ip) {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", int(authWindow.Seconds())))
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
		_, password, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(password), []byte(ws.password)) != 1 {
			if ws.authLimiter != nil && ws.authLimiter.fail(ip) {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(authWindow.Seconds())))
				http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if ws.authLimiter != nil {
			ws.authLimiter.reset(ip)
		}
		next.ServeHTTP(w, r)
	})
}
