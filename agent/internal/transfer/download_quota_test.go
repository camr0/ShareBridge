package transfer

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
	"sharebridge/agent/internal/cloudwebdav"
)

type testDownloadQuota struct {
	mu           sync.Mutex
	maxDownloads int
	completed    int
	inFlight     int
}

func (q *testDownloadQuota) CanDownload() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.maxDownloads <= 0 || q.completed+q.inFlight < q.maxDownloads
}

func (q *testDownloadQuota) QuotaExhausted() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.maxDownloads > 0 && q.completed >= q.maxDownloads
}

func (q *testDownloadQuota) ReserveDownload() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.maxDownloads > 0 && q.completed+q.inFlight >= q.maxDownloads {
		return false
	}
	q.inFlight++
	return true
}

func (q *testDownloadQuota) CompleteDownload() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inFlight > 0 {
		q.inFlight--
	}
	q.completed++
	return q.completed
}

func (q *testDownloadQuota) ReleaseDownload() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inFlight > 0 {
		q.inFlight--
	}
}

func (q *testDownloadQuota) snapshot() (completed, inFlight int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.completed, q.inFlight
}

type blockingStorageBackend struct {
	started chan struct{}
	release chan struct{}
	err     error
	data    string
}

func (b *blockingStorageBackend) ListFiles(string) ([]cloudwebdav.FileInfo, error) {
	return []cloudwebdav.FileInfo{
		{Name: "file.bin", RequestPath: "file.bin", Size: int64(len(b.data)), ContentType: "application/octet-stream"},
	}, nil
}

func (b *blockingStorageBackend) GetFile(_ string, w io.Writer) (int64, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	if b.err != nil {
		return 0, b.err
	}
	n, err := w.Write([]byte(b.data))
	return int64(n), err
}

func (b *blockingStorageBackend) GetSHA1(string) string { return "" }

func TestDownloadReservation_DoubleReleaseAndDoubleCommitSafe(t *testing.T) {
	q := &testDownloadQuota{maxDownloads: 1}
	require.True(t, q.ReserveDownload())

	res := &downloadReservation{
		complete: q.CompleteDownload,
		release:  q.ReleaseDownload,
	}

	// Double release only frees the single in-flight slot once.
	res.Release()
	res.Release()
	completed, inFlight := q.snapshot()
	require.Equal(t, 0, completed)
	require.Equal(t, 0, inFlight)

	// Commit after release is a no-op.
	_, ok := res.Complete()
	require.False(t, ok)
	completed, inFlight = q.snapshot()
	require.Equal(t, 0, completed)
	require.Equal(t, 0, inFlight)

	// Double commit only increments completed once; subsequent release is a no-op.
	require.True(t, q.ReserveDownload())
	res2 := &downloadReservation{
		complete: q.CompleteDownload,
		release:  q.ReleaseDownload,
	}
	n, ok := res2.Complete()
	require.True(t, ok)
	require.Equal(t, 1, n)
	_, ok = res2.Complete()
	require.False(t, ok)
	res2.Release()

	completed, inFlight = q.snapshot()
	require.Equal(t, 1, completed)
	require.Equal(t, 0, inFlight)
}

func TestDownloadQuota_ConcurrentStartsAdmitOnlyOne(t *testing.T) {
	const contenders = 8
	quota := &testDownloadQuota{maxDownloads: 1}
	started := make(chan struct{}, contenders)
	release := make(chan struct{})
	backend := &blockingStorageBackend{started: started, release: release, data: "hello"}

	managers := make([]*Manager, contenders)
	channels := make([]*mockChannelSet, contenders)
	var expiredCount atomic.Int32
	var completedCount atomic.Int32

	for i := 0; i < contenders; i++ {
		cs := newMockChannelSet()
		mgr := NewManagerWithQuota(cs, backend, 1, quota)
		mgr.OnSessionExpired = func() { expiredCount.Add(1) }
		mgr.OnDownloadComplete = func(int64) { completedCount.Add(1) }
		managers[i] = mgr
		channels[i] = cs
	}

	req, _ := json.Marshal(map[string]string{
		"type":       "file_request",
		"path":       "file.bin",
		"request_id": "req-1",
	})

	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for _, mgr := range managers {
		wg.Add(1)
		go func(m *Manager) {
			defer wg.Done()
			<-startGate
			m.HandleMessage(req)
		}(mgr)
	}
	close(startGate)
	wg.Wait()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected one transfer to start")
	}

	// While the winner is in flight, exactly one slot is held.
	completed, inFlight := quota.snapshot()
	require.Equal(t, 0, completed)
	require.Equal(t, 1, inFlight)

	close(release)

	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0 && completedCount.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)

	require.Equal(t, int32(0), expiredCount.Load())
	var headers int
	for _, cs := range channels {
		if cs.control.getTextByType("file_header") != "" {
			headers++
		}
	}
	require.Equal(t, 1, headers)
}

