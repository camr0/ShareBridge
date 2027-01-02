package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/core"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/hub"
	"sharebridge/server/internal/relay"
)

var defaultBrowserAuthTimeout = 2 * time.Minute

type browserMsg struct {
	Type       string          `json:"type"`
	Code       string          `json:"code,omitempty"`
	Password   string          `json:"password,omitempty"`
	SDP        string          `json:"sdp,omitempty"`
	Candidate  json.RawMessage `json:"candidate,omitempty"`
	AgentProof string          `json:"agent_proof,omitempty"`
	HMAC       string          `json:"hmac,omitempty"`
	Token      string          `json:"token,omitempty"`
}

func BrowserWS(app core.App, sessionHub *hub.Hub, cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionCode := r.URL.Query().Get("session")
		sessionRecord, err := getSessionByCode(app, sessionCode)
		if err != nil {
			log.Printf("browser_ws: db error looking up session: %v", err)
			http.Error(w, `{"error":"database error"}`, http.StatusInternalServerError)
			return
		}
		if sessionRecord == nil {
			http.Error(w, `{"error":"session not found or expired"}`, http.StatusNotFound)
			return
		}
		if sessionExpired(sessionRecord) {
			http.Error(w, `{"error":"session not found or expired"}`, http.StatusNotFound)
			return
		}

		browserConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			log.Printf("browser_ws accept: %v", err)
			return
		}
		defer browserConn.CloseNow()

		ctx := context.Background()
		apiKeyID := sessionRecord.GetString("api_key_id")
		connID := generateConnID()
		if err := sessionHub.PairSession(sessionCode, connID, apiKeyID, browserConn); err != nil {
			closeWSError(ctx, sessionHub, browserConn, websocket.StatusNormalClosure, "agent not connected", "agent not connected")
			return
		}
		defer sessionHub.UnpairSession(sessionCode, browserConn)
		defer sessionHub.ReleaseBrowserConn(connID, browserConn)

		authDone := make(chan struct{})
		defer close(authDone)
		if authTimeout := defaultBrowserAuthTimeout; authTimeout > 0 {
			authTimer := time.AfterFunc(authTimeout, func() {
				select {
				case <-authDone:
					return
				default:
				}
				if !sessionHub.IsBrowserAuthenticated(connID) {
					closeWSError(ctx, sessionHub, browserConn, websocket.StatusPolicyViolation, "authentication timeout", "authentication timeout")
				}
			})
			defer authTimer.Stop()
		}

		log.Printf("browser connected to session %s (conn %s)", sessionCode, connID)

		accountRecord, err := lookupAccountForAPIKey(app, apiKeyID)
		if err != nil {
			log.Printf("browser_ws: %v", err)
			closeWSError(ctx, sessionHub, browserConn, websocket.StatusInternalError, "internal error", "internal error")
			return
		}
		accountID := accountRecord.Id
		accountRecord, err = relay.EnsureCurrentQuotaPeriod(app, accountID, time.Now().UTC())
		if err != nil {
			log.Printf("browser_ws: quota rollover failed for account %s: %v", accountID, err)
			closeWSError(ctx, sessionHub, browserConn, websocket.StatusInternalError, "internal error", "internal error")
			return
		}

		quotaExceeded, periodEnd := checkRelayQuota(accountRecord)
		relayOnly := sessionRecord.GetBool("relay_only")
		if relayOnly && quotaExceeded {
			log.Printf("browser_ws: relay_only session %s with quota exceeded, rejecting", sessionCode)
			closeWSError(ctx, sessionHub, browserConn, websocket.StatusNormalClosure,
				"file host's relay quota exceeded - this share requires secure relay which is unavailable",
				"relay quota exceeded")
			return
		}

		allowAuth := func(isCredentialSubmit bool) bool {
			if sessionHub.AllowShareAuthAttempt(apiKeyID, sessionCode, isCredentialSubmit, time.Now()) {
				return true
			}
			closeWSError(ctx, sessionHub, browserConn, websocket.StatusPolicyViolation, "Too many connection attempts. Try again shortly.", "connection limit")
			return false
		}
		immichPasswordRequired := sessionRecord.GetString("share_type") == "immich" && sessionRecord.GetBool("is_password_protected")
		iceMsg := map[string]any{
			"type":            "ice_config",
			"ice_servers":     buildICEConfig(cfg.STUNURL),
			"relay_only":      relayOnly,
			"immich_password": immichPasswordRequired,
		}
		if quotaExceeded {
			iceMsg["relay_quota_exceeded"] = true
			iceMsg["quota_period_end"] = periodEnd.Format(time.RFC3339)
		}
		sessionHub.SendDirect(ctx, browserConn, iceMsg)
		if relayOnly {
			if !allowAuth(false) {
				return
			}
			if err := sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "knock", "conn_id": connID, "code": sessionCode}); err != nil {
				log.Printf("browser_ws: initial relay-only knock send failed for session %s conn %s: %v", sessionCode, connID, err)
			}
		}

		// Empty means not verified, so a failed check clears the email too.
		accountEmail := ""
		for {
			_, data, err := browserConn.Read(ctx)
			if err != nil {
				log.Printf("browser disconnected from session %s (conn %s): %v", sessionCode, connID, err)
				return
			}

			var msg browserMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}

			if sessionExpired(sessionRecord) {
				closeWSError(ctx, sessionHub, browserConn, websocket.StatusNormalClosure, "This link has expired. Ask the sender for a new link.", "share expired")
				return
			}
			switch msg.Type {
			case "knock", "password_submit", "join", "account":
				isCredentialSubmit := msg.Type == "join" || msg.Type == "password_submit"
				if !allowAuth(isCredentialSubmit) {
					return
				}
			}
			if msg.Type == "account" {
				var reply map[string]string
				accountEmail, reply = checkAccount(app, msg.Token)
				sessionHub.SendDirect(ctx, browserConn, reply)
				continue
			}
			switch msg.Type {
			case "knock":
				sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "knock", "conn_id": connID, "code": sessionCode})
			case "password_submit":
				if !immichPasswordRequired {
					sessionHub.SendDirect(ctx, browserConn, map[string]string{"type": "auth_fail", "message": "password auth not required"})
					continue
				}
				if msg.Code != sessionCode {
					sessionHub.SendDirect(ctx, browserConn, map[string]string{"type": "auth_fail", "message": "session code mismatch"})
					continue
				}
				sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "password_submit", "conn_id": connID, "code": sessionCode, "password": msg.Password, "agent_proof": msg.AgentProof, "account_verified": accountEmail != "", "account_email": accountEmail})
			case "join":
				sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "join", "conn_id": connID, "code": sessionCode, "hmac": msg.HMAC, "agent_proof": msg.AgentProof, "account_verified": accountEmail != "", "account_email": accountEmail})
			case "answer":
				sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "answer", "session_id": sessionCode, "peer_id": connID, "sdp": msg.SDP})
			case "ice_candidate":
				sessionHub.SendToAgent(ctx, apiKeyID, map[string]any{"type": "ice_candidate", "session_id": sessionCode, "peer_id": connID, "candidate": msg.Candidate})
			}
		}
	}
}

