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
	"sharebridge/gateway/internal/immich"
	"sharebridge/gateway/internal/multilane"
)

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
