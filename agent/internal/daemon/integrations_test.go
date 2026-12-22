package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/immich"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/store"
)

func TestWebDAVPauseAcrossRestart(t *testing.T) {
	for _, id := range []string{"nextcloud", "opencloud"} {
		t.Run(id, func(t *testing.T) {
			d, sig := newTestDaemon(t)
			host := id + ".example.com"
			entry := store.SessionEntry{
				Code: "sample", ShareType: id, ShareURL: "https://" + host + "/s/album",
				Password: "saved", FileID: "file", RelayOnly: true, Views: 5,
				Downloads: 2, MaxDownloads: 10, CreatedAt: time.Now().Add(-time.Hour),
			}
			require.NoError(t, d.store.SaveSession(entry))
			save := func(enabled bool) {
				cfg := *d.GetConfig()
				if id == "nextcloud" {
					cfg.NCAllowedHost = host
					cfg.NextcloudEnabled = &enabled
				} else {
					cfg.AllowedHost = host
					cfg.OpenCloudEnabled = &enabled
				}
				require.NoError(t, d.SaveConfig(&cfg))
			}
			save(true)
			session := d.GetSession(entry.Code)
			require.NotNil(t, session)
			session.modeUnsettled = true
			closed := false
			session.relayChannels["test"] = &mockRelayChannel{closeFn: func() error { closed = true; return nil }}
			sig.unregisterErr = errors.New("offline")
			save(false)
			require.True(t, closed)
			require.Empty(t, d.ListSessions())
			require.Equal(t, entry, *d.store.GetSession(entry.Code))
			sig.unregisterErr = nil
			d.settleModes(t.Context())
			d.loadSessionsFromStore(t.Context())
			require.Empty(t, d.ListSessions())
			require.Empty(t, d.pendingRemoval)
			sig.registerShare = func(context.Context, string, string, bool, string) (string, bool, error) {
				return "", false, errors.New("offline")
			}
			save(true)
			require.Nil(t, d.GetSession(entry.Code))
			sig.registerShare = nil
			d.settleModes(t.Context())
			require.Equal(t, entry, d.GetSession(entry.Code).Snapshot())
		})
	}
}

func TestStaleImmichPollCannotChangeResumedShares(t *testing.T) {
	link := immich.SharedLink{Key: "sample", Type: "ALBUM"}
	d, _, _ := newImmichSyncTest(t, link)
	original := d.GetSession(link.Key).Snapshot()
	started, release := make(chan struct{}), make(chan struct{})
	d.newImmichPoller = func() (immichPoller, error) {
		close(started)
		<-release
		return &fakeImmichPoller{shares: []immich.SharedLink{{Key: "stale", Type: "ALBUM"}}}, nil
	}
	done := make(chan error, 1)
	go func() { done <- d.syncImmichShares(t.Context()) }()
	<-started
	for _, enabled := range []bool{false, true} {
		cfg := *d.GetConfig()
		cfg.ImmichEnabled = &enabled
		require.NoError(t, d.SaveConfig(&cfg))
		require.Empty(t, d.ListSessions())
		require.Equal(t, original, *d.store.GetSession(link.Key))
	}
	d.newImmichPoller = func() (immichPoller, error) { return &fakeImmichPoller{shares: []immich.SharedLink{link}}, nil }
	require.NoError(t, d.syncImmichShares(t.Context()))
	close(release)
	require.NoError(t, <-done)
	require.Nil(t, d.GetSession("stale"))
	require.Equal(t, original, d.GetSession(link.Key).Snapshot())
}

func TestLiveImmichSettingsCancelPollAndUseNewCredentials(t *testing.T) {
	d, _ := newTestDaemon(t)
	started, cancelled := make(chan struct{}), make(chan struct{})
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "new" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`[{"key":"newalbum","type":"ALBUM"}]`))
	}))
	defer second.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go d.runImmichPoller(ctx)
	cfg := *d.GetConfig()
	cfg.ImmichURL, cfg.ImmichAPIKey = first.URL, "old"
	require.NoError(t, d.SaveConfig(&cfg))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("poll did not start")
	}
	next := cfg
	next.ImmichURL, next.ImmichAPIKey = second.URL, "new"
	require.NoError(t, d.SaveConfig(&next))
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("old poll still running")
	}
	require.Eventually(t, func() bool { return d.GetSession("newalbum") != nil }, 3*time.Second, time.Millisecond)
}

func TestPauseWaitsForInFlightRegistration(t *testing.T) {
	d, sig, poller := newImmichSyncTest(t)
	poller.shares = []immich.SharedLink{{Key: "album", Type: "ALBUM"}}
	started, release := make(chan struct{}), make(chan struct{})
	sig.registerShare = func(_ context.Context, _, code string, _ bool, _ string) (string, bool, error) {
		close(started)
		<-release
		return code, false, nil
	}
	synced, paused := make(chan error, 1), make(chan error, 1)
	go func() { synced <- d.syncImmichShares(t.Context()) }()
	<-started
	cfg := *d.GetConfig()
	cfg.ImmichEnabled = new(bool)
	go func() { paused <- d.SaveConfig(&cfg) }()
	close(release)
	require.NoError(t, <-synced)
	require.NoError(t, <-paused)
	require.True(t, sig.unregisteredCode("album"))
	require.NoError(t, d.syncImmichShares(t.Context()))
	require.Nil(t, d.GetSession("album"))
	require.NotNil(t, d.store.GetSession("album"))
}

func TestStalledRecipientDoesNotBlockClosing(t *testing.T) {
	d, _ := newTestDaemon(t)
	closed := make(chan struct{})
	stalled := &mockRelayChannel{
		endpointHits: make(map[multilane.Lane]int),
		endpoints: map[multilane.Lane]*mockRelayEndpoint{multilane.LaneControl: {sendTextFn: func(string) error {
			<-closed
			return errors.New("closed")
		}}},
		closeFn: sync.OnceValue(func() error { close(closed); return nil }),
	}
	session := &Session{relayChannels: map[string]relayTransferChannel{"stalled": stalled}}
	done := make(chan struct{})
	go func() { d.closeSessionResourcesWithError(session, "Sharing is paused"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * notifyTimeout):
		t.Fatal("closing waited for a stalled recipient")
	}
}

func TestSaveConfigTogglesWebTransportServer(t *testing.T) {
	d, _ := newTestDaemon(t)
	t.Cleanup(d.stopWebTransport)

	t.Setenv("SB_ICE_INCLUDE_LOOPBACK", "1")
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()

	d.startWebTransport()
	d.mu.RLock()
	initial := d.wtServer
	d.mu.RUnlock()
	if initial == nil {
		t.Skip("direct WebTransport UDP listener unavailable")
	}

	disabled := false
	cfg := *d.GetConfig()
	cfg.DirectWebTransport = &disabled
	require.NoError(t, d.SaveConfig(&cfg))
	d.mu.RLock()
	afterOff := d.wtServer
	d.mu.RUnlock()
	require.Nil(t, afterOff)

	enabled := true
	next := cfg
	next.DirectWebTransport = &enabled
	require.NoError(t, d.SaveConfig(&next))
	d.mu.RLock()
	afterOn := d.wtServer
	d.mu.RUnlock()
	require.NotNil(t, afterOn)
	require.NotSame(t, initial, afterOn)
}
