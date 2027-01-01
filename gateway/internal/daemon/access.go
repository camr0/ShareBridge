package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"maps"
	"time"

	"sharebridge/gateway/internal/shareauth"
	"sharebridge/gateway/internal/signaling"
)

// authorize is the only way for a recipient to open one of the daemon's shares. Share types differ
// in how they check a password, never in which connections they allow.
func (d *Daemon) authorize(msg signaling.Message) {
	session := d.GetSession(msg.Code)
	if session == nil || !d.admits(session, msg) {
		log.Printf("access denied: session %s conn %s", msg.Code, msg.ConnID)
		failure := "auth_failed"
		if msg.Type == "password_submit" {
			failure = "auth_fail"
		}
		d.sendSignal(map[string]any{"type": failure, "conn_id": msg.ConnID, "code": msg.Code})
		return
	}

	session.allowRelay(msg.ConnID)
	d.rememberRecipient(msg.Code, msg.ConnID, msg.AccountEmail)
	d.sendSignal(map[string]any{"type": "auth_ok", "conn_id": msg.ConnID, "code": msg.Code})
	if session.Snapshot().RelayOnly {
		log.Printf("relay-only session %s conn %s — skipping direct WebRTC peer", msg.Code, msg.ConnID)
		return
	}
	// The offer reveals this host's IP address, so it must come after the checks.
	d.createPeer(msg.ConnID, session)
}

func (d *Daemon) admits(session *Session, msg signaling.Message) bool {
	cfg := d.GetConfig()
	nonce, valid := d.takeChallenge(msg.ConnID, msg.Code)
	if !valid || session.expired() || (cfg.RequireAccount && !msg.AccountVerified) ||
		!shareauth.Verify(cfg.SharePassword, nonce, msg.GatewayProof) ||
		!session.acceptsPassword(nonce, msg) {
		return false
	}
	// Settings change or the share expires while Immich checks the password.
	current := d.GetConfig()
	return !session.expired() && current.RequireAccount == cfg.RequireAccount && current.SharePassword == cfg.SharePassword
}

// Direct and its relay fallback share one auth_ok.
func (s *Session) allowRelay(connID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.relayAdmissions == nil {
		s.relayAdmissions = make(map[string]time.Time)
	}
	now := time.Now()
	maps.DeleteFunc(s.relayAdmissions, func(_ string, expiry time.Time) bool { return !now.Before(expiry) })
	s.relayAdmissions[connID] = now.Add(time.Minute)
}

func (s *Session) takeRelayAdmission(connID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry := s.relayAdmissions[connID]
	delete(s.relayAdmissions, connID)
	return time.Now().Before(expiry) && !s.expired()
}

// Cleanup runs once a minute, so access must check expiry itself.
func (s *Session) expired() bool {
	return !s.ExpiresAt.IsZero() && !s.ExpiresAt.After(time.Now())
}

func (s *Session) acceptsPassword(nonce string, msg signaling.Message) bool {
	if s.ShareType == "immich" {
		if !s.IsPasswordProtected {
			return true
		}
		// Only Immich can check its passwords, so this one arrives unhashed.
		if msg.Password == "" || s.immichClient == nil {
			return false
		}
		ok, err := s.immichClient.ValidatePassword(context.Background(), msg.Password)
		return ok && err == nil
	}
	if s.Password == "" {
		return true
	}
	received, err := hex.DecodeString(msg.HMAC)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.Password))
	mac.Write([]byte(nonce))
	return hmac.Equal(mac.Sum(nil), received)
}
