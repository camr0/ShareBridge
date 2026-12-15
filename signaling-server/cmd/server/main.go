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

		router := se.Router
		router.BindFunc(noIndexExceptHomepage)
		apiKeyAuth := middleware.APIKeyAuth(app)

		// WebSocket endpoints
		router.GET("/ws/agent", wrapHTTP(apiKeyAuth(handler.AgentWS(app, h, reg, cfg))))
		router.GET("/ws/client", wrapHTTP(handler.BrowserWS(app, h, cfg)))
		router.GET("/ws/relay", wrapHTTP(handler.RelayWS(app, reg, cfg)))

		// Public session & share routes
		router.GET("/sessions/{code}", handler.GetSessionInfo(app, h))
		router.GET("/share/{code}", serveShareRedirect(app))
		router.GET("/i/{key}", handler.ServeSessionFileNoCache(app, "./web/index.html", "key", "immich"))

		staticFiles := [][2]string{
			{"/", "./web/home.html"},
			{"/s/{code}", "./web/index.html"},
			{"/join", "./web/index.html"},
			{"/sw.js", "./web/sw.js"},
			{"/app.js", "./web/app.js"},
			{"/theme.js", "./web/theme.js"},
			{"/theme.css", "./web/theme.css"},
			{"/register", "./web/register.html"},
			{"/login", "./web/login.html"},
			{"/account", "./web/account.html"},
			{"/oauth2/callback", "./web/oauth-callback.html"},
		}
		for _, r := range staticFiles {
			router.GET(r[0], handler.ServeFileNoCache(r[1]))
		}
		router.GET("/src/{path...}", handler.ServeDirNoCache("./web/src"))
		router.GET("/noise-p256/{path...}", handler.ServeDirNoCache("./web/noise-p256"))

		// Authenticated API key management
		apiKeys := router.Group("/api/keys")
		apiKeys.Bind(apis.RequireAuth())
		apiKeys.POST("", handler.CreateAPIKey(app))
		apiKeys.GET("", handler.ListAPIKeys(app))
		apiKeys.POST("/{id}/rotate", handler.RotateAPIKey(app, h))
		apiKeys.DELETE("/{id}", handler.RevokeAPIKey(app, h))

		// Account endpoints
		accountGroup := router.Group("/api/account")
		accountGroup.Bind(apis.RequireAuth())
		accountGroup.GET("", handler.GetAccount(app))
		accountGroup.GET("/sign-in-methods", handler.GetSignInMethods(app))
		accountGroup.POST("/sign-in-methods/password", handler.SetSignInMethodPassword(app))
		accountGroup.DELETE("/sign-in-methods/password", handler.DeleteSignInMethodPassword(app))
		accountGroup.DELETE("/sign-in-methods/{provider}", handler.DeleteSignInMethodOAuth2(app))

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
			e.Record.Set("turn_baseline_bytes", 0.0)
			return e.Next()
		})

		bindPasswordSetHooks(app)

		log.Printf("signaling server listening on :%s", cfg.Port)
		log.Printf("pocketbase data dir: %s", cfg.DataDir)
		return se.Next()
	})

	os.Args = append(os.Args, "--http=0.0.0.0:"+cfg.Port)
	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

