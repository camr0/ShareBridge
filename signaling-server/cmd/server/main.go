package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/handler"
	"sharebridge/server/internal/hub"
	"sharebridge/server/internal/middleware"
	"sharebridge/server/internal/relay"
	_ "sharebridge/server/migrations"
)

func main() {
	cfg := config.Load()
	h := hub.New()
	reg := relay.NewRegistry(cfg.RelayPendingWaitWindow)

	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: cfg.DataDir})

	if cfg.HasSMTP() {
		app.OnBootstrap().BindFunc(func(e *core.BootstrapEvent) error {
			s := app.Settings()
			s.SMTP.Enabled = true
			s.SMTP.Host = cfg.SMTPHost
			s.SMTP.Port, _ = strconv.Atoi(cfg.SMTPPort)
			s.SMTP.Username = cfg.SMTPUser
			s.SMTP.Password = cfg.SMTPPassword
			return e.Next()
		})
	}

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := handler.ConfigureAuthMethods(app, cfg); err != nil {
			return err
		}
		app.OnRecordAuthWithOAuth2Request().BindFunc(handler.GuardOAuth2Linking)
		app.OnRecordRequestVerificationRequest("users").BindFunc(handler.GuardVerificationResend(2 * time.Minute))

		router := se.Router
		router.Bind(&hook.Handler[*core.RequestEvent]{
			Id:       "redactAPIKeyQuery",
			Priority: apis.DefaultActivityLoggerMiddlewarePriority + 1,
			Func:     middleware.RedactAPIKeyQuery,
		})
		router.BindFunc(noIndexExceptHomepage)
		router.BindFunc(noReferrerOnOAuthCallback)
		apiKeyAuth := middleware.APIKeyAuthWithOptions(app, middleware.APIKeyAuthOptions{
			AllowQueryParam: cfg.AllowQueryAPIKey,
		})

		// WebSocket endpoints
		router.GET("/ws/agent", wrapHTTP(apiKeyAuth(handler.AgentWS(app, h, reg, cfg))))
		router.GET("/ws/client", wrapHTTP(handler.BrowserWS(app, h, cfg)))
		router.GET("/ws/relay", wrapHTTP(handler.RelayWS(app, reg, cfg)))

		// Public session & share routes
		router.GET("/sessions/{code}", handler.GetSessionInfo(app, h))
		router.GET("/share/{code}", serveShareRedirect(app))
		router.GET("/s/{code}", handler.ServeSessionFileNoCache(app, "./web/index.html", "code", ""))
		router.GET("/i/{key}", handler.ServeSessionFileNoCache(app, "./web/index.html", "key", "immich"))

		staticFiles := [][2]string{
			{"/", "./web/home.html"},
			{"/join", "./web/index.html"},
			{"/sw.js", "./web/sw.js"},
			{"/theme.js", "./web/theme.js"},
			{"/theme.css", "./web/theme.css"},
			{"/favicon.svg", "./web/favicon.svg"},
			{"/link-preview.png", "./web/link-preview.png"},
			{"/register", "./web/register.html"},
			{"/login", "./web/login.html"},
			{"/account", "./web/account.html"},
			{"/oauth2/callback", "./web/oauth-callback.html"},
			{"/privacy", "./web/privacy.html"},
		}
		for _, r := range staticFiles {
			router.GET(r[0], handler.ServeFileNoCache(r[1]))
		}
		router.GET("/src/{path...}", handler.ServeDirNoCache("./web/src"))

		// Authenticated API key management
		apiKeys := router.Group("/api/keys")
		apiKeys.Bind(apis.RequireAuth())
		apiKeys.POST("", handler.CreateAPIKey(app)).BindFunc(handler.RequireHostingAccess(cfg))
		apiKeys.GET("", handler.ListAPIKeys(app))
		apiKeys.POST("/{id}/rotate", handler.RotateAPIKey(app, h))
		apiKeys.DELETE("/{id}", handler.RevokeAPIKey(app, h))

		// Account endpoints
		accountGroup := router.Group("/api/account")
		accountGroup.Bind(apis.RequireAuth())
		accountGroup.GET("", handler.GetAccount(app, cfg))
		accountGroup.POST("/invite", handler.RedeemInvite)
		handler.BindSignInMethods(accountGroup)

		quotaHandler := handler.GetAccountQuota(app)
		router.GET("/api/account/quota", wrapHTTP(apiKeyAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ev := &core.RequestEvent{App: app}
			ev.Request, ev.Response = r, w
			_ = quotaHandler(ev)
		}))))

		app.Cron().MustAdd("expiry_cleanup", "*/5 * * * *", func() {
			if err := deleteExpiredSessions(app); err != nil {
				log.Printf("error cleaning expired sessions: %v", err)
			}
		})
		app.Cron().MustAdd("relay_registry_cleanup", "* * * * *", func() {
			reg.CleanupExpired(time.Now().UTC())
		})

		app.OnRecordCreate("users").BindFunc(func(e *core.RecordEvent) error {
			now := time.Now().UTC()
			e.Record.Set("relay_quota_gb", cfg.DefaultQuotaGB)
			e.Record.Set("current_period_usage_gb", 0.0)
			e.Record.Set("quota_period_start", now)
			e.Record.Set("quota_period_end", now.Add(30*24*time.Hour))
			return e.Next()
		})

		app.OnRecordCreate("users").BindFunc(handler.GrantHostingToNewUsers(cfg))
		bindPasswordSetHooks(app)
		bindQuotaFieldLockHooks(app)

		log.Printf("signaling server listening on :%s", cfg.Port)
		log.Printf("pocketbase data dir: %s", cfg.DataDir)
		return se.Next()
	})

	os.Args = append(os.Args, "--http=0.0.0.0:"+cfg.Port)
	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

func noIndexExceptHomepage(e *core.RequestEvent) error {
	if e.Request.URL.Path != "/" {
		e.Response.Header().Set("X-Robots-Tag", "noindex")
	}
	return e.Next()
}

func noReferrerOnOAuthCallback(e *core.RequestEvent) error {
	if e.Request.URL.Path == "/oauth2/callback" {
		e.Response.Header().Set("Referrer-Policy", "no-referrer")
	}
	return e.Next()
}

func wrapHTTP(h http.Handler) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		h.ServeHTTP(e.Response, e.Request)
		return nil
	}
}

func deleteExpiredSessions(app core.App) error {
	records, err := app.FindAllRecords("sessions")
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, record := range records {
		if expiresAt := record.GetDateTime("expires_at"); !expiresAt.IsZero() && !expiresAt.Time().After(now) {
			if err := app.Delete(record); err != nil {
				return fmt.Errorf("delete expired session %s: %w", record.Id, err)
			}
		}
	}
	return nil
}

func serveShareRedirect(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		code := e.Request.PathValue("code")
		if code == "" {
			return e.NotFoundError("session not found", nil)
		}
		records, err := app.FindRecordsByFilter("sessions", "code = {:code}", "", 1, 0, map[string]any{"code": code})
		if err != nil || len(records) == 0 {
			return e.NotFoundError("session not found", nil)
		}
		prefix := "/s/"
		if records[0].GetString("share_type") == "immich" {
			prefix = "/i/"
		}
		return e.Redirect(http.StatusFound, prefix+code)
	}
}