func TestDownloadQuota_ReleaseOnFailureAllowsNextDownload(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	failBackend := &blockingStorageBackend{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
		err:     io.ErrUnexpectedEOF,
		data:    "hello",
	}
	close(failBackend.release)

	cs1 := newMockChannelSet()
	mgr1 := NewManagerWithQuota(cs1, failBackend, 1, quota)

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "file.bin",
	})
	mgr1.HandleMessage(req)

	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 0 && inf == 0 && !mgr1.bulkTransfer.Load()
	}, 2*time.Second, 5*time.Millisecond)

	okBackend := &blockingStorageBackend{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
		data:    "hello",
	}
	close(okBackend.release)

	cs2 := newMockChannelSet()
	mgr2 := NewManagerWithQuota(cs2, okBackend, 1, quota)
	var completed atomic.Int32
	mgr2.OnDownloadComplete = func(int64) { completed.Add(1) }

	mgr2.HandleMessage(req)
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0 && completed.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)
}

func TestDownloadQuota_StandaloneManagerEnforcesConcurrentLimit(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	backend := &blockingStorageBackend{started: started, release: release, data: "ok"}
	cs := newMockChannelSet()
	mgr := NewManager(cs, backend, 1)

	req1, _ := json.Marshal(map[string]string{"type": "file_request", "path": "file.bin", "request_id": "r1"})
	req2, _ := json.Marshal(map[string]string{"type": "file_request", "path": "file.bin", "request_id": "r2"})

	mgr.HandleMessage(req1)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first download to start")
	}
	mgr.HandleMessage(req2)

	close(release)
	require.Eventually(t, func() bool {
		return mgr.downloads.Load() == 1 && !mgr.bulkTransfer.Load()
	}, 2*time.Second, 5*time.Millisecond)

	// Next request after completion must be rejected by local quota.
	var expired atomic.Bool
	mgr.OnSessionExpired = func() { expired.Store(true) }
	mgr.HandleMessage(req2)
	require.True(t, expired.Load())
	require.True(t, strings.Contains(cs.control.getLastTextMessage(), "share has reached its download limit"))
}

type mockQuotaAlbumBackend struct {
	started chan struct{}
	release chan struct{}
	err     error
}

func (b *mockQuotaAlbumBackend) ListGallery(context.Context) (Gallery, error) {
	return Gallery{AlbumName: "Album"}, nil
}
func (b *mockQuotaAlbumBackend) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (b *mockQuotaAlbumBackend) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "a.jpg", 4, "image/jpeg", nil
}
func (b *mockQuotaAlbumBackend) GetAsset(context.Context, string, string, io.Writer) (int64, error) {
	return 0, nil
}
func (b *mockQuotaAlbumBackend) GetAssetRange(context.Context, string, string, int64, io.Writer) (int64, error) {
	return 0, nil
}
func (b *mockQuotaAlbumBackend) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 0, nil
}
func (b *mockQuotaAlbumBackend) GetAlbumDownload(context.Context) (AlbumDownload, error) {
	return AlbumDownload{
		AlbumName: "Album",
		Archives:  []AlbumArchive{{AssetIDs: []string{"1"}, EstimatedSize: 4}},
	}, nil
}
func (b *mockQuotaAlbumBackend) StreamAlbumArchive(_ context.Context, _ []string, w io.Writer) (int64, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	if b.err != nil {
		return 0, b.err
	}
	n, err := w.Write([]byte("zip!"))
	return int64(n), err
}

