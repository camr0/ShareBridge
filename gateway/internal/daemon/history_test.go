package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/history"
	"sharebridge/gateway/internal/immich"
	"sharebridge/gateway/internal/signaling"
	"sharebridge/gateway/internal/traffic"
	"sharebridge/gateway/internal/transfer"
)

func TestViewAndRecipientFollowFallback(t *testing.T) {
	const code = "TESTALBUM1"
	d, _, _ := newImmichSyncTest(t, immich.SharedLink{Key: code, Type: "ALBUM"})
	s := d.GetSession(code)
	d.config.RequireAccount = true
	d.nonces["one"] = nonceEntry{nonce: "abc", code: code, expiresAt: time.Now().Add(time.Minute)}
	d.authorize(signaling.Message{Type: "join", ConnID: "one", Code: code, AccountVerified: true, AccountEmail: "a@example.test"})
	d.openShare(s, "one", traffic.Direct)
	report := d.openShare(s, "one", traffic.Relay)
	now := time.Now()
	report(transfer.Download{Start: now, End: now, ItemName: "a.jpg", Result: "sent"})
	d.openShare(s, "two", traffic.Direct)
	d.openShare(s, "", traffic.Relay)
	got := d.History().Recent(code, "", 0)
	require.Len(t, got, 4)
	require.Empty(t, got[0].Recipient)
	require.Empty(t, got[1].Recipient)
	require.Equal(t, "a@example.test", got[2].Recipient)
	require.Equal(t, "relay", got[2].Route)
	require.Equal(t, "download", got[2].Kind)
	require.Equal(t, "a@example.test", got[3].Recipient)
	require.Equal(t, "direct", got[3].Route)
	require.NoError(t, d.History().Clear())
	require.Equal(t, 3, s.Snapshot().Views)
	require.Equal(t, 3, d.store.GetSession(code).Views)
}

func TestPasswordRecipient(t *testing.T) {
	for _, tc := range []struct {
		verified, accepted bool
		want               string
	}{
		{true, true, "a@example.test"}, {true, false, ""}, {false, true, ""},
	} {
		d, _ := newTestDaemon(t)
		d.config.RequireAccount = tc.verified
		d.sessions["album"] = &Session{Code: "album", ShareType: "immich", IsPasswordProtected: true, immichClient: &fakeImmichAuth{ok: tc.accepted}}
		d.nonces["conn"] = nonceEntry{nonce: "abc", code: "album", expiresAt: time.Now().Add(time.Minute)}
		d.authorize(signaling.Message{Type: "password_submit", ConnID: "conn", Code: "album", Password: "password", AccountVerified: true, AccountEmail: "a@example.test"})
		require.Equal(t, tc.want, d.visitors.lookup("album", "conn").email)
	}
}

func TestSavedHistoryLimitsApplyImmediately(t *testing.T) {
	d, _ := newTestDaemon(t)
	for range 3 {
		d.history.Record(history.Entry{Kind: "view", End: time.Now()})
	}
	cfg := *d.GetConfig()
	cfg.HistoryEntries, cfg.HistoryDays = 1, 7
	require.NoError(t, d.SaveConfig(&cfg))
	require.Len(t, d.History().Recent("", "", 0), 1)
}
