package handler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"math/big"
	"net/http"
	"regexp"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/hub"
	"sharebridge/server/internal/middleware"
	"sharebridge/server/internal/relay"
)

type agentMsg struct {
	Type                string          `json:"type"`
	AgentID             string          `json:"agent_id,omitempty"`
	Code                string          `json:"code,omitempty"`
	ShareURL            string          `json:"share_url,omitempty"`
	ExpiresAt           *time.Time      `json:"expires_at,omitempty"`
	SessionID           string          `json:"session_id,omitempty"`
	PeerID              string          `json:"peer_id,omitempty"`
	SDP                 string          `json:"sdp,omitempty"`
	Candidate           json.RawMessage `json:"candidate,omitempty"`
	ConnID              string          `json:"conn_id,omitempty"`
	Value               string          `json:"value,omitempty"`
	Password            string          `json:"password,omitempty"`
	AgentSalt           string          `json:"agent_salt,omitempty"`
	HasPassword         bool            `json:"has_password,omitempty"`
	AccountRequired     bool            `json:"account_required,omitempty"`
	RelayOnly           *bool           `json:"relay_only,omitempty"`
	RelayStaticPub      string          `json:"relay_static_pub,omitempty"`
	ShareType           string          `json:"share_type,omitempty"`
	IsPasswordProtected bool            `json:"is_password_protected,omitempty"`
}