func TestDownloadQuota_AlbumDownloadRejectsConcurrentAndReleasesOnFailure(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	backend := &mockQuotaAlbumBackend{started: started, release: release, err: io.ErrUnexpectedEOF}

	cs1 := newMockChannelSet()
	mgr1 := NewGalleryManagerWithQuota(cs1, backend, 1, quota)

	cs2 := newMockChannelSet()
	mgr2 := NewGalleryManagerWithQuota(cs2, backend, 1, quota)
	var expired2 atomic.Bool
	mgr2.OnSessionExpired = func() { expired2.Store(true) }

	req, _ := json.Marshal(map[string]string{
		"type":       "album_download_request",
		"request_id": "album-1",
	})

	mgr1.HandleMessage(req)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for album download to start")
	}

	// Second browser trying to download album while first is in flight is rejected
	// as temporarily in use (not permanently expired).
	mgr2.HandleMessage(req)
	require.False(t, expired2.Load())
	require.Contains(t, cs2.control.getLastTextMessage(), "currently in use")

	// First fails; quota slot is released.
	close(release)
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 0 && inf == 0 && !mgr1.bulkTransfer.Load()
	}, 2*time.Second, 5*time.Millisecond)
}

type preflightBlockingBackend struct {
	listStarted chan struct{}
	listRelease chan struct{}
	getCalled   atomic.Bool
}

func (b *preflightBlockingBackend) ListFiles(string) ([]cloudwebdav.FileInfo, error) {
	select {
	case b.listStarted <- struct{}{}:
	default:
	}
	<-b.listRelease
	return []cloudwebdav.FileInfo{
		{Name: "file.bin", RequestPath: "file.bin", Size: 2, ContentType: "application/octet-stream"},
	}, nil
}

func (b *preflightBlockingBackend) GetFile(_ string, w io.Writer) (int64, error) {
	b.getCalled.Store(true)
	n, err := w.Write([]byte("ok"))
	return int64(n), err
}

func (b *preflightBlockingBackend) GetSHA1(string) string { return "sha" }

func TestDownloadQuota_DisconnectDuringPreflightReleasesReservation(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	listStarted := make(chan struct{}, 1)
	listRelease := make(chan struct{})
	preflightBackend := &preflightBlockingBackend{listStarted: listStarted, listRelease: listRelease}

	cs1 := newMockChannelSet()
	mgr1 := NewManagerWithQuota(cs1, preflightBackend, 1, quota)

	req, _ := json.Marshal(map[string]string{"type": "file_request", "path": "file.bin", "request_id": "r1"})
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		mgr1.HandleMessage(req)
	}()

	select {
	case <-listStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ListFiles to start")
	}

	// Disconnect while metadata preflight is still stalled.
	mgr1.handleClose()
	c, inf := quota.snapshot()
	require.Equal(t, 0, c)
	require.Equal(t, 0, inf)

	// A second browser can reserve and complete immediately while peer 1 is still stuck.
	cs2 := newMockChannelSet()
	okStarted := make(chan struct{}, 1)
	okRelease := make(chan struct{})
	close(okRelease)
	okBackend := &blockingStorageBackend{started: okStarted, release: okRelease, data: "ok"}
	mgr2 := NewManagerWithQuota(cs2, okBackend, 1, quota)
	mgr2.HandleMessage(req)
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0
	}, 2*time.Second, 5*time.Millisecond)

	// Unblocking peer 1 must not start GetFile or corrupt quota.
	close(listRelease)
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for peer 1 HandleMessage to exit")
	}
	require.False(t, preflightBackend.getCalled.Load())
	c, inf = quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
}

