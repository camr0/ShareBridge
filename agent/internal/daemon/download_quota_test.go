package daemon

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/immich"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/traffic"
	"sharebridge/agent/internal/transfer"
)

type quotaTestEndpoint struct {
	mu           sync.Mutex
	onMessage    func([]byte)
	textMessages []string
}

func (e *quotaTestEndpoint) SendText(text string) error {
	e.mu.Lock()
	e.textMessages = append(e.textMessages, text)
	e.mu.Unlock()
	return nil
}

func (e *quotaTestEndpoint) SendBinary([]byte) error                              { return nil }
func (e *quotaTestEndpoint) SendBinaryClass(multilane.TrafficClass, []byte) error { return nil }
func (e *quotaTestEndpoint) BufferedAmount() uint64                               { return 0 }
func (e *quotaTestEndpoint) Close() error                                         { return nil }

func (e *quotaTestEndpoint) SetOnMessage(handler func([]byte)) {
	e.mu.Lock()
	e.onMessage = handler
	e.mu.Unlock()
}

func (e *quotaTestEndpoint) deliver(data []byte) {
	e.mu.Lock()
	handler := e.onMessage
	e.mu.Unlock()
	if handler != nil {
		handler(data)
	}
}

func (e *quotaTestEndpoint) hasText(substr string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, msg := range e.textMessages {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

type quotaTestChannelSet struct {
	control *quotaTestEndpoint
	media   *quotaTestEndpoint
	bulk    *quotaTestEndpoint
	onClose func()
}

func newQuotaTestChannelSet() *quotaTestChannelSet {
	return &quotaTestChannelSet{
		control: &quotaTestEndpoint{},
		media:   &quotaTestEndpoint{},
		bulk:    &quotaTestEndpoint{},
	}
}

func (c *quotaTestChannelSet) Endpoint(lane multilane.Lane) multilane.Endpoint {
	switch lane {
	case multilane.LaneControl:
		return c.control
	case multilane.LaneMedia:
		return c.media
	case multilane.LaneBulk:
		return c.bulk
	default:
		return nil
	}
}

func (c *quotaTestChannelSet) SetOnOpen(func()) {}
func (c *quotaTestChannelSet) SetOnClose(fn func()) {
	c.onClose = fn
}
func (c *quotaTestChannelSet) AddOnClose(fn func()) {
	c.onClose = fn
}
func (c *quotaTestChannelSet) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

type mockQuotaGalleryClient struct {
	started  chan struct{}
	release  chan struct{}
	attempts atomic.Int32
	failFunc func(attempt int32) error
}

func (m *mockQuotaGalleryClient) ValidatePassword(context.Context, string) (bool, error) {
	return true, nil
}
func (m *mockQuotaGalleryClient) ListGallery(context.Context) (transfer.Gallery, error) {
	return transfer.Gallery{AlbumName: "QuotaTest"}, nil
}
func (m *mockQuotaGalleryClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (m *mockQuotaGalleryClient) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "photo.jpg", 5, "image/jpeg", nil
}
func (m *mockQuotaGalleryClient) GetAsset(_ context.Context, _, _ string, w io.Writer) (int64, error) {
	attempt := m.attempts.Add(1)
	select {
	case m.started <- struct{}{}:
	default:
	}
	if m.release != nil {
		<-m.release
	}
	if m.failFunc != nil {
		if err := m.failFunc(attempt); err != nil {
			return 0, err
		}
	}
	n, err := w.Write([]byte("hello"))
	return int64(n), err
}
func (m *mockQuotaGalleryClient) GetAssetRange(context.Context, string, string, int64, io.Writer) (int64, error) {
	return 0, nil
}
func (m *mockQuotaGalleryClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 0, nil
}

func newQuotaTestDaemon(t *testing.T, client *mockQuotaGalleryClient, maxDownloads int) (*Daemon, *Session, *mockStore, *mockSignalingClient) {
	t.Helper()
	st := newMockStore()
	sig := newMockSignalingClient("https://sig.example", "key", "agent")
	d, err := New(&mockConfigManager{cfg: &config.Config{}}, st)
	require.NoError(t, err)
	d.signaling = sig
	session := &Session{
		Code:         "quota1",
		ShareURL:     "https://immich.example/share/abc",
		ShareType:    "immich",
		MaxDownloads: maxDownloads,
		immichClient: client,
	}
	require.NoError(t, st.SaveSession(store.SessionEntry{
		Code:         session.Code,
		ShareURL:     session.ShareURL,
		ShareType:    session.ShareType,
		MaxDownloads: session.MaxDownloads,
	}))
	return d, session, st, sig
}

func TestShareWideDownloadQuota_TwoSimultaneousBrowsers_CompleteRejectsSecond(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	client := &mockQuotaGalleryClient{started: started, release: release}

	d, session, st, sig := newQuotaTestDaemon(t, client, 1)

	cs1 := newQuotaTestChannelSet()
	cs2 := newQuotaTestChannelSet()
	d.activateTransferSession(session, "peer-1", traffic.Direct, cs1)
	d.activateTransferSession(session, "peer-2", traffic.Direct, cs2)

	req, _ := json.Marshal(map[string]string{
		"type":       "asset_request",
		"id":         "asset-1",
		"quality":    "original",
		"request_id": "dl-1",
	})

	cs1.control.deliver(req)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected peer-1 download to start; messages=%v", cs1.control.textMessages)
	}

	// While peer-1 is in flight, peer-2 must be rejected as temporarily in use
	// (not permanently expired).
	cs2.control.deliver(req)
	require.True(t, cs2.control.hasText("currently in use"))
	sig.mu.Lock()
	for _, msg := range sig.sendMessages {
		require.False(t, msg["type"] == "session_expired" && msg["peer_id"] == "peer-2",
			"must not emit session_expired while download is only in flight")
	}
	sig.mu.Unlock()

	close(release)
	require.Eventually(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return session.Snapshot().Downloads == 1 && st.downloads[session.Code] == 1
	}, 2*time.Second, 5*time.Millisecond)

	// After peer-1 completes, peer-2 is still rejected and count stays 1.
	cs2.control.deliver(req)
	require.Equal(t, 1, session.Snapshot().Downloads)
	st.mu.Lock()
	require.Equal(t, 1, st.downloads[session.Code])
	st.mu.Unlock()

	sig.mu.Lock()
	var expiredForPeer2 bool
	for _, msg := range sig.sendMessages {
		if msg["type"] == "session_expired" && msg["peer_id"] == "peer-2" {
			expiredForPeer2 = true
		}
	}
	sig.mu.Unlock()
	require.True(t, expiredForPeer2)
}