// bindPasswordSetHooks keeps users.password_set and the persisted user
// credentials authoritative on every create/update. The create/update hooks run
// pre-save, before validation and before PocketBase's own save execution. The
// post-update hook refreshes the saved baseline so a repeated save of the same
// Record instance is compared against the persisted row, not its initially
// loaded snapshot.
func bindPasswordSetHooks(app core.App) {
	app.OnRecordCreate("users").BindFunc(func(e *core.RecordEvent) error {
		syncPasswordSetOnCreate(e.Record)
		return e.Next()
	})
	app.OnRecordUpdate("users").BindFunc(func(e *core.RecordEvent) error {
		if err := syncUserCredentialsOnUpdate(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("users").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if err := refreshSavedBaseline(e.Record); err != nil {
			return fmt.Errorf("refresh saved user %s baseline: %w", e.Record.Id, err)
		}
		return nil
	})
}

// refreshSavedBaseline makes Record.Original() reflect the rows just persisted
// by PocketBase.
//
// Record.PostScan snapshots FieldsData, whose password getter returns the plain
// value; PocketBase clears that plain value after a successful save, which would
// otherwise drop the hash from the refreshed baseline. Temporarily expose the
// stored hash through the plain slot while snapshotting and restore the record
// value right after.
func refreshSavedBaseline(record *core.Record) error {
	current, _ := record.GetRaw(core.FieldNamePassword).(*core.PasswordFieldValue)
	if current != nil && current.Hash != "" {
		record.SetRaw(core.FieldNamePassword, &core.PasswordFieldValue{Hash: current.Hash, Plain: current.Hash})
	}
	err := record.PostScan()
	if current != nil {
		record.SetRaw(core.FieldNamePassword, current)
	}
	return err
}

// syncPasswordSetOnCreate records whether the new user account was given a real
// (user-chosen) password. PocketBase clears PasswordFieldValue.Plain for the
// random password it injects for OAuth2 signups.
func syncPasswordSetOnCreate(record *core.Record) {
	pv, ok := record.GetRaw(core.FieldNamePassword).(*core.PasswordFieldValue)
	record.Set("password_set", ok && pv.Plain != "")
}

// syncUserCredentialsOnUpdate keeps password_set authoritative and protects the
// persisted credentials from stale full saves.
//
// password_set is derived only from a real password change made by this record
// instance; a save carrying a stale or tampered password_set value has it
// replaced with the persisted one. The flag is true only when a real plaintext
// password was supplied; random-password replacements (SetRandomPassword or
// OAuth2's replacement of an unverified account's password) set it false.
//
// Credentials are protected because PocketBase's OAuth2 flow (and similar
// flows) can load a user record, perform provider network calls, then save the
// whole record. If the password hash or token key of such a stale snapshot
// differs from the persisted row, while this record instance never
// intentionally changed it (no plaintext password and unchanged hash/tokenKey
// relative to its own Original()), the persisted values are restored before the
// save instead of clobbering a concurrent credential change.
func syncUserCredentialsOnUpdate(app core.App, record *core.Record) error {
	storedRecord, err := app.FindRecordById("users", record.Id)
	if err != nil {
		return fmt.Errorf("load stored user %s: %w", record.Id, err)
	}

	storedFlag := storedRecord.GetBool("password_set")
	storedHash := storedRecord.GetString(core.FieldNamePassword + ":hash")

	current, _ := record.GetRaw(core.FieldNamePassword).(*core.PasswordFieldValue)
	currentPlain := ""
	if current != nil {
		currentPlain = current.Plain
	}
	currentHash := record.GetString(core.FieldNamePassword + ":hash")

	// Compare against this record's own loaded state so a stale copy that never
	// changed its password cannot be mistaken for an intentional change, and
	// against the persisted row so repeated saves of one instance stay stable.
	// The "password:hash" getter handles both scanned PasswordFieldValue data
	// and the hash strings produced by refreshSavedBaseline.
	originalHash := record.Original().GetString(core.FieldNamePassword + ":hash")

	intentionalHashChange := currentPlain != "" || currentHash != originalHash
	if !intentionalHashChange && storedHash != "" && currentHash != storedHash {
		// The record was loaded before a concurrent credential change. Restore
		// the persisted hash with an empty Plain so PocketBase does not treat
		// this save as a password change (which would rotate the token key).
		record.SetRaw(core.FieldNamePassword, &core.PasswordFieldValue{Hash: storedHash})
		currentHash = storedHash
	}

	passwordChanged := currentPlain != "" ||
		(currentHash != originalHash && currentHash != storedHash)
	if !passwordChanged {
		record.Set("password_set", storedFlag)
	} else {
		record.Set("password_set", currentPlain != "")
	}

	// A stale full save must not revert an email change either: restore the
	// persisted email when this record instance did not change its own email,
	// and preserve the persisted verification state alongside it unless this
	// record instance intentionally changed verified itself.
	original := record.Original()
	if record.Email() == original.Email() && record.Email() != storedRecord.Email() {
		record.SetEmail(storedRecord.Email())
	}
	if record.Verified() == original.Verified() && record.Verified() != storedRecord.Verified() {
		record.SetVerified(storedRecord.Verified())
	}

	// Same protection for the token key: restore the persisted one unless this
	// record instance intentionally changed it.
	originalTokenKey := record.Original().GetString(core.FieldNameTokenKey)
	currentTokenKey := record.TokenKey()
	storedTokenKey := storedRecord.TokenKey()
	if currentTokenKey == originalTokenKey && storedTokenKey != "" && currentTokenKey != storedTokenKey {
		record.SetTokenKey(storedTokenKey)
	}

	return nil
}

func noIndexExceptHomepage(e *core.RequestEvent) error {
	if e.Request.URL.Path != "/" {
		e.Response.Header().Set("X-Robots-Tag", "noindex")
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