func TestDownloadQuota_CloseBeforeCompleteDoesNotCommit(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	cs := newMockChannelSet()
	mgr := NewManagerWithQuota(cs, nil, 1, quota)

	var completeCalls atomic.Int32
	mgr.OnDownloadComplete = func(int64) { completeCalls.Add(1) }
	var endedResult atomic.Value
	mgr.OnDownloadEnded = func(d Download) { endedResult.Store(d.Result) }

	op, ok := mgr.acquireBulk("req-1")
	require.True(t, ok)
	mgr.download.ItemType = "file"
	require.True(t, mgr.reserveBulkDownload(op, "req-1"))

	c, inf := quota.snapshot()
	require.Equal(t, 0, c)
	require.Equal(t, 1, inf)

	// Disconnect releases the reservation before completion runs.
	mgr.handleClose()
	c, inf = quota.snapshot()
	require.Equal(t, 0, c)
	require.Equal(t, 0, inf)

	// Subsequent completion for the same operation must fail and not touch quota or callbacks.
	require.False(t, mgr.finishBulkDownload(op, 128))
	mgr.releaseBulk(op)

	c, inf = quota.snapshot()
	require.Equal(t, 0, c)
	require.Equal(t, 0, inf)
	require.Equal(t, int32(0), mgr.downloads.Load())
	require.Equal(t, int32(0), completeCalls.Load())
	require.Equal(t, "failed", endedResult.Load())

	// A second manager can still reserve and complete cleanly on the same quota.
	cs2 := newMockChannelSet()
	mgr2 := NewManagerWithQuota(cs2, nil, 1, quota)
	op2, ok := mgr2.acquireBulk("req-2")
	require.True(t, ok)
	require.True(t, mgr2.reserveBulkDownload(op2, "req-2"))
	require.True(t, mgr2.finishBulkDownload(op2, 64))
	mgr2.releaseBulk(op2)

	c, inf = quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
}

func TestDownloadQuota_CompleteBeforeCloseCommitsOnce(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	cs := newMockChannelSet()
	mgr := NewManagerWithQuota(cs, nil, 1, quota)

	var completeCalls atomic.Int32
	var completedBytes atomic.Int64
	mgr.OnDownloadComplete = func(n int64) {
		completeCalls.Add(1)
		completedBytes.Store(n)
	}
	var endedResult atomic.Value
	mgr.OnDownloadEnded = func(d Download) { endedResult.Store(d.Result) }

	op, ok := mgr.acquireBulk("req-1")
	require.True(t, ok)
	mgr.download.ItemType = "file"
	require.True(t, mgr.reserveBulkDownload(op, "req-1"))

	// Completion commits the reservation before disconnect.
	require.True(t, mgr.finishBulkDownload(op, 256))
	c, inf := quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
	require.Equal(t, int32(1), mgr.downloads.Load())
	require.Equal(t, int32(1), completeCalls.Load())
	require.Equal(t, int64(256), completedBytes.Load())

	// Subsequent close and release must not undo or double-release the committed slot.
	mgr.handleClose()
	mgr.releaseBulk(op)

	c, inf = quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
	require.Equal(t, int32(1), completeCalls.Load())
	require.Equal(t, "sent", endedResult.Load())
}

func TestDownloadQuota_CloseAndCompleteMutuallyExclusiveRace(t *testing.T) {
	for i := 0; i < 100; i++ {
		quota := &testDownloadQuota{maxDownloads: 1}
		cs := newMockChannelSet()
		mgr := NewManagerWithQuota(cs, nil, 1, quota)

		var completeCalls atomic.Int32
		mgr.OnDownloadComplete = func(int64) { completeCalls.Add(1) }
		var endedResult atomic.Value
		mgr.OnDownloadEnded = func(d Download) { endedResult.Store(d.Result) }

		op, ok := mgr.acquireBulk("req-race")
		require.True(t, ok)
		mgr.download.ItemType = "file"
		require.True(t, mgr.reserveBulkDownload(op, "req-race"))

		start := make(chan struct{})
		var finished atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			mgr.handleClose()
		}()
		go func() {
			defer wg.Done()
			<-start
			finished.Store(mgr.finishBulkDownload(op, 42))
		}()
		close(start)
		wg.Wait()
		mgr.releaseBulk(op)

		c, inf := quota.snapshot()
		require.Equal(t, 0, inf)
		if finished.Load() {
			require.Equal(t, 1, c)
			require.Equal(t, int32(1), mgr.downloads.Load())
			require.Equal(t, int32(1), completeCalls.Load())
			require.Equal(t, "sent", endedResult.Load())
		} else {
			require.Equal(t, 0, c)
			require.Equal(t, int32(0), mgr.downloads.Load())
			require.Equal(t, int32(0), completeCalls.Load())
			require.Equal(t, "failed", endedResult.Load())
		}
	}
}

