package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/peer"
	"sharebridge/gateway/internal/signaling"
)

func TestEveryShareTypeOffersDirectOnlyAfterAccess(t *testing.T) {
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte("abc"))
	for name, tc := range map[string]struct {
		session     *Session
		good, wrong signaling.Message
	}{
		"album": {
			session: &Session{ShareType: "immich"},
			good:    signaling.Message{Type: "join", AccountVerified: true},
			wrong:   signaling.Message{Type: "join"},
		},
		"protected album": {
			session: &Session{ShareType: "immich", IsPasswordProtected: true, immichClient: &fakeImmichAuth{ok: true}},
			good:    signaling.Message{Type: "password_submit", AccountVerified: true, Password: "secret"},
			wrong:   signaling.Message{Type: "join", AccountVerified: true},
		},
		"protected file": {
			session: &Session{ShareType: "nextcloud", Password: "secret"},
			good:    signaling.Message{Type: "join", AccountVerified: true, HMAC: hex.EncodeToString(mac.Sum(nil))},
			wrong:   signaling.Message{Type: "password_submit", AccountVerified: true, Password: "secret"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, sig := newTestDaemon(t)
			d.config.RequireAccount = true
			tc.session.Code, tc.session.peers = "share", map[string]*peer.Peer{}
			d.sessions["share"] = tc.session
			t.Cleanup(func() { d.closeSessionResources(tc.session) })
			submit := func(msg signaling.Message) {
				msg.ConnID, msg.Code = "guest", "share"
				d.nonces["guest"] = nonceEntry{code: "share", nonce: "abc", expiresAt: time.Now().Add(time.Minute)}
				d.authorize(msg)
			}

			submit(tc.wrong)
			require.False(t, sig.sentContains(`"type":"auth_ok"`))
			require.False(t, sig.sentContains(`"type":"offer"`))
			submit(tc.good)
			require.True(t, sig.sentContains(`"type":"auth_ok"`))
			require.True(t, sig.hasSentMessage("offer", map[string]any{"peer_id": "guest"}))
		})
	}
}

func TestRelayRequiresFreshAdmission(t *testing.T) {
	for _, tc := range []struct {
		name           string
		expiry         time.Time
		attempts, want int
	}{
		{"missing", time.Time{}, 1, 0},
		{"expired", time.Now().Add(-time.Minute), 1, 0},
		{"replayed", time.Now().Add(time.Minute), 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestDaemon(t)
			session := &Session{Code: "share"}
			d.sessions[session.Code] = session
			if !tc.expiry.IsZero() {
				session.relayAdmissions = map[string]time.Time{"guest": tc.expiry}
			}
			calls := 0
			d.newRelayChannel = func(relayChannelConfig) (relayTransferChannel, error) {
				calls++
				return &mockRelayChannel{}, nil
			}
			for range tc.attempts {
				d.handleRelayPrepare(signaling.Message{Code: session.Code, ConnID: "guest", SID: "sid"})
			}
			require.Equal(t, tc.want, calls)
		})
	}
}

func TestRequireAccountEnabledDuringImmichCheck(t *testing.T) {
	d, _ := newTestDaemon(t)
	auth := &fakeImmichAuth{ok: true, onValidate: func() {
		cfg := *d.GetConfig()
		cfg.RequireAccount = true
		require.NoError(t, d.SaveConfig(&cfg))
	}}
	session := &Session{Code: "share", ShareType: "immich", IsPasswordProtected: true, immichClient: auth}
	d.nonces["guest"] = nonceEntry{code: session.Code, nonce: "abc", expiresAt: time.Now().Add(time.Minute)}
	require.False(t, d.admits(session, signaling.Message{Code: session.Code, ConnID: "guest", Password: "secret"}))
	require.Equal(t, "secret", auth.gotPassword)
}

func TestExpiredShareGrantsNoAccess(t *testing.T) {
	d, sig := newTestDaemon(t)
	session := &Session{Code: "share", ShareType: "nextcloud", ExpiresAt: time.Now().Add(-time.Second), peers: map[string]*peer.Peer{}}
	d.sessions[session.Code] = session
	d.nonces["guest"] = nonceEntry{code: session.Code, nonce: "abc", expiresAt: time.Now().Add(time.Minute)}

	d.authorize(signaling.Message{Type: "join", ConnID: "guest", Code: session.Code})
	require.False(t, sig.sentContains(`"type":"auth_ok"`))
	require.False(t, sig.sentContains(`"type":"offer"`))

	session.relayAdmissions = map[string]time.Time{"guest": time.Now().Add(time.Minute)}
	require.False(t, session.takeRelayAdmission("guest"))
}

func TestShareExpiringDuringImmichCheckIsRefused(t *testing.T) {
	d, _ := newTestDaemon(t)
	session := &Session{Code: "share", ShareType: "immich", IsPasswordProtected: true, ExpiresAt: time.Now().Add(time.Hour)}
	session.immichClient = &fakeImmichAuth{ok: true, onValidate: func() { session.ExpiresAt = time.Now().Add(-time.Second) }}
	d.sessions[session.Code] = session
	d.nonces["guest"] = nonceEntry{code: session.Code, nonce: "abc", expiresAt: time.Now().Add(time.Minute)}

	require.False(t, d.admits(session, signaling.Message{Code: session.Code, ConnID: "guest", Password: "secret"}))
	require.False(t, d.withActiveSession(session, func() bool { return true }))
}
