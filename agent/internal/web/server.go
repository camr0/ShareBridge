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
	"os"
	"strconv"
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

type authDecision int

const (
	authAllowed authDecision = iota
	authUnauthorized
	authRateLimited
)

// check atomically checks the rate limit, evaluates valid(), and updates failure state
// under a single lock so concurrent attempts cannot race past authMaxFailures.
func (l *authRateLimiter) check(key string, valid func() bool) authDecision {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	entry, ok := l.attempts[key]
	if ok && now.After(entry.resetAt) {
		delete(l.attempts, key)
		ok = false
	}
	if ok && entry.failures >= authMaxFailures {
		return authRateLimited
	}
	if valid() {
		delete(l.attempts, key)
		return authAllowed
	}
	if !ok {
		l.evictIfFullLocked(now)
		entry = authAttempt{resetAt: now.Add(authWindow)}
	}
	entry.failures++
	l.attempts[key] = entry
	if entry.failures >= authMaxFailures {
		return authRateLimited
	}
	return authUnauthorized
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

// normalizeHost extracts and normalizes a hostname from a Host header or allowlist entry.
// Returns "" for empty, wildcard, or malformed values.
func normalizeHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "* \t\r\n/@?\\") {
		return ""
	}
	var host string
	if h, port, err := net.SplitHostPort(raw); err == nil {
		if !isValidPort(port) {
			return ""
		}
		// Bracketed host literals (e.g. [::1]:7878) must be valid IP addresses,
		// not bracketed DNS names like [example.com]:443.
		if strings.HasPrefix(raw, "[") && net.ParseIP(h) == nil {
			return ""
		}
		host = h
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		if net.ParseIP(inner) == nil {
			return ""
		}
		host = inner
	} else if strings.ContainsAny(raw, "[]") {
		return ""
	} else if strings.Contains(raw, ":") {
		if net.ParseIP(raw) == nil {
			return ""
		}
		host = raw
	} else {
		host = raw
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !isValidHostname(host) {
		return ""
	}
	return host
}

func isValidHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func isValidPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

// parseAllowedHosts parses comma-separated trusted hostnames for hostCheckMiddleware.
// Wildcards and malformed entries are ignored safely.
func parseAllowedHosts(rawValues ...string) map[string]struct{} {
	allowed := make(map[string]struct{})
	for _, raw := range rawValues {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			host := normalizeHost(trimmed)
			if host == "" {
				log.Printf("web: ignoring invalid UI_ALLOWED_HOSTS entry %q", trimmed)
				continue
			}
			allowed[host] = struct{}{}
		}
	}
	return allowed
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func (ws *WebServer) authClientKey(r *http.Request) string {
	peerIP := clientIP(r.RemoteAddr)
	if !ws.trustLoopbackProxy || !isLoopbackAddr(peerIP) {
		return peerIP
	}
	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) > 0 {
		last := headers[len(headers)-1]
		if ip := net.ParseIP(strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])); ip != nil {
			return ip.String()
		}
	}
	return peerIP
}

// WebServer provides the HTTP server for the agent admin UI.
type WebServer struct {
	settingsMu         sync.Mutex
	daemon             daemonProvider
	addr               string
	port               int
	password           string
	allowedHosts       map[string]struct{}
	trustLoopbackProxy bool
	authLimiter        *authRateLimiter
	server             *http.Server
	layoutTmpl         *template.Template
	staticFS           http.FileSystem
}

// NewWebServer creates a new web server instance.
// Optional allowedHosts entries (each may be comma-separated) extend the loopback
// Host header allowlist when listening on a loopback address.
func NewWebServer(d daemonProvider, addr string, port int, password string, allowedHosts ...string) (*WebServer, error) {
	layoutTmpl, err := template.ParseFS(embeddedFS, "templates/layout.html", "templates/activity.html")
	if err != nil {
		return nil, fmt.Errorf("parse layout template: %w", err)
	}
	staticSubFS, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return nil, fmt.Errorf("create static sub-filesystem: %w", err)
	}
	return &WebServer{
		daemon:             d,
		addr:               addr,
		port:               port,
		password:           password,
		allowedHosts:       parseAllowedHosts(allowedHosts...),
		authLimiter:        newAuthRateLimiter(),
		trustLoopbackProxy: os.Getenv("UI_TRUST_LOOPBACK_PROXY") == "true",
		layoutTmpl:         layoutTmpl,
		staticFS:           http.FS(staticSubFS),
	}, nil
}