func TestDownloadQuota_AlbumDownloadCommitsBeforeClientAck(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	close(release)
	backend := &mockQuotaAlbumBackend{started: started, release: release}

	cs := newMockChannelSet()
	mgr := NewGalleryManagerWithQuota(cs, backend, 1, quota)
	var completeCalls atomic.Int32
	mgr.OnDownloadComplete = func(int64) { completeCalls.Add(1) }

	req, _ := json.Marshal(map[string]string{
		"type":       "album_download_request",
		"request_id": "album-ack-1",
	})
	mgr.HandleMessage(req)

	var chunkEndRaw string
	require.Eventually(t, func() bool {
		chunkEndRaw = cs.control.getTextByType("chunk_end")
		return chunkEndRaw != ""
	}, 2*time.Second, 5*time.Millisecond)

	// Once all bytes of the final archive part are sent, quota commits immediately
	// without waiting for client ACK; ACK only gates album_download_complete.
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0 && completeCalls.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)
	require.Empty(t, cs.control.getTextByType("album_download_complete"))

	var chunkEnd struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(chunkEndRaw), &chunkEnd))
	require.NotEmpty(t, chunkEnd.OperationID)

	ack, _ := json.Marshal(map[string]any{
		"type":         "album_archive_ack",
		"batch_id":     "album-ack-1",
		"part_index":   1,
		"operation_id": chunkEnd.OperationID,
		"ok":           true,
	})
	mgr.HandleMessage(ack)

	require.Eventually(t, func() bool {
		return cs.control.getTextByType("album_download_complete") != ""
	}, 2*time.Second, 5*time.Millisecond)
	c, inf := quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
	require.Equal(t, int32(1), completeCalls.Load())
}

func TestDownloadQuota_AlbumDownloadMissingAckStillCommitsAndRejectsSecond(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	close(release)
	backend := &mockQuotaAlbumBackend{started: started, release: release}

	cs1 := newMockChannelSet()
	mgr1 := NewGalleryManagerWithQuota(cs1, backend, 1, quota)
	mgr1.albumAckTimeout = 30 * time.Millisecond
	var completeCalls atomic.Int32
	mgr1.OnDownloadComplete = func(int64) { completeCalls.Add(1) }

	req, _ := json.Marshal(map[string]string{
		"type":       "album_download_request",
		"request_id": "album-timeout-1",
	})
	mgr1.HandleMessage(req)

	require.Eventually(t, func() bool {
		return cs1.control.getTextByType("chunk_end") != ""
	}, 2*time.Second, 5*time.Millisecond)

	// Do not send album_archive_ack; quota must still be committed after all bytes were sent.
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0 && !mgr1.bulkTransfer.Load()
	}, 2*time.Second, 5*time.Millisecond)

	require.Equal(t, int32(1), completeCalls.Load())
	require.Empty(t, cs1.control.getTextByType("album_download_complete"))
	require.Contains(t, cs1.control.getLastTextMessage(), "acknowledgement timed out")

	// A second download must be rejected under maxDownloads == 1.
	cs2 := newMockChannelSet()
	mgr2 := NewGalleryManagerWithQuota(cs2, backend, 1, quota)
	var expired2 atomic.Bool
	mgr2.OnSessionExpired = func() { expired2.Store(true) }
	req2, _ := json.Marshal(map[string]string{
		"type":       "album_download_request",
		"request_id": "album-timeout-2",
	})
	mgr2.HandleMessage(req2)
	require.False(t, quota.CanDownload())
	require.True(t, expired2.Load())
	require.Contains(t, cs2.control.getLastTextMessage(), "share has reached its download limit")
}

func TestDownloadQuota_AlbumDownloadNegativeAckStillCommits(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 1}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	close(release)
	backend := &mockQuotaAlbumBackend{started: started, release: release}

	cs := newMockChannelSet()
	mgr := NewGalleryManagerWithQuota(cs, backend, 1, quota)
	var completeCalls atomic.Int32
	mgr.OnDownloadComplete = func(int64) { completeCalls.Add(1) }

	req, _ := json.Marshal(map[string]string{
		"type":       "album_download_request",
		"request_id": "album-nack-1",
	})
	mgr.HandleMessage(req)

	var chunkEndRaw string
	require.Eventually(t, func() bool {
		chunkEndRaw = cs.control.getTextByType("chunk_end")
		return chunkEndRaw != ""
	}, 2*time.Second, 5*time.Millisecond)

	var chunkEnd struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(chunkEndRaw), &chunkEnd))

	nack, _ := json.Marshal(map[string]any{
		"type":         "album_archive_ack",
		"batch_id":     "album-nack-1",
		"part_index":   1,
		"operation_id": chunkEnd.OperationID,
		"ok":           false,
	})
	mgr.HandleMessage(nack)

	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return c == 1 && inf == 0 && !mgr.bulkTransfer.Load()
	}, 2*time.Second, 5*time.Millisecond)

	require.Equal(t, int32(1), completeCalls.Load())
	require.Empty(t, cs.control.getTextByType("album_download_complete"))
}

