package handler

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/core"
	"sharebridge/server/internal/hub"
)

func jsonErr(e *core.RequestEvent, status int, msg string) error {
	return e.JSON(status, map[string]string{"error": msg})
}

type iceServer struct {
	URLs []string `json:"urls"`
}

func buildICEConfig(stunURL string) []iceServer {
	return []iceServer{{URLs: []string{stunURL}}}
}

func sendWSError(ctx context.Context, h *hub.Hub, conn *websocket.Conn, msg string) {
	h.SendDirect(ctx, conn, map[string]string{"type": "error", "message": msg})
}

func closeWSError(ctx context.Context, h *hub.Hub, conn *websocket.Conn, code websocket.StatusCode, msg, reason string) {
	sendWSError(ctx, h, conn, msg)
	conn.Close(code, reason)
}

func getSessionByCode(app core.App, code string) (*core.Record, error) {
	records, err := app.FindRecordsByFilter("sessions", "code = {:code}", "", 1, 0, map[string]any{"code": code})
	if err != nil || len(records) == 0 {
		return nil, err
	}
	return records[0], nil
}

const (
	defaultCSP           = "object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	frameOptionsDeny     = "DENY"
	frameOptionsSameOrig = "SAMEORIGIN"
)

func setSecurityHeaders(e *core.RequestEvent, frameOptions string) {
	h := e.Response.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", frameOptions)
	h.Set("Content-Security-Policy", defaultCSP)
}

// ServeFileNoCache serves a single static file with Cache-Control: no-store.
func ServeFileNoCache(path string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		setSecurityHeaders(e, frameOptionsDeny)
		e.Response.Header().Set("Cache-Control", "no-store")
		http.ServeFile(e.Response, e.Request, path)
		return nil
	}
}

func sessionExpired(rec *core.Record) bool {
	expires := rec.GetDateTime("expires_at")
	return !expires.IsZero() && !expires.Time().After(time.Now())
}

func sessionUnavailableHTML(path, shareType string, missing bool) (string, error) {
	page, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	header, rest, hasHeader := strings.Cut(string(page), "<!-- share-entry -->")
	_, rest, hasBridge := strings.Cut(rest, "<!-- share-bridge -->")
	bridge, _, hasDetails := strings.Cut(rest, "<!-- share-details -->")
	if !hasHeader || !hasBridge || !hasDetails {
		return "", errors.New("missing share page sections")
	}

	heading := "Share Expired"
	message := "Ask the sender for a new link."
	if missing {
		heading = "This link is unavailable"
		message = "It may have expired or been removed. " + message
	}
	if missing && shareType == "immich" {
		message = "If this link was just created, wait 5 seconds and try again. Otherwise it may have expired or been removed. Ask the sender for a new link."
	}
	header = strings.Replace(header, "<title>ShareBridge</title>", "<title>"+heading+" · ShareBridge</title>", 1)
	return header + `<div id="join-section" data-view="link-expired"></div>` + bridge +
		`<h1 id="link-title">` + heading + `</h1></section><p id="status">` + message + `</p></main></body></html>`, nil
}

// ServeSessionFileNoCache serves a static shell only when routeParam maps to an
// existing session (optionally matching shareType).
func ServeSessionFileNoCache(app core.App, path, routeParam, shareType string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		code := e.Request.PathValue(routeParam)
		if code == "" {
			return e.NotFoundError("session not found", nil)
		}

		filter, params := "code = {:code}", map[string]any{"code": code}
		if shareType != "" {
			filter += " && share_type = {:share_type}"
			params["share_type"] = shareType
		}
		records, err := app.FindRecordsByFilter("sessions", filter, "", 1, 0, params)
		if err != nil {
			return e.InternalServerError("failed to lookup session", err)
		}
		setSecurityHeaders(e, frameOptionsDeny)
		e.Response.Header().Set("Cache-Control", "no-store")
		missing := len(records) == 0
		if missing || sessionExpired(records[0]) {
			page, err := sessionUnavailableHTML(path, shareType, missing)
			if err != nil {
				return e.InternalServerError("failed to load share page", err)
			}
			return e.HTML(http.StatusNotFound, page)
		}
		http.ServeFile(e.Response, e.Request, path)
		return nil
	}
}

func ServeDirNoCache(root string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		relPath := filepath.Clean(e.Request.PathValue("path"))
		if relPath == "." || relPath == "" || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
			return e.NotFoundError("file not found", nil)
		}
		frameOptions := frameOptionsDeny
		if strings.HasPrefix(filepath.ToSlash(relPath), "vendor/streamsaver-") {
			frameOptions = frameOptionsSameOrig
		}
		setSecurityHeaders(e, frameOptions)
		e.Response.Header().Set("Cache-Control", "no-store")
		http.ServeFile(e.Response, e.Request, filepath.Join(root, relPath))
		return nil
	}
}

type SessionInfoResponse struct {
	Code      string     `json:"code"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	IsActive  bool       `json:"is_active"`
}

// GetSessionInfo returns basic public session info by code.
func GetSessionInfo(app core.App, sessionHub *hub.Hub) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		code := e.Request.PathValue("code")
		if code == "" {
			return jsonErr(e, http.StatusBadRequest, "code required")
		}
		rec, err := getSessionByCode(app, code)
		if err != nil {
			return jsonErr(e, http.StatusInternalServerError, "failed to lookup session")
		}
		if rec == nil {
			return jsonErr(e, http.StatusNotFound, "session not found")
		}

		var expiresAtPtr *time.Time
		isActive := sessionHub.AgentConnected(rec.GetString("api_key_id"))
		if dt := rec.GetDateTime("expires_at"); !dt.IsZero() {
			t := dt.Time()
			expiresAtPtr = &t
			if t.Before(time.Now()) {
				isActive = false
			}
		}

		return e.JSON(http.StatusOK, SessionInfoResponse{
			Code:      rec.GetString("code"),
			ExpiresAt: expiresAtPtr,
			IsActive:  isActive,
		})
	}
}
