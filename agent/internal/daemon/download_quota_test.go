package daemon

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/immich"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/multilane/pagetest"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/traffic"
	"sharebridge/agent/internal/transfer"
)

// visit connects a recipient to session and returns the page's side.
func visit(t *testing.T, d *Daemon, session *Session, connID string) *pagetest.Page {
	page, set := pagetest.Connect(t)
	d.activateTransferSession(session, connID, traffic.Direct, set)
	return page
}

func requestDownload(page *pagetest.Page, requestID string) {
	page.Request(map[string]string{"type": "asset_request", "id": "asset-1", "request_id": requestID})
}

// reply skips to the message that ends the request, and confirms a download.
func reply(t *testing.T, page *pagetest.Page, requestID string) string {
	t.Helper()
	for {
		message := page.Next(multilane.Bulk)
		fields := message.Fields()
		if message.Kind != multilane.Text || fields["request_id"] != requestID || fields["type"] == "file_header" {
			continue
		}
		if fields["type"] == "end" {
			page.Request(map[string]string{"type": "download_done", "request_id": requestID})
			return "sent"
		}
		return fields["message"].(string)
	}
}

func expiredFor(sig *mockSignalingClient, connID string) bool {
	return sig.hasSentMessage("session_expired", map[string]any{"peer_id": connID})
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

func TestDownloadLimitIsSharedByAllRecipients(t *testing.T) {
	client := &mockQuotaGalleryClient{started: make(chan struct{}, 9), release: make(chan struct{}), failFunc: func(attempt int32) error {
		if attempt == 1 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}}
	d, session, st, sig := newQuotaTestDaemon(t, client, 1)
	first, second := visit(t, d, session, "peer-1"), visit(t, d, session, "peer-2")

	// While one download runs, the other is refused for now, not for good.
	requestDownload(first, "a")
	<-client.started
	requestDownload(second, "b")
	require.Contains(t, reply(t, second, "b"), "currently in use")
	require.False(t, expiredFor(sig, "peer-2"))

	// The first one fails, which frees its place.
	client.release <- struct{}{}
	require.Equal(t, "transfer failed", reply(t, first, "a"))
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.inFlightDownloads == 0
	}, time.Second, time.Millisecond)
	close(client.release)
	requestDownload(second, "c")
	require.Equal(t, "sent", reply(t, second, "c"))
	require.Eventually(t, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.downloads[session.Code] == 1
	}, 2*time.Second, 5*time.Millisecond)

	requestDownload(first, "d")
	require.Equal(t, "share has reached its download limit", reply(t, first, "d"))
	require.Eventually(t, func() bool { return expiredFor(sig, "peer-1") }, time.Second, time.Millisecond)
	require.Equal(t, 1, session.Snapshot().Downloads)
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

	// With a limit of 2 and 1 prior download, exactly 1 more is allowed.
	session.immichClient = &mockQuotaGalleryClient{}
	page := visit(t, d, session, "peer-1")
	requestDownload(page, "a")
	require.Equal(t, "sent", reply(t, page, "a"))
	require.Eventually(t, func() bool { return session.Snapshot().Downloads == 2 }, 2*time.Second, 5*time.Millisecond)
	requestDownload(page, "b")
	require.Equal(t, "share has reached its download limit", reply(t, page, "b"))
	require.Eventually(t, func() bool { return expiredFor(sig, "peer-1") }, time.Second, time.Millisecond)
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

	require.False(t, session.ReserveDownload())

	page := visit(t, d, session, "peer-exp")
	requestDownload(page, "a")
	require.Equal(t, "share has expired", reply(t, page, "a"))
	require.Eventually(t, func() bool { return expiredFor(sig, "peer-exp") }, time.Second, time.Millisecond)
}