var (
	externalCodeRegex      = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,128}$`)
	errCodeAlreadyInUse    = errors.New("code already in use")
	errSessionOwnedByOther = errors.New("session owned by different agent")
)

const invalidCodeFormatMsg = "invalid external code format (8-128 chars, alphanumeric + hyphen + underscore)"

// AgentWS handles WebSocket connections from agents (authenticated by APIKeyAuth).
// If reg is nil, relay functionality is disabled.
func AgentWS(app core.App, h *hub.Hub, reg *relay.Registry, cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiKeyID := middleware.GetAPIKeyID(r.Context())
		accountID := middleware.GetAccountID(r.Context())
		if apiKeyID == "" {
			http.Error(w, `{"error":"missing api_key"}`, http.StatusUnauthorized)
			return
		}

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			log.Printf("agent_ws accept: %v", err)
			return
		}
		defer conn.CloseNow()

		ctx := context.Background()
		var agentID string

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				if agentID != "" {
					log.Printf("agent disconnected: %s (agent_id: %s)", apiKeyID, agentID)
					h.UnregisterAgent(apiKeyID, conn)
				}
				return
			}

			var msg agentMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}

			// A replaced socket cannot reclaim enrollment or mutate another epoch.
			if agentID != "" && !h.IsCurrentAgent(apiKeyID, conn) {
				continue
			}

			if msg.Type == "hello" {
				if agentID == "" {
					handleHello(ctx, conn, h, apiKeyID, msg.AgentID, cfg)
					agentID = msg.AgentID
				}
				continue
			}

			if msg.Type == "session_expired" {
				log.Printf("session expired (max downloads): %s", msg.SessionID)
				continue
			}

			if agentID == "" {
				if msg.Type == "register_share" {
					sendWSError(ctx, h, conn, "hello required before register_share")
				}
				continue
			}

			switch msg.Type {
			case "register_share":
				handleRegisterShare(ctx, conn, h, app, apiKeyID, accountID, agentID, msg)
			case "unregister_share":
				handleUnregisterShare(ctx, conn, h, app, apiKeyID, msg.Code)
			case "offer": // Reveals the host's IP address, so only the admitted browser may get it.
				h.ForwardToBrowserByConnID(ctx, apiKeyID, conn, msg.PeerID, map[string]any{"type": "offer", "sdp": msg.SDP})
			case "ice_candidate":
				h.ForwardToBrowserByConnID(ctx, apiKeyID, conn, msg.PeerID, map[string]any{"type": "ice_candidate", "candidate": msg.Candidate})
			case "nonce":
				log.Printf("agent_ws: forwarding nonce to browser conn_id=%s has_password=%v", msg.ConnID, msg.HasPassword)
				h.ForwardToBrowserByConnID(ctx, apiKeyID, conn, msg.ConnID, map[string]any{
					"type": "nonce", "conn_id": msg.ConnID, "value": msg.Value, "has_password": msg.HasPassword, "agent_salt": msg.AgentSalt,
					"account_required": msg.AccountRequired,
				})
			case "auth_ok":
				handleAuthOK(ctx, conn, h, app, reg, cfg, apiKeyID, accountID, agentID, msg)
			case "auth_fail":
				handleAuthFailure(ctx, h, apiKeyID, conn, msg.ConnID, h.IncrementImmichAuthFailure(apiKeyID, conn, msg.ConnID), 5, "auth_fail", "Immich")
			case "auth_failed":
				handleAuthFailure(ctx, h, apiKeyID, conn, msg.ConnID, h.IncrementAuthFailure(apiKeyID, conn, msg.ConnID), 3, "auth_failed", "HMAC")
			}
		}
	}
}

func handleAuthFailure(ctx context.Context, h *hub.Hub, apiKeyID string, conn *websocket.Conn, connID string, failures, limit int, msgType, label string) {
	if failures == 0 {
		return
	}
	log.Printf("%s auth failed: conn %s failure %d/%d", label, connID, failures, limit)
	if failures >= limit {
		h.CloseBrowserConnWithError(ctx, apiKeyID, conn, connID, "too many incorrect password attempts")
		return
	}
	h.ForwardToBrowserByConnID(ctx, apiKeyID, conn, connID, map[string]any{
		"type":               msgType,
		"attempts_remaining": limit - failures,
	})
}

func handleAuthOK(ctx context.Context, conn *websocket.Conn, h *hub.Hub, app core.App, reg *relay.Registry, cfg *config.Config, apiKeyID, accountID, agentID string, msg agentMsg) {
	boundCode, owned := h.BrowserSessionForAgent(apiKeyID, conn, msg.ConnID)
	if !owned || boundCode != msg.Code {
		return
	}
	session, err := getSessionByCode(app, msg.Code)
	if err != nil {
		log.Printf("agent_ws: auth_ok session lookup failed for code %s: %v", msg.Code, err)
		return
	}
	if session != nil && sessionExpired(session) {
		h.CloseBrowserConnWithError(ctx, apiKeyID, conn, msg.ConnID, "This link has expired. Ask the sender for a new link.")
		return
	}
	if session == nil || session.GetString("api_key_id") != apiKeyID {
		log.Printf("agent_ws: auth_ok session not found for code %s", msg.Code)
		return
	}

	relayOnly := session.GetBool("relay_only")
	expectedStaticPub := session.GetString("relay_static_pub")

	var (
		relayAllowed bool
		browserJWT   string
	)
	if reg != nil && cfg.RelayJWTSecret != "" && expectedStaticPub != "" {
		now := time.Now().UTC()
		accountRecord, err := relay.EnsureCurrentQuotaPeriod(app, accountID, now)
		if err != nil {
			log.Printf("agent_ws: auth_ok account lookup failed for account %s: %v", accountID, err)
			return
		}
		limitBytes := int64(accountRecord.GetFloat("relay_quota_gb") * relay.GB)
		persistedBytes := int64(accountRecord.GetFloat("current_period_usage_gb") * relay.GB)
		periodEnd := accountRecord.GetDateTime("quota_period_end").Time()

		sid, jti := relay.NewSID(), relay.NewJTI()
		expiresAt := now.Add(relay.TokenLifetime)

		err = reg.TryCreatePendingSession(relay.PendingSession{
			SID:               sid,
			AccountID:         accountID,
			SessionCode:       msg.Code,
			AgentID:           agentID,
			RelayAllowed:      true,
			RelayOnly:         relayOnly,
			ExpectedStaticPub: expectedStaticPub,
			JTI:               jti,
			ExpiresAt:         expiresAt,
		}, limitBytes, persistedBytes, periodEnd, now)
		if errors.Is(err, relay.ErrQuotaExceeded) {
			relayAllowed = false
		} else if err != nil {
			log.Printf("agent_ws: failed to create pending relay session: %v", err)
			return
		} else {
			browserJWT, err = relay.SignBrowserPolicyJWT(cfg.RelayJWTSecret, relay.BrowserPolicyClaims{
				SID:               sid,
				SessionCode:       msg.Code,
				RelayAllowed:      true,
				RelayOnly:         relayOnly,
				ExpectedStaticPub: expectedStaticPub,
				RegisteredClaims:  jwt.RegisteredClaims{ID: jti},
			}, now)
			if err != nil {
				_, _, _ = reg.CloseSession(sid)
				log.Printf("agent_ws: failed to sign browser policy JWT: %v", err)
				return
			}

			agentJWT, err := relay.SignAgentRelayJWT(cfg.RelayJWTSecret, relay.AgentRelayClaims{SID: sid, AgentID: agentID}, now)
			if err != nil {
				_, _, _ = reg.CloseSession(sid)
				log.Printf("agent_ws: failed to sign agent relay JWT: %v", err)
				return
			}

			relayAllowed = true
			h.SendDirect(ctx, conn, map[string]any{
				"type":       "relay_prepare",
				"sid":        sid,
				"code":       msg.Code,
				"conn_id":    msg.ConnID,
				"expires_at": expiresAt.Format(time.RFC3339),
				"relay_jwt":  agentJWT,
			})
			log.Printf("agent_ws: relay session prepared: sid=%s code=%s agent_id=%s", sid, msg.Code, agentID)
		}
	}

	h.MarkBrowserAuthenticated(apiKeyID, conn, msg.ConnID)
	h.ForwardToBrowserByConnID(ctx, apiKeyID, conn, msg.ConnID, map[string]any{
		"type":          "relay_policy",
		"token":         browserJWT,
		"relay_allowed": relayAllowed,
		"relay_only":    relayOnly,
	})
}

func handleHello(ctx context.Context, conn *websocket.Conn, h *hub.Hub, apiKeyID, agentID string, cfg *config.Config) {
	if agentID == "" {
		sendWSError(ctx, h, conn, "agent_id required")
		return
	}
	h.RegisterAgent(apiKeyID, conn)
	log.Printf("agent hello received: api_key_id=%s agent_id=%s", apiKeyID, agentID)
	h.SendDirect(ctx, conn, map[string]any{
		"type":        "welcome",
		"ice_servers": buildICEConfig(cfg.STUNURL),
	})
}

func handleRegisterShare(ctx context.Context, conn *websocket.Conn, h *hub.Hub, app core.App, apiKeyID, accountID, agentID string, msg agentMsg) {
	var (
		code        = msg.Code
		session     *core.Record
		reconnected bool
		err         error
	)

	if code == "" {
		for range 5 {
			code, err = generateRandomCode()
			if err != nil {
				log.Printf("failed to generate random code: %v", err)
				sendWSError(ctx, h, conn, "failed to generate code")
				return
			}
			session, err = createSession(app, code, apiKeyID, agentID, msg.ExpiresAt, msg.RelayOnly, msg.RelayStaticPub, "", false)
			if err == nil {
				break
			}
		}
		if session == nil {
			sendWSError(ctx, h, conn, "code collision, try again")
			return
		}
	} else {
		if !externalCodeRegex.MatchString(code) {
			sendWSError(ctx, h, conn, invalidCodeFormatMsg)
			return
		}
		session, reconnected, err = claimSessionCode(app, code, apiKeyID, accountID, agentID, msg.ExpiresAt, msg.RelayOnly, msg.RelayStaticPub, msg.ShareType, msg.IsPasswordProtected)
		if err != nil {
			switch {
			case errors.Is(err, errCodeAlreadyInUse), errors.Is(err, errSessionOwnedByOther):
				sendWSError(ctx, h, conn, err.Error())
			default:
				log.Printf("db error checking code availability: %v", err)
				sendWSError(ctx, h, conn, "database error")
			}
			return
		}
		if session == nil {
			sendWSError(ctx, h, conn, "failed to retrieve session")
			return
		}
	}

	h.RegisterCode(code, apiKeyID)
	response := map[string]any{"type": "share_registered", "code": code, "reconnected": reconnected}
	if expiresAt := session.GetDateTime("expires_at"); !expiresAt.IsZero() {
		response["expires_at"] = expiresAt.Time().Format(time.RFC3339)
	}
	h.SendDirect(ctx, conn, response)
	log.Printf("share registered: code=%s api_key_id=%s agent_id=%s reconnected=%v", code, apiKeyID, agentID, reconnected)
}

func handleUnregisterShare(ctx context.Context, conn *websocket.Conn, h *hub.Hub, app core.App, apiKeyID, code string) {
	if code == "" {
		sendWSError(ctx, h, conn, "code required")
		return
	}
	if !externalCodeRegex.MatchString(code) {
		sendWSError(ctx, h, conn, invalidCodeFormatMsg)
		return
	}
	session, err := getSessionByCode(app, code)
	if err != nil {
		sendWSError(ctx, h, conn, "database error")
		return
	}
	if session == nil {
		h.SendDirect(ctx, conn, map[string]string{"type": "share_unregistered", "code": code})
		return
	}
	if session.GetString("api_key_id") != apiKeyID {
		sendWSError(ctx, h, conn, "session not owned by this api key")
		return
	}
	if err := app.Delete(session); err != nil {
		sendWSError(ctx, h, conn, "database error")
		return
	}
	h.UnregisterCode(ctx, code, apiKeyID, "share has been removed")
	h.SendDirect(ctx, conn, map[string]string{"type": "share_unregistered", "code": code})
}

func createSession(app core.App, code, apiKeyID, agentID string, expiresAt *time.Time, relayOnly *bool, relayStaticPub, shareType string, isPasswordProtected bool) (*core.Record, error) {
	col, err := app.FindCollectionByNameOrId("sessions")
	if err != nil {
		return nil, err
	}
	record := core.NewRecord(col)
	record.Set("code", code)
	record.Set("relay_only", false)
	applySessionFields(record, apiKeyID, agentID, expiresAt, relayOnly, relayStaticPub, shareType, isPasswordProtected)
	if err := app.Save(record); err != nil {
		return nil, err
	}
	return record, nil
}

func applySessionFields(record *core.Record, apiKeyID, agentID string, expiresAt *time.Time, relayOnly *bool, relayStaticPub, shareType string, isPasswordProtected bool) {
	record.Set("api_key_id", apiKeyID)
	record.Set("agent_id", agentID)
	if relayOnly != nil {
		record.Set("relay_only", *relayOnly)
	}
	record.Set("relay_static_pub", relayStaticPub)
	record.Set("share_type", shareType)
	record.Set("is_password_protected", isPasswordProtected)
	if expiresAt != nil {
		dt, _ := types.ParseDateTime(*expiresAt)
		record.Set("expires_at", dt)
	} else if shareType == "immich" {
		record.Set("expires_at", types.DateTime{})
	}
}

func claimSessionCode(app core.App, code, apiKeyID, accountID, agentID string, expiresAt *time.Time, relayOnly *bool, relayStaticPub, shareType string, isPasswordProtected bool) (*core.Record, bool, error) {
	var (
		claimed     *core.Record
		reconnected bool
	)

	err := app.RunInTransaction(func(txApp core.App) error {
		var existing struct {
			SessionID string `db:"session_id"`
			AccountID string `db:"account_id"`
			AgentID   string `db:"agent_id"`
		}
		err := txApp.DB().
			NewQuery(`SELECT s.id AS session_id, ak.account_id, s.agent_id
				FROM sessions s
				JOIN api_keys ak ON ak.id = s.api_key_id
				WHERE s.code = {:code}
				LIMIT 1`).
			Bind(dbx.Params{"code": code}).
			One(&existing)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			claimed, err = createSession(txApp, code, apiKeyID, agentID, expiresAt, relayOnly, relayStaticPub, shareType, isPasswordProtected)
			return err
		}

		if existing.AccountID != accountID {
			return errCodeAlreadyInUse
		}
		if existing.AgentID != "" && existing.AgentID != agentID {
			return errSessionOwnedByOther
		}

		record, err := txApp.FindRecordById("sessions", existing.SessionID)
		if err != nil {
			return err
		}
		applySessionFields(record, apiKeyID, agentID, expiresAt, relayOnly, relayStaticPub, shareType, isPasswordProtected)
		if err := txApp.Save(record); err != nil {
			return err
		}
		claimed, reconnected = record, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return claimed, reconnected, nil
}

func generateRandomCode() (string, error) {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	result := make([]byte, 8)
	maxIdx := big.NewInt(int64(len(charset)))
	for i := range result {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		result[i] = charset[n.Int64()]
	}
	return string(result), nil
}