func TestShareWideDownloadQuota_CancelFirstAllowsSecond(t *testing.T) {
	started := make(chan struct{}, 2)
	client := &mockQuotaGalleryClient{
		started: started,
		failFunc: func(attempt int32) error {
			if attempt == 1 {
				return io.ErrUnexpectedEOF
			}
			return nil
		},
	}

	d, session, st, _ := newQuotaTestDaemon(t, client, 1)

	cs1 := newQuotaTestChannelSet()
	cs2 := newQuotaTestChannelSet()
	d.activateTransferSession(session, "peer-1", traffic.Direct, cs1)
	d.activateTransferSession(session, "peer-2", traffic.Direct, cs2)

	req, _ := json.Marshal(map[string]string{
		"type":       "asset_request",
		"id":         "asset-1",
		"quality":    "original",
		"request_id": "dl-1",
	})

	cs1.control.deliver(req)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected peer-1 download to start; messages=%v", cs1.control.textMessages)
	}

	// Wait for peer-1 failure to release the reservation.
	require.Eventually(t, func() bool {
		return session.CanDownload() && session.Snapshot().Downloads == 0
	}, 2*time.Second, 5*time.Millisecond)

	// peer-2 can now download and complete.
	cs2.control.deliver(req)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected peer-2 download to start; messages=%v", cs2.control.textMessages)
	}
	require.Eventually(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return session.Snapshot().Downloads == 1 && st.downloads[session.Code] == 1
	}, 2*time.Second, 5*time.Millisecond)
}