// SetDaemon sets the daemon reference to resolve circular initialization.
func (ws *WebServer) SetDaemon(d *daemon.Daemon) { ws.daemon = d }

func (ws *WebServer) handler() http.Handler {
	mux := http.NewServeMux()
	ws.registerRoutes(mux)

	var handler http.Handler = mux
	if isLoopbackAddr(ws.addr) {
		handler = hostCheckMiddleware(handler, ws.allowedHosts)
	}
	if ws.password != "" {
		handler = ws.authMiddleware(handler)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		handler.ServeHTTP(w, r)
	})
}

// Start registers routes and starts the HTTP server until ctx is cancelled or Stop is called.
func (ws *WebServer) Start(ctx context.Context) error {
	if !isLoopbackAddr(ws.addr) && ws.password == "" {
		return fmt.Errorf("refusing to bind admin UI to non-loopback address %q without UI_PASSWORD", ws.addr)
	}

	if !isLoopbackAddr(ws.addr) && os.Getenv("UI_ALLOW_INSECURE_HTTP") != "true" {
		return fmt.Errorf("refusing plaintext admin UI on %q: use a TLS proxy on loopback or set UI_ALLOW_INSECURE_HTTP=true on an isolated network", ws.addr)
	}

	listenAddr := net.JoinHostPort(ws.addr, fmt.Sprintf("%d", ws.port))
	ws.server = &http.Server{
		Addr:         listenAddr,
		Handler:      ws.handler(),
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
	mux.HandleFunc("GET /health", ws.healthHandler)

	mux.HandleFunc("GET /", ws.dashboardHandler)
	mux.HandleFunc("GET /setup", ws.setupHandler)
	mux.Handle("PUT /api/setup", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.saveSetupHandler)))
	mux.HandleFunc("GET /settings", ws.settingsHandler)
	mux.HandleFunc("GET /history", ws.historyHandler)
	mux.HandleFunc("GET /api/recent-downloads", ws.recentDownloadsHandler)
	mux.Handle("DELETE /api/history", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.clearHistoryHandler)))

	mux.HandleFunc("GET /api/shares", ws.listSharesHandler)
	mux.HandleFunc("GET /api/shares/{code}/details", ws.shareDetailsHandler)
	mux.Handle("PUT /api/shares/{code}/mode", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.setShareModeHandler)))
	mux.HandleFunc("GET /api/status", ws.statusHandler)
	mux.Handle("POST /api/settings/immich/test", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.testImmichHandler)))
	mux.HandleFunc("GET /api/settings/integrations", ws.integrationStatusHandler)
	mux.Handle("PUT /api/settings", http.NewCrossOriginProtection().Handler(ws.csrfMiddleware(ws.saveSettingsHandler)))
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

func hostCheckMiddleware(next http.Handler, allowedHosts map[string]struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := normalizeHost(r.Host)
		if host == "" {
			http.Error(w, "Forbidden - invalid Host header", http.StatusForbidden)
			return
		}
		if !isLoopbackAddr(host) {
			if _, ok := allowedHosts[host]; !ok {
				http.Error(w, "Forbidden - invalid Host header", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (ws *WebServer) healthHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (ws *WebServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		checkPassword := func() bool {
			_, password, ok := r.BasicAuth()
			return ok && subtle.ConstantTimeCompare([]byte(password), []byte(ws.password)) == 1
		}
		if ws.authLimiter != nil {
			switch ws.authLimiter.check(ws.authClientKey(r), checkPassword) {
			case authRateLimited:
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(authWindow.Seconds())))
				http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
				return
			case authUnauthorized:
				w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		} else if !checkPassword() {
			w.Header().Set("WWW-Authenticate", `Basic realm="ShareBridge Agent"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
