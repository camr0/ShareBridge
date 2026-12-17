package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/signaling"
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