// checkAccount returns the verified email that token belongs to, or "" if there
// is none, plus the reply for the browser.
func checkAccount(app core.App, token string) (string, map[string]string) {
	user, err := app.FindAuthRecordByToken(token, core.TokenTypeAuth)
	if err != nil || user.Collection().Name != "users" {
		return "", map[string]string{"type": "account_rejected", "reason": "sign_in"}
	}
	if user.Email() == "" || !user.Verified() {
		return "", map[string]string{"type": "account_rejected", "reason": "unverified", "email": user.Email()}
	}
	return user.Email(), map[string]string{"type": "account_ok", "email": user.Email()}
}

func lookupAccountForAPIKey(app core.App, apiKeyID string) (*core.Record, error) {
	apiKeyRecord, err := app.FindRecordById("api_keys", apiKeyID)
	if err != nil {
		return nil, fmt.Errorf("error looking up api_key %s: %w", apiKeyID, err)
	}
	accountID := apiKeyRecord.GetString("account_id")
	if accountID == "" {
		return nil, fmt.Errorf("api_key %s has empty account_id", apiKeyID)
	}
	accountRecord, err := app.FindRecordById("users", accountID)
	if err != nil {
		return nil, fmt.Errorf("error looking up account %s: %w", accountID, err)
	}
	return accountRecord, nil
}

// checkRelayQuota reports whether usage >= limit and returns the quota period end.
func checkRelayQuota(accountRecord *core.Record) (bool, time.Time) {
	return accountRecord.GetFloat("current_period_usage_gb") >= accountRecord.GetFloat("relay_quota_gb"),
		accountRecord.GetDateTime("quota_period_end").Time()
}

func generateConnID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
