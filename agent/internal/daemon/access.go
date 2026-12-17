package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log"

	"sharebridge/agent/internal/shareauth"
	"sharebridge/agent/internal/signaling"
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

	d.rememberRecipient(msg.Code, msg.ConnID, msg.AccountEmail)
	d.sendSignal(map[string]any{"type": "auth_ok", "conn_id": msg.ConnID, "code": msg.Code})
	if session.Snapshot().RelayOnly {
		log.Printf("relay-only session %s conn %s — skipping direct WebRTC peer", msg.Code, msg.ConnID)
		return
	}
	// The offer reveals this host's IP address, so it must come after the checks.
	d.createPeer(msg.ConnID, msg.Code)
}

func (d *Daemon) admits(session *Session, msg signaling.Message) bool {
	cfg := d.GetConfig()
	nonce, valid := d.takeChallenge(msg.ConnID, msg.Code)
	return valid &&
		(!cfg.RequireAccount || msg.AccountVerified) &&
		shareauth.Verify(cfg.SharePassword, nonce, msg.AgentProof) &&
		session.acceptsPassword(nonce, msg) &&
		// Asking Immich takes time, and the owner may have changed the password meanwhile.
		d.GetConfig().SharePassword == cfg.SharePassword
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