func TestImmichSessionRestore_PreservesAndEnforcesMaxDownloads(t *testing.T) {
	const code = "IMMICHQUOTA1"
	d, sig := newTestDaemon(t)
	d.config.ImmichURL = "https://immich.lan:2283"
	d.config.ImmichAllowedHost = "immich.lan:2283"
	d.config.ImmichAPIKey = "api"

	created := time.Now().Add(-24 * time.Hour).UTC()
	require.NoError(t, d.store.SaveSession(store.SessionEntry{
		Code:         code,
		ShareURL:     "immich://" + code,
		ShareType:    "immich",
		MaxDownloads: 2,
		Downloads:    1,
		Views:        4,
		RelayOnly:    true,
		CreatedAt:    created,
	}))

	poller := &fakeImmichPoller{
		shares: []immich.SharedLink{
			{Key: code, Type: "ALBUM", Album: &immich.Album{Name: "Vacation"}},
		},
	}
	d.newImmichPoller = func() (immichPoller, error) { return poller, nil }

	// Run the real Immich poll/register restore path.
	require.NoError(t, d.syncImmichShares(t.Context()))

	session := d.GetSession(code)
	require.NotNil(t, session)
	snap := session.Snapshot()
	require.Equal(t, 2, snap.MaxDownloads)
	require.Equal(t, 1, snap.Downloads)
	require.Equal(t, 4, snap.Views)
	require.True(t, snap.RelayOnly)

	stored := d.store.GetSession(code)
	require.NotNil(t, stored)
	require.Equal(t, 2, stored.MaxDownloads)
	require.Equal(t, 1, stored.Downloads)

	// Wire a transfer manager on the restored session and verify the restored
	// MaxDownloads (2) with 1 prior download allows exactly 1 more download.
	started := make(chan struct{}, 2)
	session.immichClient = &mockQuotaGalleryClient{started: started}

	cs := newQuotaTestChannelSet()
	d.activateTransferSession(session, "peer-1", traffic.Direct, cs)

	req, _ := json.Marshal(map[string]string{
		"type":       "asset_request",
		"id":         "asset-1",
		"quality":    "original",
		"request_id": "dl-restored-1",
	})

	cs.control.deliver(req)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected restored session download to start; messages=%v", cs.control.textMessages)
	}
	require.Eventually(t, func() bool {
		return session.Snapshot().Downloads == 2
	}, 2*time.Second, 5*time.Millisecond)

	// Next request must be rejected because restored MaxDownloads (2) is now exhausted.
	cs.control.deliver(req)
	require.True(t, cs.control.hasText("share has reached its download limit"))
	sig.mu.Lock()
	var expired bool
	for _, msg := range sig.sendMessages {
		if msg["type"] == "session_expired" && msg["peer_id"] == "peer-1" {
			expired = true
		}
	}
	sig.mu.Unlock()
	require.True(t, expired)
}

func TestExpiredActiveGallerySessionRejectsNewRequests(t *testing.T) {
	d, sig := newTestDaemon(t)

	session := &Session{
		Code:         "exp-gal",
		ShareType:    "immich",
		ExpiresAt:    time.Now().Add(-time.Second),
		MaxDownloads: 5,
		immichClient: &mockQuotaGalleryClient{started: make(chan struct{}, 1)},
	}
	d.addSession(session, false)

	require.False(t, session.CanDownload())
	require.False(t, session.ReserveDownload())

	cs := newQuotaTestChannelSet()
	d.activateTransferSession(session, "peer-exp", traffic.Direct, cs)

	req, _ := json.Marshal(map[string]string{
		"type":       "asset_request",
		"id":         "asset-1",
		"quality":    "original",
		"request_id": "dl-after-exp",
	})
	cs.control.deliver(req)

	require.True(t, cs.control.hasText("share has expired"))
	sig.mu.Lock()
	var expired bool
	for _, msg := range sig.sendMessages {
		if msg["type"] == "session_expired" && msg["peer_id"] == "peer-exp" {
			expired = true
		}
	}
	sig.mu.Unlock()
	require.True(t, expired)
}