func TestDownloadQuota_VideoPreviewGatedWithoutDoubleCountingSeeksOrBlockingThumbnails(t *testing.T) {
	quota := &testDownloadQuota{maxDownloads: 2}
	client := &mockGalleryClient{
		gallery: Gallery{
			AlbumName: "Videos",
			Items: []GalleryItem{
				{ID: "vid-1", Name: "clip.mp4", MimeType: "video/mp4", Size: 10},
			},
		},
		thumbnail: []byte("thumb"),
		file:      []byte("0123456789"),
		headSize:  10,
	}

	cs := newMockChannelSet()
	mgr := NewGalleryManagerWithQuota(cs, client, 2, quota)
	var expired atomic.Bool
	var completeCalls atomic.Int32
	mgr.OnSessionExpired = func() { expired.Store(true) }
	mgr.OnDownloadComplete = func(int64) { completeCalls.Add(1) }

	// Seed gallery items so thumbnail_batch_request works.
	mgr.sendGallery()
	require.Eventually(t, func() bool { return cs.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	// First video preview session consumes 1 slot.
	open1, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "vid-1", "quality": "video", "generation": 1, "request_id": "vp-1",
	})
	mgr.HandleMessage(open1)
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return cs.control.countTextType("asset_preview_end") == 1 && c == 1 && inf == 0
	}, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, int32(1), completeCalls.Load())
	parentOp := lastOperationIDForType(t, cs.control, "asset_preview_header")

	// Seeking within the already-admitted video preview session must not double-count.
	seekReq, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "vid-1", "quality": "video",
		"start_offset": 4, "generation": 2, "operation_id": parentOp, "request_id": "vp-seek-1",
	})
	mgr.HandleMessage(seekReq)
	require.Eventually(t, func() bool {
		return cs.control.countTextType("asset_preview_end") == 2
	}, 2*time.Second, 5*time.Millisecond)
	c, inf := quota.snapshot()
	require.Equal(t, 1, c)
	require.Equal(t, 0, inf)
	require.Equal(t, int32(1), completeCalls.Load())

	// Second video preview session consumes the final slot.
	open2, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "vid-1", "quality": "video", "generation": 1, "request_id": "vp-2",
	})
	mgr.HandleMessage(open2)
	require.Eventually(t, func() bool {
		c, inf := quota.snapshot()
		return cs.control.countTextType("asset_preview_end") == 3 && c == 2 && inf == 0
	}, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, int32(2), completeCalls.Load())

	// Third video preview request must be rejected on the media scope once exhausted.
	open3, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "vid-1", "quality": "video", "generation": 1, "request_id": "vp-3",
	})
	mgr.HandleMessage(open3)
	scope, reqID, ok := cs.control.errorFieldsContaining("share has reached its download limit")
	require.True(t, ok)
	require.Equal(t, "media", scope)
	require.Equal(t, "vp-3", reqID)
	require.True(t, expired.Load())
	require.Equal(t, 3, cs.control.countTextType("asset_preview_header"))

	// Still previews and thumbnail batches must continue working when exhausted.
	stillReq, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "vid-1", "quality": "preview", "request_id": "img-1",
	})
	mgr.HandleMessage(stillReq)
	require.Eventually(t, func() bool {
		return cs.control.countTextType("asset_preview_end") == 4
	}, 2*time.Second, 5*time.Millisecond)

	thumbReq, _ := json.Marshal(map[string]any{
		"type": "thumbnail_batch_request", "start": 0, "count": 1, "request_id": "thumb-1",
	})
	mgr.HandleMessage(thumbReq)
	require.Eventually(t, func() bool {
		return cs.control.hasTextType("thumbnail_batch_complete")
	}, 2*time.Second, 5*time.Millisecond)
}
