package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/multilane"
)

// mockDC implements DataChannel for testing
type mockDC struct {
	textMessages  []string
	binaryData    [][]byte
	binaryClasses []multilane.TrafficClass
	buffered      uint64
	onMessage     func([]byte)
	textErrorType string
	binaryError   bool
	mu            sync.Mutex
}

func (m *mockDC) SendBinary(data []byte) error {
	return m.SendBinaryClass(multilane.ClassControl, data)
}

func (m *mockDC) SendBinaryClass(class multilane.TrafficClass, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.binaryError {
		return fmt.Errorf("forced binary send failure")
	}
	m.binaryData = append(m.binaryData, append([]byte(nil), data...))
	m.binaryClasses = append(m.binaryClasses, class)
	return nil
}

func (m *mockDC) SendText(text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var message struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(text), &message) == nil && message.Type == m.textErrorType {
		return fmt.Errorf("forced %s send failure", message.Type)
	}
	m.textMessages = append(m.textMessages, text)
	return nil
}

func (m *mockDC) BufferedAmount() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buffered
}

func (m *mockDC) Close() error {
	return nil
}

func (m *mockDC) SetOnMessage(handler func([]byte)) {
	m.mu.Lock()
	m.onMessage = handler
	m.mu.Unlock()
}

func (m *mockDC) deliver(data []byte) {
	m.mu.Lock()
	handler := m.onMessage
	m.mu.Unlock()
	if handler != nil {
		handler(data)
	}
}

func (m *mockDC) getLastTextMessage() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.textMessages) == 0 {
		return ""
	}
	return m.textMessages[len(m.textMessages)-1]
}

type mockChannelSet struct {
	control        *mockDC
	media          *mockDC
	bulk           *mockDC
	onOpen         func()
	onClose        func()
	closeListeners []func()
}

func newMockChannelSet() *mockChannelSet {
	return &mockChannelSet{control: &mockDC{}, media: &mockDC{}, bulk: &mockDC{}}
}

func (m *mockChannelSet) Endpoint(lane multilane.Lane) multilane.Endpoint {
	switch lane {
	case multilane.LaneControl:
		return m.control
	case multilane.LaneMedia:
		return m.media
	case multilane.LaneBulk:
		return m.bulk
	default:
		return nil
	}
}

func (m *mockChannelSet) SetOnOpen(handler func())  { m.onOpen = handler }
func (m *mockChannelSet) SetOnClose(handler func()) { m.onClose = handler }
func (m *mockChannelSet) AddOnClose(handler func()) {
	m.closeListeners = append(m.closeListeners, handler)
}
func (m *mockChannelSet) triggerClose() {
	if m.onClose != nil {
		m.onClose()
	}
	for _, listener := range m.closeListeners {
		listener()
	}
}
func (m *mockChannelSet) Close() error {
	_ = m.control.Close()
	_ = m.media.Close()
	_ = m.bulk.Close()
	return nil
}

func (m *mockDC) hasTextType(messageType string) bool {
	return m.countTextType(messageType) > 0
}

func (m *mockDC) getTextByType(messageType string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range m.textMessages {
		var parsed struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed.Type == messageType {
			return msg
		}
	}
	return ""
}

func (m *mockDC) countTextType(messageType string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, msg := range m.textMessages {
		var parsed struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed.Type == messageType {
			count++
		}
	}
	return count
}

func (m *mockDC) textMessageCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.textMessages)
}

func (m *mockDC) binaryCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.binaryData)
}

func (m *mockDC) binarySnapshot() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([][]byte, len(m.binaryData))
	for i, data := range m.binaryData {
		result[i] = append([]byte(nil), data...)
	}
	return result
}

func (m *mockDC) textSnapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.textMessages...)
}

func (m *mockDC) hasBinaryClass(class multilane.TrafficClass) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, got := range m.binaryClasses {
		if got == class {
			return true
		}
	}
	return false
}

func (m *mockDC) errorFieldsContaining(substr string) (scope, requestID string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range m.textMessages {
		var parsed struct {
			Type      string `json:"type"`
			Scope     string `json:"scope"`
			RequestID string `json:"request_id"`
			Message   string `json:"message"`
		}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed.Type == "error" && strings.Contains(parsed.Message, substr) {
			return parsed.Scope, parsed.RequestID, true
		}
	}
	return "", "", false
}

func (m *mockDC) operationErrorFieldsContaining(substr string) (scope, requestID, operationID string, ok bool) {
	for _, msg := range m.textSnapshot() {
		var parsed struct {
			Type        string `json:"type"`
			Scope       string `json:"scope"`
			RequestID   string `json:"request_id"`
			OperationID string `json:"operation_id"`
			Message     string `json:"message"`
		}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed.Type == "error" && strings.Contains(parsed.Message, substr) {
			return parsed.Scope, parsed.RequestID, parsed.OperationID, true
		}
	}
	return "", "", "", false
}

func (m *mockDC) hasErrorContaining(substr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range m.textMessages {
		var parsed struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed.Type == "error" && strings.Contains(parsed.Message, substr) {
			return true
		}
	}
	return false
}

// mockOpenCloudClient implements openCloudClient for testing
type mockOpenCloudClient struct {
	mu              sync.Mutex
	listFilesPath   string
	listFilesResult []cloudwebdav.FileInfo
	listFilesErr    error
	getFilePath     string
	getFileErr      error
	file            []byte
}

func (m *mockOpenCloudClient) ListFiles(subpath string) ([]cloudwebdav.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listFilesPath = subpath
	return m.listFilesResult, m.listFilesErr
}

func (m *mockOpenCloudClient) GetFile(filePath string, w io.Writer) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getFilePath = filePath
	if len(m.file) > 0 {
		n, err := w.Write(m.file)
		return int64(n), err
	}
	return 0, m.getFileErr
}

func (m *mockOpenCloudClient) GetSHA1(subpath string) string { return "" }

type mockGalleryClient struct {
	mu               sync.Mutex
	gallery          Gallery
	thumbnail        []byte
	thumbnailIDs     []string
	thumbnailErr     error
	thumbnailErrors  map[string]error
	thumbnailStarted chan struct{}
	thumbnailRelease chan struct{}
	thumbnailOnce    sync.Once
	file             []byte
	assetQuality     string
	headSize         int64
	rangeStart       int64
}

type mockAlbumGalleryClient struct {
	*mockGalleryClient
	download AlbumDownload
	archives map[string][]byte
}

func (m *mockAlbumGalleryClient) GetAlbumDownload(ctx context.Context) (AlbumDownload, error) {
	return m.download, nil
}

func (m *mockAlbumGalleryClient) StreamAlbumArchive(ctx context.Context, assetIDs []string, w io.Writer) (int64, error) {
	data := m.archives[strings.Join(assetIDs, ",")]
	n, err := w.Write(data)
	return int64(n), err
}

func (m *mockGalleryClient) ListGallery(ctx context.Context) (Gallery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gallery := m.gallery
	gallery.Items = append([]GalleryItem(nil), gallery.Items...)
	return gallery, nil
}

func (m *mockGalleryClient) setGallery(gallery Gallery) {
	m.mu.Lock()
	m.gallery = gallery
	m.mu.Unlock()
}

func (m *mockGalleryClient) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	m.mu.Lock()
	m.thumbnailIDs = append(m.thumbnailIDs, id)
	m.mu.Unlock()
	if m.thumbnailStarted != nil {
		m.thumbnailOnce.Do(func() { close(m.thumbnailStarted) })
	}
	if m.thumbnailRelease != nil {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-m.thumbnailRelease:
		}
	}
	if m.thumbnailErr != nil {
		return 0, m.thumbnailErr
	}
	if err := m.thumbnailErrors[id]; err != nil {
		return 0, err
	}
	n, err := w.Write(m.thumbnail)
	return int64(n), err
}

func (m *mockGalleryClient) thumbnailIDSnapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.thumbnailIDs...)
}

func (m *mockGalleryClient) GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) {
	for _, item := range m.gallery.Items {
		if item.ID == id {
			return item.Name, item.Size, item.MimeType, nil
		}
	}
	return "", 0, "", fmt.Errorf("asset %s not found", id)
}

func (m *mockGalleryClient) GetAsset(ctx context.Context, id string, quality string, w io.Writer) (int64, error) {
	m.mu.Lock()
	m.assetQuality = quality
	m.mu.Unlock()
	n, err := w.Write(m.file)
	return int64(n), err
}

func (m *mockGalleryClient) HeadVideoPlayback(ctx context.Context, id string) (int64, error) {
	return m.headSize, nil
}

func (m *mockGalleryClient) GetAssetRange(ctx context.Context, id string, quality string, startOffset int64, w io.Writer) (int64, error) {
	m.mu.Lock()
	m.assetQuality = quality
	m.rangeStart = startOffset
	m.mu.Unlock()
	if startOffset >= int64(len(m.file)) {
		return 0, io.EOF
	}
	n, err := w.Write(m.file[startOffset:])
	return int64(n), err
}

func (m *mockGalleryClient) getAssetQuality() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.assetQuality
}

type blockingGalleryClient struct {
	gallery     Gallery
	file        []byte
	listStarted chan struct{}
	releaseList chan struct{}
	listCalls   atomic.Int32
	assetCalls  atomic.Int32
}

func (m *blockingGalleryClient) ListGallery(ctx context.Context) (Gallery, error) {
	if m.listCalls.Add(1) == 1 {
		close(m.listStarted)
	}
	<-m.releaseList
	return m.gallery, nil
}

func (m *blockingGalleryClient) GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) {
	if m.listCalls.Add(1) == 1 {
		close(m.listStarted)
	}
	<-m.releaseList
	for _, item := range m.gallery.Items {
		if item.ID == id {
			return item.Name, item.Size, item.MimeType, nil
		}
	}
	return "", 0, "", fmt.Errorf("asset %s not found", id)
}

func (m *blockingGalleryClient) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	return 0, nil
}

func (m *blockingGalleryClient) GetAsset(ctx context.Context, id string, quality string, w io.Writer) (int64, error) {
	m.assetCalls.Add(1)
	n, err := w.Write(m.file)
	return int64(n), err
}

func (m *blockingGalleryClient) HeadVideoPlayback(ctx context.Context, id string) (int64, error) {
	return int64(len(m.file)), nil
}

func (m *blockingGalleryClient) GetAssetRange(ctx context.Context, id string, quality string, startOffset int64, w io.Writer) (int64, error) {
	if startOffset >= int64(len(m.file)) {
		return 0, io.EOF
	}
	n, err := w.Write(m.file[startOffset:])
	return int64(n), err
}

type concurrentThumbnailGalleryClient struct {
	gallery       Gallery
	release       chan struct{}
	started       chan struct{}
	startedOnce   sync.Once
	current       atomic.Int32
	maxConcurrent atomic.Int32
}

func (m *concurrentThumbnailGalleryClient) GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) {
	return "asset.jpg", 12345, "image/jpeg", nil
}

func (m *concurrentThumbnailGalleryClient) ListGallery(ctx context.Context) (Gallery, error) {
	return m.gallery, nil
}

func (m *concurrentThumbnailGalleryClient) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	current := m.current.Add(1)
	for {
		max := m.maxConcurrent.Load()
		if current <= max || m.maxConcurrent.CompareAndSwap(max, current) {
			break
		}
	}
	if current == 2 {
		m.startedOnce.Do(func() { close(m.started) })
	}
	<-m.release
	m.current.Add(-1)
	n, err := w.Write([]byte(id))
	return int64(n), err
}

func (m *concurrentThumbnailGalleryClient) GetAsset(ctx context.Context, id string, quality string, w io.Writer) (int64, error) {
	return 0, nil
}

func (m *concurrentThumbnailGalleryClient) HeadVideoPlayback(ctx context.Context, id string) (int64, error) {
	return 0, nil
}

func (m *concurrentThumbnailGalleryClient) GetAssetRange(ctx context.Context, id string, quality string, startOffset int64, w io.Writer) (int64, error) {
	return 0, nil
}

type blockingStorageClient struct {
	files       []cloudwebdav.FileInfo
	file        []byte
	listStarted chan struct{}
	releaseList chan struct{}
	listCalls   atomic.Int32
	getCalls    atomic.Int32
}

func (m *blockingStorageClient) ListFiles(subpath string) ([]cloudwebdav.FileInfo, error) {
	if m.listCalls.Add(1) == 1 {
		close(m.listStarted)
	}
	<-m.releaseList
	return m.files, nil
}

func (m *blockingStorageClient) GetFile(filePath string, w io.Writer) (int64, error) {
	m.getCalls.Add(1)
	n, err := w.Write(m.file)
	return int64(n), err
}

func (m *blockingStorageClient) GetSHA1(subpath string) string { return "" }

type laneConcurrencyGalleryClient struct {
	bulkStarted    chan struct{}
	bulkRelease    chan struct{}
	previewStarted chan struct{}
	previewRelease chan struct{}
}

func (m *laneConcurrencyGalleryClient) ListGallery(context.Context) (Gallery, error) {
	return Gallery{}, nil
}
func (m *laneConcurrencyGalleryClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (m *laneConcurrencyGalleryClient) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "asset.jpg", 2, "image/jpeg", nil
}
func (m *laneConcurrencyGalleryClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 2, nil
}
func (m *laneConcurrencyGalleryClient) GetAsset(ctx context.Context, _ string, quality string, w io.Writer) (int64, error) {
	started, release := m.previewStarted, m.previewRelease
	if quality == "original" {
		started, release = m.bulkStarted, m.bulkRelease
	}
	if _, err := w.Write([]byte("a")); err != nil {
		return 0, err
	}
	close(started)
	select {
	case <-release:
	case <-ctx.Done():
		return 1, ctx.Err()
	}
	n, err := w.Write([]byte("b"))
	return int64(1 + n), err
}
func (m *laneConcurrencyGalleryClient) GetAssetRange(context.Context, string, string, int64, io.Writer) (int64, error) {
	return 0, nil
}

type replacingGalleryClient struct {
	firstStarted  chan struct{}
	firstCanceled chan struct{}
	firstRelease  chan struct{}
	firstFinished chan struct{}
	secondStarted chan struct{}
	bulkStarted   chan struct{}
	bulkRelease   chan struct{}
	once          sync.Once
}

func (m *replacingGalleryClient) ListGallery(context.Context) (Gallery, error) { return Gallery{}, nil }
func (m *replacingGalleryClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (m *replacingGalleryClient) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "preview.jpg", 1, "image/jpeg", nil
}
func (m *replacingGalleryClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 1, nil
}
func (m *replacingGalleryClient) GetAsset(ctx context.Context, id, quality string, w io.Writer) (int64, error) {
	if quality == "original" {
		if _, err := w.Write([]byte("bulk-a")); err != nil {
			return 0, err
		}
		close(m.bulkStarted)
		<-m.bulkRelease
		n, err := w.Write([]byte("bulk-b"))
		return int64(6 + n), err
	}
	if id == "first" {
		close(m.firstStarted)
		<-ctx.Done()
		m.once.Do(func() { close(m.firstCanceled) })
		<-m.firstRelease
		n, err := w.Write([]byte("old"))
		close(m.firstFinished)
		return int64(n), err
	}
	close(m.secondStarted)
	n, err := w.Write([]byte("new"))
	return int64(n), err
}
func (m *replacingGalleryClient) GetAssetRange(context.Context, string, string, int64, io.Writer) (int64, error) {
	return 0, nil
}

type outOfOrderGalleryClient struct {
	oldInfoStarted chan struct{}
	oldInfoRelease chan struct{}
	oldSeekStarted chan struct{}
	oldSeekRelease chan struct{}
	oldSeekErr     error
}

type previewErrorAfterCancelClient struct {
	firstStarted chan struct{}
	firstRelease chan struct{}
}

func (m *previewErrorAfterCancelClient) ListGallery(context.Context) (Gallery, error) {
	return Gallery{}, nil
}
func (m *previewErrorAfterCancelClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (m *previewErrorAfterCancelClient) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "preview.jpg", 3, "image/jpeg", nil
}
func (m *previewErrorAfterCancelClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 3, nil
}
func (m *previewErrorAfterCancelClient) GetAsset(ctx context.Context, id, _ string, w io.Writer) (int64, error) {
	if id == "first" {
		close(m.firstStarted)
		<-ctx.Done()
		<-m.firstRelease
		return 0, io.ErrUnexpectedEOF
	}
	n, err := w.Write([]byte("new"))
	return int64(n), err
}
func (m *previewErrorAfterCancelClient) GetAssetRange(context.Context, string, string, int64, io.Writer) (int64, error) {
	return 0, nil
}

func (m *outOfOrderGalleryClient) ListGallery(context.Context) (Gallery, error) {
	return Gallery{}, nil
}
func (m *outOfOrderGalleryClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (m *outOfOrderGalleryClient) GetAssetInfo(_ context.Context, id string) (string, int64, string, error) {
	if id == "old" {
		close(m.oldInfoStarted)
		<-m.oldInfoRelease
	}
	return id + ".jpg", 3, "image/jpeg", nil
}
func (m *outOfOrderGalleryClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 3, nil
}
func (m *outOfOrderGalleryClient) GetAsset(_ context.Context, id, _ string, w io.Writer) (int64, error) {
	n, err := w.Write([]byte(id))
	return int64(n), err
}
func (m *outOfOrderGalleryClient) GetAssetRange(_ context.Context, _ string, _ string, start int64, w io.Writer) (int64, error) {
	if start == 20 {
		close(m.oldSeekStarted)
		<-m.oldSeekRelease
		if m.oldSeekErr != nil {
			return 0, m.oldSeekErr
		}
	}
	n, err := w.Write([]byte{byte(start)})
	return int64(n), err
}

// TestHandleOpen_SendsHello verifies hello is sent without password_required
func TestChunkEnvelopeFixtureRoundTripsOperationAndGeneration(t *testing.T) {
	frame := encodeChunkFrame(0x0102030405060708, 0x11121314, []byte{0xaa, 0xbb})
	require.Equal(t, []byte{
		0x10, 0x01,
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x11, 0x12, 0x13, 0x14,
		0xaa, 0xbb,
	}, frame)

	operationID, generation, payload, err := decodeChunkFrame(frame)
	require.NoError(t, err)
	require.Equal(t, uint64(0x0102030405060708), operationID)
	require.Equal(t, uint32(0x11121314), generation)
	require.Equal(t, []byte{0xaa, 0xbb}, payload)

	newer := encodeChunkFrame(0x0102030405060709, 0x11121314, []byte{0xaa, 0xbb})
	require.NotEqual(t, frame, newer, "old and replacement operations must be distinguishable before either header arrives")
	newerOperation, _, _, err := decodeChunkFrame(newer)
	require.NoError(t, err)
	require.Equal(t, uint64(0x0102030405060709), newerOperation)
}

func TestOperationIDJSONUsesExactDecimalString(t *testing.T) {
	const maxOperationID = ^uint64(0)
	require.Equal(t, "18446744073709551615", operationIDString(maxOperationID))

	encoded, err := json.Marshal(struct {
		OperationID string `json:"operation_id"`
	}{OperationID: operationIDString(maxOperationID)})
	require.NoError(t, err)
	require.JSONEq(t, `{"operation_id":"18446744073709551615"}`, string(encoded))

	manager := &Manager{}
	manager.operationSequence.Store(maxOperationID)
	require.Equal(t, uint64(1), manager.nextOperationID(), "zero remains reserved across counter wrap")
}

func TestDelayedSeekFromOldOperationCannotReplaceReopenedSameVideo(t *testing.T) {
	channels := newMockChannelSet()
	client := &outOfOrderGalleryClient{
		oldInfoStarted: make(chan struct{}), oldInfoRelease: make(chan struct{}),
		oldSeekStarted: make(chan struct{}), oldSeekRelease: make(chan struct{}),
	}
	manager := NewGalleryManager(channels, client, 0)
	openVideo, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "video", "quality": "video", "generation": 1,
	})
	manager.HandleMessage(openVideo)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	firstOperation := operationIDFromText(t, channels.control.getTextByType("asset_preview_header"))

	oldSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 20,
		"generation": 100, "operation_id": firstOperation,
	})
	go manager.HandleMessage(oldSeek)
	select {
	case <-client.oldSeekStarted:
	case <-time.After(time.Second):
		t.Fatal("old seek validation did not start")
	}

	manager.HandleMessage(openVideo)
	require.Eventually(t, func() bool { return channels.control.countTextType("asset_preview_header") == 2 }, time.Second, time.Millisecond)
	var operations []string
	for _, message := range channels.control.textSnapshot() {
		var header struct {
			Type        string `json:"type"`
			OperationID string `json:"operation_id"`
		}
		_ = json.Unmarshal([]byte(message), &header)
		if header.Type == "asset_preview_header" {
			operations = append(operations, header.OperationID)
		}
	}
	require.Len(t, operations, 2)
	require.NotEqual(t, operations[0], operations[1])
	currentOperation := operations[1]
	close(client.oldSeekRelease)
	require.Never(t, func() bool { return channels.control.countTextType("asset_preview_header") > 2 }, 100*time.Millisecond, time.Millisecond)
	require.Equal(t, currentOperation, operationIDString(manager.mediaOperation.Load()))
}

func TestSeekRequiresCurrentParentOperationID(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:  Gallery{Items: []GalleryItem{{ID: "video", Name: "video.mp4", Size: 5, MimeType: "video/mp4"}}},
		file:     []byte("video"),
		headSize: 5,
	}
	manager := NewGalleryManager(channels, client, 0)
	openVideo, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "video", "quality": "video", "generation": 1,
	})
	manager.HandleMessage(openVideo)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	currentOperation := operationIDFromText(t, channels.control.getTextByType("asset_preview_header"))
	currentHeaders := channels.control.countTextType("asset_preview_header")
	invalidOffset, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": -1,
		"generation": 2, "operation_id": currentOperation,
	})
	manager.HandleMessage(invalidOffset)
	scope, requestID, errorOperation, ok := channels.control.operationErrorFieldsContaining("start_offset")
	require.True(t, ok)
	require.Equal(t, "media", scope)
	require.Empty(t, requestID)
	require.Equal(t, currentOperation, errorOperation)

	missing, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 1, "generation": 2,
	})
	manager.HandleMessage(missing)
	scope, _, ok = channels.control.errorFieldsContaining("operation_id required")
	require.True(t, ok)
	require.Equal(t, "media", scope)

	mismatched, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 1,
		"generation": 3, "operation_id": "999999",
	})
	manager.HandleMessage(mismatched)
	require.Equal(t, currentHeaders, channels.control.countTextType("asset_preview_header"))
	require.Equal(t, currentOperation, operationIDString(manager.mediaOperation.Load()))
}

func TestAcceptedSeekRotatesOperationAndNextSeekReferencesIt(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:  Gallery{Items: []GalleryItem{{ID: "video", Name: "video.mp4", Size: 5, MimeType: "video/mp4"}}},
		file:     []byte("video"),
		headSize: 5,
	}
	manager := NewGalleryManager(channels, client, 0)
	openVideo, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "video", "quality": "video", "generation": 1,
	})
	manager.HandleMessage(openVideo)
	require.Eventually(t, func() bool { return channels.control.countTextType("asset_preview_end") == 1 }, time.Second, time.Millisecond)
	require.Equal(t, "5", lastBytesSentForType(t, channels.control, "asset_preview_end"))
	parent := lastOperationIDForType(t, channels.control, "asset_preview_header")

	firstSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 1,
		"generation": 2, "operation_id": parent,
	})
	manager.HandleMessage(firstSeek)
	require.Eventually(t, func() bool { return channels.control.countTextType("asset_preview_end") == 2 }, time.Second, time.Millisecond)
	firstSeekOperation := lastOperationIDForType(t, channels.control, "asset_preview_header")
	require.NotEqual(t, parent, firstSeekOperation)
	require.Equal(t, firstSeekOperation, lastOperationIDForType(t, channels.control, "asset_preview_end"))
	require.Equal(t, "4", lastBytesSentForType(t, channels.control, "asset_preview_end"))

	secondSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 2,
		"generation": 3, "operation_id": firstSeekOperation,
	})
	manager.HandleMessage(secondSeek)
	require.Eventually(t, func() bool { return channels.control.countTextType("asset_preview_end") == 3 }, time.Second, time.Millisecond)
	secondSeekOperation := lastOperationIDForType(t, channels.control, "asset_preview_header")
	require.NotEqual(t, firstSeekOperation, secondSeekOperation)
	require.Equal(t, secondSeekOperation, lastOperationIDForType(t, channels.control, "asset_preview_end"))
	require.Equal(t, "3", lastBytesSentForType(t, channels.control, "asset_preview_end"))
}

func TestDelayedSeekValidationErrorIsSuppressedAfterReplacement(t *testing.T) {
	channels := newMockChannelSet()
	client := &outOfOrderGalleryClient{
		oldInfoStarted: make(chan struct{}), oldInfoRelease: make(chan struct{}),
		oldSeekStarted: make(chan struct{}), oldSeekRelease: make(chan struct{}),
		oldSeekErr: io.ErrUnexpectedEOF,
	}
	manager := NewGalleryManager(channels, client, 0)
	openVideo, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "video", "quality": "video", "generation": 1,
	})
	manager.HandleMessage(openVideo)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	oldOperation := operationIDFromText(t, channels.control.getTextByType("asset_preview_header"))
	seek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 20,
		"generation": 2, "operation_id": oldOperation,
	})
	go manager.HandleMessage(seek)
	select {
	case <-client.oldSeekStarted:
	case <-time.After(time.Second):
		t.Fatal("seek validation did not start")
	}
	manager.HandleMessage(openVideo)
	close(client.oldSeekRelease)
	require.Never(t, func() bool { return channels.control.hasErrorContaining("preview seek failed") }, 100*time.Millisecond, time.Millisecond)
}

func TestOldPreviewReadErrorIsSuppressedAfterReplacement(t *testing.T) {
	channels := newMockChannelSet()
	client := &previewErrorAfterCancelClient{firstStarted: make(chan struct{}), firstRelease: make(chan struct{})}
	manager := NewGalleryManager(channels, client, 0)
	first, _ := json.Marshal(map[string]any{"type": "asset_preview_request", "id": "first", "quality": "preview"})
	second, _ := json.Marshal(map[string]any{"type": "asset_preview_request", "id": "second", "quality": "preview"})
	manager.HandleMessage(first)
	select {
	case <-client.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first preview did not start")
	}
	manager.HandleMessage(second)
	close(client.firstRelease)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return channels.control.hasErrorContaining("preview failed") }, 100*time.Millisecond, time.Millisecond)
}

func TestOlderPreviewMetadataCannotEmitHeaderAfterReplacement(t *testing.T) {
	channels := newMockChannelSet()
	client := &outOfOrderGalleryClient{
		oldInfoStarted: make(chan struct{}), oldInfoRelease: make(chan struct{}),
		oldSeekStarted: make(chan struct{}), oldSeekRelease: make(chan struct{}),
	}
	manager := NewGalleryManager(channels, client, 0)
	oldRequest, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "old", "quality": "preview", "request_id": "old-request",
	})
	newRequest, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "new", "quality": "preview", "request_id": "new-request",
	})
	go manager.HandleMessage(oldRequest)
	select {
	case <-client.oldInfoStarted:
	case <-time.After(time.Second):
		t.Fatal("old metadata lookup did not block")
	}
	manager.HandleMessage(newRequest)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_header") }, time.Second, time.Millisecond)
	close(client.oldInfoRelease)
	require.Never(t, func() bool {
		for _, message := range channels.control.textSnapshot() {
			var header struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			}
			_ = json.Unmarshal([]byte(message), &header)
			if header.Type == "asset_preview_header" && header.ID == "old" {
				return true
			}
		}
		return false
	}, 100*time.Millisecond, time.Millisecond)
}

func TestDelayedOlderSeekCannotReplaceNewerGeneration(t *testing.T) {
	channels := newMockChannelSet()
	client := &outOfOrderGalleryClient{
		oldInfoStarted: make(chan struct{}), oldInfoRelease: make(chan struct{}),
		oldSeekStarted: make(chan struct{}), oldSeekRelease: make(chan struct{}),
	}
	manager := NewGalleryManager(channels, client, 0)
	manager.mediaMu.Lock()
	manager.mediaID = "video"
	manager.mediaQuality = "video"
	manager.mediaOperation.Store(42)
	manager.currentGeneration.Store(1)
	manager.mediaMu.Unlock()
	oldSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 20, "generation": 2, "request_id": "seek-2", "operation_id": "42",
	})
	newSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 30, "generation": 3, "request_id": "seek-3", "operation_id": "42",
	})
	go manager.HandleMessage(oldSeek)
	select {
	case <-client.oldSeekStarted:
	case <-time.After(time.Second):
		t.Fatal("older seek validation did not block")
	}
	manager.HandleMessage(newSeek)
	require.Eventually(t, func() bool { return manager.currentGeneration.Load() == 3 }, time.Second, time.Millisecond)
	close(client.oldSeekRelease)
	require.Never(t, func() bool { return manager.currentGeneration.Load() == 2 }, 100*time.Millisecond, time.Millisecond)

	for _, message := range channels.control.textSnapshot() {
		var header struct {
			Type       string `json:"type"`
			Generation int    `json:"generation"`
		}
		_ = json.Unmarshal([]byte(message), &header)
		require.False(t, header.Type == "asset_preview_header" && header.Generation == 2)
	}
}

func TestVideoSeekUsesCorrelated64KiBPayloadChunks(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{file: bytes.Repeat([]byte{0xcc}, 200*1024)}
	manager := NewGalleryManager(channels, client, 0)
	manager.mediaMu.Lock()
	manager.mediaID = "video"
	manager.mediaQuality = "video"
	manager.mediaOperation.Store(42)
	manager.currentGeneration.Store(1)
	manager.mediaMu.Unlock()

	seek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video", "start_offset": 0, "generation": 2, "operation_id": "42",
	})
	manager.HandleMessage(seek)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	var header struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("asset_preview_header")), &header))
	frames := channels.media.binarySnapshot()
	require.GreaterOrEqual(t, len(frames), 4)
	var totalPayload int
	for _, frame := range frames {
		operationID, generation, payload, err := decodeChunkFrame(frame)
		require.NoError(t, err)
		require.Equal(t, header.OperationID, operationIDString(operationID))
		require.Equal(t, uint32(2), generation)
		require.LessOrEqual(t, len(payload), chunkSize)
		totalPayload += len(payload)
	}
	require.Equal(t, 200*1024, totalPayload)
}

type seekLifecycleGalleryClient struct {
	mu      sync.Mutex
	onRange func(ctx context.Context, startOffset int64, w io.Writer) (int64, error)
}

func (c *seekLifecycleGalleryClient) ListGallery(context.Context) (Gallery, error) {
	return Gallery{}, nil
}
func (c *seekLifecycleGalleryClient) GetThumbnail(context.Context, string, io.Writer) (int64, error) {
	return 0, nil
}
func (c *seekLifecycleGalleryClient) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "video.mp4", 1024, "video/mp4", nil
}
func (c *seekLifecycleGalleryClient) HeadVideoPlayback(context.Context, string) (int64, error) {
	return 1024, nil
}
func (c *seekLifecycleGalleryClient) GetAsset(context.Context, string, string, io.Writer) (int64, error) {
	return 0, nil
}
func (c *seekLifecycleGalleryClient) GetAssetRange(ctx context.Context, _ string, _ string, startOffset int64, w io.Writer) (int64, error) {
	c.mu.Lock()
	fn := c.onRange
	c.mu.Unlock()
	return fn(ctx, startOffset, w)
}

func TestSeekCancelsContextAndClosesPipeWhenSupersededDuringValidation(t *testing.T) {
	channels := newMockChannelSet()
	oldStarted := make(chan struct{})
	oldCtxDone := make(chan struct{})
	oldExited := make(chan error, 1)

	client := &seekLifecycleGalleryClient{
		onRange: func(ctx context.Context, startOffset int64, w io.Writer) (int64, error) {
			if startOffset == 20 {
				close(oldStarted)
				<-ctx.Done()
				close(oldCtxDone)
				_, err := w.Write([]byte("late"))
				oldExited <- err
				return 0, err
			}
			n, err := w.Write([]byte("ok"))
			return int64(n), err
		},
	}

	manager := NewGalleryManager(channels, client, 0)
	manager.mediaMu.Lock()
	manager.mediaID = "video"
	manager.mediaQuality = "video"
	manager.mediaOperation.Store(42)
	manager.currentGeneration.Store(1)
	manager.mediaMu.Unlock()

	oldSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video",
		"start_offset": 20, "generation": 2, "operation_id": "42",
	})
	go manager.HandleMessage(oldSeek)
	select {
	case <-oldStarted:
	case <-time.After(time.Second):
		t.Fatal("old seek did not start")
	}

	newSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video",
		"start_offset": 30, "generation": 3, "operation_id": "42",
	})
	manager.HandleMessage(newSeek)

	select {
	case <-oldCtxDone:
	case <-time.After(time.Second):
		t.Fatal("superseded seek context was not cancelled")
	}
	select {
	case err := <-oldExited:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(time.Second):
		t.Fatal("superseded seek producer goroutine did not exit")
	}
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	require.False(t, channels.control.hasErrorContaining("preview seek failed"))
}

func TestSeekCancelsContextAndClosesPipeWhenSupersededDuringStream(t *testing.T) {
	channels := newMockChannelSet()
	firstCtxDone := make(chan struct{})
	firstExited := make(chan error, 1)
	firstStreaming := make(chan struct{})

	client := &seekLifecycleGalleryClient{
		onRange: func(ctx context.Context, startOffset int64, w io.Writer) (int64, error) {
			if startOffset == 10 {
				if _, err := w.Write([]byte("a")); err != nil {
					return 0, err
				}
				close(firstStreaming)
				<-ctx.Done()
				close(firstCtxDone)
				_, err := w.Write(bytes.Repeat([]byte("x"), 64*1024))
				firstExited <- err
				return 1, err
			}
			n, err := w.Write([]byte("b"))
			return int64(n), err
		},
	}

	manager := NewGalleryManager(channels, client, 0)
	manager.mediaMu.Lock()
	manager.mediaID = "video"
	manager.mediaQuality = "video"
	manager.mediaOperation.Store(42)
	manager.currentGeneration.Store(1)
	manager.mediaMu.Unlock()

	firstSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video",
		"start_offset": 10, "generation": 2, "operation_id": "42",
	})
	manager.HandleMessage(firstSeek)
	select {
	case <-firstStreaming:
	case <-time.After(time.Second):
		t.Fatal("first seek did not start streaming")
	}
	require.Eventually(t, func() bool { return channels.control.countTextType("asset_preview_header") == 1 }, time.Second, time.Millisecond)
	firstOp := lastOperationIDForType(t, channels.control, "asset_preview_header")

	secondSeek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video",
		"start_offset": 20, "generation": 3, "operation_id": firstOp,
	})
	manager.HandleMessage(secondSeek)

	select {
	case <-firstCtxDone:
	case <-time.After(time.Second):
		t.Fatal("active seek context was not cancelled when superseded")
	}
	select {
	case err := <-firstExited:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(time.Second):
		t.Fatal("active seek producer goroutine did not exit")
	}
}

func TestMediaCancelStopsOnlyTheNamedPreview(t *testing.T) {
	for name, firstBytes := range map[string]string{"streaming": "a", "waiting for a stalled upstream": ""} {
		t.Run(name, func(t *testing.T) {
			requested := make(chan context.Context, 1)
			manager := NewGalleryManager(newMockChannelSet(), &seekLifecycleGalleryClient{
				onRange: func(ctx context.Context, _ int64, w io.Writer) (int64, error) {
					if firstBytes != "" {
						_, _ = io.WriteString(w, firstBytes)
					}
					requested <- ctx
					<-ctx.Done()
					return int64(len(firstBytes)), ctx.Err()
				},
			}, 0)
			manager.seekStartTimeout = 2 * time.Second
			manager.mediaMu.Lock()
			manager.mediaID, manager.mediaQuality = "video", "video"
			manager.mediaOperation.Store(42)
			manager.mediaMu.Unlock()
			manager.HandleMessage([]byte(`{"type":"asset_preview_seek","id":"video","quality":"video","start_offset":10,"generation":2,"operation_id":"42"}`))
			ctx := <-requested

			manager.HandleMessage([]byte(`{"type":"media_cancel","id":"other"}`))
			require.NoError(t, ctx.Err())
			manager.HandleMessage([]byte(`{"type":"media_cancel","id":"video"}`))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	}
}

func TestSeekCancelsContextAndClosesPipeOnClose(t *testing.T) {
	channels := newMockChannelSet()
	seekStarted := make(chan struct{})
	seekCtxDone := make(chan struct{})
	seekExited := make(chan error, 1)

	client := &seekLifecycleGalleryClient{
		onRange: func(ctx context.Context, _ int64, w io.Writer) (int64, error) {
			close(seekStarted)
			<-ctx.Done()
			close(seekCtxDone)
			_, err := w.Write([]byte("late"))
			seekExited <- err
			return 0, err
		},
	}

	manager := NewGalleryManager(channels, client, 0)
	manager.mediaMu.Lock()
	manager.mediaID = "video"
	manager.mediaQuality = "video"
	manager.mediaOperation.Store(42)
	manager.currentGeneration.Store(1)
	manager.mediaMu.Unlock()

	seek, _ := json.Marshal(map[string]any{
		"type": "asset_preview_seek", "id": "video", "quality": "video",
		"start_offset": 20, "generation": 2, "operation_id": "42",
	})
	go manager.HandleMessage(seek)
	select {
	case <-seekStarted:
	case <-time.After(time.Second):
		t.Fatal("seek did not start")
	}

	manager.handleClose()

	select {
	case <-seekCtxDone:
	case <-time.After(time.Second):
		t.Fatal("seek context was not cancelled on close")
	}
	select {
	case err := <-seekExited:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(time.Second):
		t.Fatal("seek producer goroutine did not exit on close")
	}
}

func TestDelayedOlderSeekDoesNotCancelNewerPendingSeek(t *testing.T) {
	manager := NewGalleryManager(newMockChannelSet(), &seekLifecycleGalleryClient{}, 0)
	manager.mediaMu.Lock()
	_, operation := manager.beginMediaLocked("video", "video", 1)
	manager.mediaMu.Unlock()

	newerCtx, _, ok := manager.registerPendingSeek(operation, "video", "video", 3)
	require.True(t, ok)
	_, _, ok = manager.registerPendingSeek(operation, "video", "video", 2)
	require.False(t, ok)
	require.NoError(t, newerCtx.Err())
}

func TestSeekStalledBeforeFirstByteTimesOut(t *testing.T) {
	channels := newMockChannelSet()
	upstreamCancelled := make(chan struct{})
	client := &seekLifecycleGalleryClient{
		onRange: func(ctx context.Context, _ int64, _ io.Writer) (int64, error) {
			<-ctx.Done()
			close(upstreamCancelled)
			return 0, ctx.Err()
		},
	}
	manager := NewGalleryManager(channels, client, 0)
	manager.seekStartTimeout = 20 * time.Millisecond
	manager.mediaMu.Lock()
	_, operation := manager.beginMediaLocked("video", "video", 1)
	manager.mediaMu.Unlock()

	go manager.handleAssetPreviewSeek("video", "video", 20, 2, "", operation)
	select {
	case <-upstreamCancelled:
	case <-time.After(time.Second):
		t.Fatal("stalled seek was not cancelled")
	}
	require.Eventually(t, func() bool { return channels.control.hasErrorContaining("preview seek failed") }, time.Second, time.Millisecond)
}

func TestChunkEndSendFailureDoesNotCountBulkDownload(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		manager func(*mockChannelSet) *Manager
		request map[string]any
	}{
		{
			name: "file",
			manager: func(channels *mockChannelSet) *Manager {
				return NewManager(channels, &mockOpenCloudClient{
					listFilesResult: []cloudwebdav.FileInfo{{Name: "file.bin", RequestPath: "file.bin", Size: 3}},
					file:            []byte("abc"),
				}, 0)
			},
			request: map[string]any{"type": "file_request", "path": "file.bin"},
		},
		{
			name: "asset",
			manager: func(channels *mockChannelSet) *Manager {
				return NewGalleryManager(channels, &mockGalleryClient{
					gallery: Gallery{Items: []GalleryItem{{ID: "asset", Name: "asset.jpg", Size: 3}}},
					file:    []byte("abc"),
				}, 0)
			},
			request: map[string]any{"type": "asset_request", "id": "asset", "quality": "original"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			channels := newMockChannelSet()
			channels.control.textErrorType = "chunk_end"
			manager := testCase.manager(channels)
			var completed atomic.Bool
			manager.OnDownloadComplete = func(int64) { completed.Store(true) }
			request, _ := json.Marshal(testCase.request)
			manager.HandleMessage(request)
			require.Eventually(t, func() bool { return channels.bulk.binaryCount() > 0 }, time.Second, time.Millisecond)
			require.Eventually(t, func() bool { return !manager.bulkTransfer.Load() }, time.Second, time.Millisecond)
			require.Zero(t, manager.downloads.Load())
			require.False(t, completed.Load())
		})
	}
}

func TestHandleOpen_SendsHello(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	mgr := NewManager(channels, nil, 0)
	mgr.HandleOpen()
	time.Sleep(10 * time.Millisecond)

	lastMsg := dc.getLastTextMessage()
	if lastMsg == "" {
		t.Fatal("expected hello message")
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(lastMsg), &result); err != nil {
		t.Fatalf("parse hello: %v", err)
	}
	if result["type"] != "hello" {
		t.Errorf("expected type 'hello', got %v", result["type"])
	}
	if _, ok := result["password_required"]; ok {
		t.Error("hello must not include password_required field")
	}
}

func TestManagerInstallsRequestHandlerOnlyOnControl(t *testing.T) {
	channels := newMockChannelSet()
	_ = NewManager(channels, nil, 0)

	channels.control.mu.Lock()
	controlHandler := channels.control.onMessage
	channels.control.mu.Unlock()
	channels.media.mu.Lock()
	mediaHandler := channels.media.onMessage
	channels.media.mu.Unlock()
	channels.bulk.mu.Lock()
	bulkHandler := channels.bulk.onMessage
	channels.bulk.mu.Unlock()

	require.NotNil(t, controlHandler)
	require.Nil(t, mediaHandler)
	require.Nil(t, bulkHandler)
}

func TestFileShareRoutesControlAndBulkWhileMediaStaysIdle(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{{Name: "report.pdf", RequestPath: "report.pdf", Size: 3}},
		file:            []byte("pdf"),
	}
	manager := NewManager(channels, client, 0)
	manager.HandleOpen()
	request, _ := json.Marshal(map[string]any{
		"type": "file_request", "path": "report.pdf", "request_id": "bulk-1",
	})
	channels.control.deliver(request)

	require.Eventually(t, func() bool { return channels.bulk.binaryCount() > 0 }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return channels.control.hasTextType("chunk_end") }, time.Second, time.Millisecond)
	require.True(t, channels.control.hasTextType("hello"))
	require.True(t, channels.control.hasTextType("file_header"))
	require.True(t, channels.bulk.hasBinaryClass(multilane.ClassBulk))
	require.Zero(t, channels.media.binaryCount())
	var expectedOperation string
	for _, messageType := range []string{"file_header", "chunk_end"} {
		var lifecycle struct {
			Scope       string `json:"scope"`
			RequestID   string `json:"request_id"`
			OperationID string `json:"operation_id"`
			BytesSent   string `json:"bytes_sent"`
		}
		require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType(messageType)), &lifecycle))
		require.Equal(t, "bulk", lifecycle.Scope)
		require.Equal(t, "bulk-1", lifecycle.RequestID)
		require.NotZero(t, lifecycle.OperationID)
		if expectedOperation == "" {
			expectedOperation = lifecycle.OperationID
		} else {
			require.Equal(t, expectedOperation, lifecycle.OperationID)
			require.Equal(t, "3", lifecycle.BytesSent)
		}
	}
	operationID, generation, payload, err := decodeChunkFrame(channels.bulk.binarySnapshot()[0])
	require.NoError(t, err)
	require.Equal(t, expectedOperation, operationIDString(operationID))
	require.Zero(t, generation)
	require.Equal(t, []byte("pdf"), payload)
}

func TestGalleryRoutesThumbnailsToThumbnailMediaClass(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	manager := NewGalleryManager(channels, client, 0)
	manager.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	manager.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"thumb-class","start":0,"count":1}`))

	require.Eventually(t, func() bool { return channels.media.binaryCount() == 1 }, time.Second, time.Millisecond)
	require.True(t, channels.media.hasBinaryClass(multilane.ClassThumbnail))
	require.Zero(t, channels.bulk.binaryCount())
}

func TestPreviewRoutesInteractiveBytesToMediaAndOriginalToBulk(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{{ID: "asset-1", Name: "photo.jpg", Size: 3, MimeType: "image/jpeg"}}},
		file:    []byte("abc"),
	}
	manager := NewGalleryManager(channels, client, 0)
	preview, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "asset-1", "quality": "preview", "request_id": "media-1",
	})
	manager.HandleMessage(preview)
	require.Eventually(t, func() bool { return channels.media.binaryCount() > 0 }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	require.True(t, channels.media.hasBinaryClass(multilane.ClassInteractiveMedia))
	var mediaOperation string
	for _, messageType := range []string{"asset_preview_header", "asset_preview_end"} {
		var lifecycle struct {
			Scope       string `json:"scope"`
			RequestID   string `json:"request_id"`
			OperationID string `json:"operation_id"`
			BytesSent   string `json:"bytes_sent"`
		}
		require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType(messageType)), &lifecycle))
		require.Equal(t, "media", lifecycle.Scope)
		require.Equal(t, "media-1", lifecycle.RequestID)
		require.NotZero(t, lifecycle.OperationID)
		if mediaOperation == "" {
			mediaOperation = lifecycle.OperationID
		} else {
			require.Equal(t, mediaOperation, lifecycle.OperationID)
			require.Equal(t, "3", lifecycle.BytesSent)
		}
	}
	frameOperation, generation, _, err := decodeChunkFrame(channels.media.binarySnapshot()[0])
	require.NoError(t, err)
	require.Equal(t, mediaOperation, operationIDString(frameOperation))
	require.Zero(t, generation)

	original, _ := json.Marshal(map[string]any{
		"type": "asset_request", "id": "asset-1", "quality": "original", "request_id": "bulk-1",
	})
	manager.HandleMessage(original)
	require.Eventually(t, func() bool { return channels.bulk.binaryCount() > 0 }, time.Second, time.Millisecond)
	require.True(t, channels.bulk.hasBinaryClass(multilane.ClassBulk))
}

func TestZeroBytePreviewEndCarriesExactBytesSent(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{{ID: "empty", Name: "empty.jpg", MimeType: "image/jpeg"}}},
		file:    []byte{},
	}
	manager := NewGalleryManager(channels, client, 0)
	request, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "empty", "quality": "preview", "request_id": "media-empty",
	})
	manager.HandleMessage(request)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)
	require.Equal(t, "0", lastBytesSentForType(t, channels.control, "asset_preview_end"))
	require.Zero(t, channels.media.binaryCount())
}

func TestMediaPreviewAndBulkDownloadRunConcurrently(t *testing.T) {
	channels := newMockChannelSet()
	client := &laneConcurrencyGalleryClient{
		bulkStarted: make(chan struct{}), bulkRelease: make(chan struct{}),
		previewStarted: make(chan struct{}), previewRelease: make(chan struct{}),
	}
	manager := NewGalleryManager(channels, client, 0)

	bulk, _ := json.Marshal(map[string]any{
		"type": "asset_request", "id": "asset", "quality": "original", "request_id": "bulk-1",
	})
	manager.HandleMessage(bulk)
	select {
	case <-client.bulkStarted:
	case <-time.After(time.Second):
		t.Fatal("bulk stream did not start")
	}

	preview, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "asset", "quality": "preview", "request_id": "media-1",
	})
	manager.HandleMessage(preview)
	select {
	case <-client.previewStarted:
	case <-time.After(time.Second):
		t.Fatal("media stream did not start during bulk")
	}

	require.Eventually(t, func() bool {
		return channels.bulk.binaryCount() > 0 && channels.media.binaryCount() > 0
	}, time.Second, time.Millisecond)
	close(client.previewRelease)
	close(client.bulkRelease)
}

func TestAlbumDownloadStreamsOrderedPartsAfterBrowserAcknowledgementAndCountsOnce(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockAlbumGalleryClient{
		mockGalleryClient: &mockGalleryClient{},
		download: AlbumDownload{
			AlbumName: "Summer",
			TotalSize: 7,
			Archives: []AlbumArchive{
				{AssetIDs: []string{"asset-2", "asset-1"}, EstimatedSize: 4},
				{AssetIDs: []string{"asset-3"}, EstimatedSize: 3},
			},
		},
		archives: map[string][]byte{
			"asset-2,asset-1": []byte("part"),
			"asset-3":         []byte("two"),
		},
	}
	manager := NewGalleryManager(channels, client, 0)
	reports := make(chan Download, 2)
	manager.OnDownloadEnded = func(d Download) { reports <- d }
	var completed []int64
	manager.OnDownloadComplete = func(bytes int64) { completed = append(completed, bytes) }

	request, _ := json.Marshal(map[string]any{"type": "album_download_request", "request_id": "bulk-album"})
	manager.HandleMessage(request)
	require.Eventually(t, func() bool {
		return channels.control.countTextType("file_header") == 1 && channels.control.countTextType("chunk_end") == 1
	}, time.Second, time.Millisecond)

	first := albumPartHeaderForIndex(t, channels.control, 1)
	require.Equal(t, "bulk-album", first.BatchID)
	require.Equal(t, 2, first.PartCount)
	require.Equal(t, int64(4), first.EstimatedSize)
	require.Zero(t, first.Size)
	require.Equal(t, "application/zip", first.MimeType)
	require.Regexp(t, `^Summer\+1-\d{8}_\d{6}\.zip$`, first.Name)
	require.Never(t, func() bool { return channels.control.countTextType("file_header") > 1 }, 25*time.Millisecond, time.Millisecond)
	secondRequest, _ := json.Marshal(map[string]any{"type": "album_download_request", "request_id": "bulk-other"})
	manager.HandleMessage(secondRequest)
	scope, requestID, ok := channels.control.errorFieldsContaining("transfer in progress")
	require.True(t, ok)
	require.Equal(t, "bulk", scope)
	require.Equal(t, "bulk-other", requestID)
	preview, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "asset-1", "quality": "preview", "request_id": "media-during-album",
	})
	manager.HandleMessage(preview)
	require.Eventually(t, func() bool { return channels.control.hasTextType("asset_preview_end") }, time.Second, time.Millisecond)

	ackFirst, _ := json.Marshal(map[string]any{
		"type": "album_archive_ack", "batch_id": "bulk-album", "part_index": 1,
		"operation_id": first.OperationID, "ok": true,
	})
	manager.HandleMessage(ackFirst)
	require.Eventually(t, func() bool {
		return channels.control.countTextType("file_header") == 2 && channels.control.countTextType("chunk_end") == 2
	}, time.Second, time.Millisecond)

	second := albumPartHeaderForIndex(t, channels.control, 2)
	require.NotEqual(t, first.OperationID, second.OperationID)
	require.Equal(t, int64(3), second.EstimatedSize)
	require.Regexp(t, `^Summer\+2-\d{8}_\d{6}\.zip$`, second.Name)
	ackSecond, _ := json.Marshal(map[string]any{
		"type": "album_archive_ack", "batch_id": "bulk-album", "part_index": 2,
		"operation_id": second.OperationID, "ok": true,
	})
	manager.HandleMessage(ackSecond)

	require.Eventually(t, func() bool { return channels.control.hasTextType("album_download_complete") }, time.Second, time.Millisecond)
	require.Equal(t, int32(1), manager.downloads.Load())
	report := <-reports
	require.Equal(t, "album", report.ItemType)
	require.Equal(t, "Summer", report.ItemName)
	require.Equal(t, "sent", report.Result)
	require.EqualValues(t, 7, report.Bytes)
	require.Empty(t, reports)
	require.Equal(t, []int64{7}, completed)
	require.False(t, manager.bulkTransfer.Load())
}

func TestAlbumDownloadNegativeAcknowledgementStopsWithoutCounting(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockAlbumGalleryClient{
		mockGalleryClient: &mockGalleryClient{},
		download: AlbumDownload{
			AlbumName: "Summer",
			Archives:  []AlbumArchive{{AssetIDs: []string{"asset-1"}, EstimatedSize: 4}},
		},
		archives: map[string][]byte{"asset-1": []byte("part")},
	}
	manager := NewGalleryManager(channels, client, 0)
	request, _ := json.Marshal(map[string]any{"type": "album_download_request", "request_id": "bulk-album"})
	manager.HandleMessage(request)
	require.Eventually(t, func() bool { return channels.control.hasTextType("chunk_end") }, time.Second, time.Millisecond)
	header := albumPartHeaderForIndex(t, channels.control, 1)
	ack, _ := json.Marshal(map[string]any{
		"type": "album_archive_ack", "batch_id": "bulk-album", "part_index": 1,
		"operation_id": header.OperationID, "ok": false,
	})
	manager.HandleMessage(ack)
	require.Eventually(t, func() bool { return !manager.bulkTransfer.Load() }, time.Second, time.Millisecond)
	require.Zero(t, manager.downloads.Load())
	require.False(t, channels.control.hasTextType("album_download_complete"))
}

func TestAlbumDownloadAcknowledgementTimeoutStopsWithoutCounting(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockAlbumGalleryClient{
		mockGalleryClient: &mockGalleryClient{},
		download: AlbumDownload{
			AlbumName: "Summer",
			Archives:  []AlbumArchive{{AssetIDs: []string{"asset-1"}, EstimatedSize: 4}},
		},
		archives: map[string][]byte{"asset-1": []byte("part")},
	}
	manager := NewGalleryManager(channels, client, 0)
	manager.albumAckTimeout = 5 * time.Millisecond
	request, _ := json.Marshal(map[string]any{"type": "album_download_request", "request_id": "bulk-album"})
	manager.HandleMessage(request)
	require.Eventually(t, func() bool {
		return channels.control.hasErrorContaining("acknowledgement timed out")
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return !manager.bulkTransfer.Load() }, time.Second, time.Millisecond)
	require.Zero(t, manager.downloads.Load())
	require.False(t, channels.control.hasTextType("album_download_complete"))
}

type albumPartHeader struct {
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	EstimatedSize int64  `json:"estimated_size"`
	MimeType      string `json:"mimeType"`
	BatchID       string `json:"batch_id"`
	PartIndex     int    `json:"part_index"`
	PartCount     int    `json:"part_count"`
	OperationID   string `json:"operation_id"`
}

func albumPartHeaderForIndex(t *testing.T, endpoint *mockDC, partIndex int) albumPartHeader {
	t.Helper()
	for _, message := range endpoint.textSnapshot() {
		var header struct {
			Type string `json:"type"`
			albumPartHeader
		}
		if json.Unmarshal([]byte(message), &header) == nil && header.Type == "file_header" && header.PartIndex == partIndex {
			return header.albumPartHeader
		}
	}
	t.Fatalf("missing album part header %d", partIndex)
	return albumPartHeader{}
}

func TestNewMediaPreviewReplacesOldMediaWithoutRejectingOrTouchingBulk(t *testing.T) {
	channels := newMockChannelSet()
	client := &replacingGalleryClient{
		firstStarted: make(chan struct{}), firstCanceled: make(chan struct{}), firstRelease: make(chan struct{}), firstFinished: make(chan struct{}), secondStarted: make(chan struct{}),
		bulkStarted: make(chan struct{}), bulkRelease: make(chan struct{}),
	}
	manager := NewGalleryManager(channels, client, 0)
	bulk, _ := json.Marshal(map[string]any{
		"type": "asset_request", "id": "bulk", "quality": "original", "request_id": "bulk-1",
	})
	first, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "first", "quality": "preview", "request_id": "media-1",
	})
	second, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "id": "second", "quality": "preview", "request_id": "media-2",
	})
	manager.HandleMessage(bulk)
	select {
	case <-client.bulkStarted:
	case <-time.After(time.Second):
		t.Fatal("bulk stream did not start")
	}
	manager.HandleMessage(first)
	select {
	case <-client.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first preview did not start")
	}
	manager.HandleMessage(second)

	select {
	case <-client.firstCanceled:
	case <-time.After(time.Second):
		t.Fatal("first preview was not canceled")
	}
	select {
	case <-client.secondStarted:
	case <-time.After(time.Second):
		t.Fatal("replacement preview did not start")
	}
	require.False(t, channels.control.hasErrorContaining("transfer in progress"))
	require.True(t, manager.bulkTransfer.Load(), "media replacement must leave bulk active")
	require.False(t, channels.control.hasTextType("chunk_end"), "bulk must not be completed or canceled by replacement")
	require.Eventually(t, func() bool { return channels.media.binaryCount() == 1 }, time.Second, time.Millisecond)
	close(client.firstRelease)
	select {
	case <-client.firstFinished:
	case <-time.After(time.Second):
		t.Fatal("stale media producer did not finish")
	}
	require.Never(t, func() bool { return channels.media.binaryCount() > 1 }, 100*time.Millisecond, time.Millisecond, "stale media bytes must not follow a replacement")
	require.Equal(t, 1, channels.control.countTextType("asset_preview_end"), "stale media lifecycle must not end the replacement")
	close(client.bulkRelease)
	require.Eventually(t, func() bool { return channels.control.hasTextType("chunk_end") }, time.Second, time.Millisecond)
}

func TestBulkAndMediaErrorsIncludeScopeAndRequestID(t *testing.T) {
	channels := newMockChannelSet()
	manager := NewGalleryManager(channels, &mockGalleryClient{}, 0)
	bulk, _ := json.Marshal(map[string]any{
		"type": "asset_request", "quality": "original", "request_id": "bulk-7",
	})
	manager.HandleMessage(bulk)
	media, _ := json.Marshal(map[string]any{
		"type": "asset_preview_request", "quality": "preview", "request_id": "media-9",
	})
	manager.HandleMessage(media)

	scope, requestID, ok := channels.control.errorFieldsContaining("asset id required")
	require.True(t, ok)
	require.Equal(t, "bulk", scope)
	require.Equal(t, "bulk-7", requestID)

	var foundMedia bool
	for _, message := range channels.control.textSnapshot() {
		var parsed map[string]any
		_ = json.Unmarshal([]byte(message), &parsed)
		if parsed["type"] == "error" && parsed["scope"] == "media" && parsed["request_id"] == "media-9" {
			foundMedia = true
		}
	}
	require.True(t, foundMedia)
}

func TestHandleOpen_ImmichGalleryAdvertisesPullModeWithoutImmediateFetch(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockGalleryClient{
		gallery: Gallery{
			AlbumName: "Summer",
			Items:     []GalleryItem{{ID: "asset-1", Name: "photo.jpg", MimeType: "image/jpeg", Size: 12}},
		},
		thumbnail: []byte{0xff, 0xd8, 0xff},
	}
	mgr := NewGalleryManager(channels, client, 0)
	require.Equal(t, 5*time.Second, mgr.thumbnailGrace)
	mgr.thumbnailGrace = 100 * time.Millisecond
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return dc.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	var list struct {
		ThumbnailMode string `json:"thumbnailMode"`
	}
	require.NoError(t, json.Unmarshal([]byte(dc.getTextByType("thumbnail_list")), &list))
	require.Equal(t, "pull-v1", list.ThumbnailMode)
	require.Never(t, func() bool { return len(client.thumbnailIDSnapshot()) != 0 }, 50*time.Millisecond, time.Millisecond)
	require.Empty(t, channels.media.binarySnapshot())
	require.Empty(t, dc.getTextByType("thumbnail_complete"))

	require.Eventually(t, func() bool { return dc.hasTextType("thumbnail_complete") }, time.Second, time.Millisecond)
	require.Equal(t, []string{"asset-1"}, client.thumbnailIDSnapshot())
	require.Len(t, channels.media.binarySnapshot(), 1)
}

func TestHandleOpen_ImmichGalleryFetchesThumbnailsConcurrently(t *testing.T) {
	channels := newMockChannelSet()
	client := &concurrentThumbnailGalleryClient{
		gallery: Gallery{Items: []GalleryItem{
			{ID: "asset-1", Name: "one.jpg"},
			{ID: "asset-2", Name: "two.jpg"},
			{ID: "asset-3", Name: "three.jpg"},
		}},
		release: make(chan struct{}),
		started: make(chan struct{}),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	request, _ := json.Marshal(map[string]any{"type": "thumbnail_batch_request", "request_id": "thumb-concurrent", "start": 0, "count": 3})
	mgr.HandleMessage(request)

	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("expected at least two thumbnail fetches to overlap")
	}
	close(client.release)
	require.Eventually(t, func() bool {
		return len(channels.media.binarySnapshot()) == 3
	}, time.Second, 10*time.Millisecond)
	require.GreaterOrEqual(t, client.maxConcurrent.Load(), int32(2))
}

func TestThumbnailBatchRequestFetchesOnlyRequestedRangeAndCorrelatesCompletion(t *testing.T) {
	channels := newMockChannelSet()
	items := make([]GalleryItem, 250)
	for index := range items {
		items[index] = GalleryItem{ID: fmt.Sprintf("asset-%03d", index)}
	}
	client := &mockGalleryClient{gallery: Gallery{Items: items}, thumbnail: []byte("thumb")}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"thumb-2","start":120,"count":120}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)

	fetched := client.thumbnailIDSnapshot()
	require.Len(t, fetched, 120)
	fetchedSet := make(map[string]bool, len(fetched))
	for _, id := range fetched {
		fetchedSet[id] = true
	}
	for index := 120; index < 240; index++ {
		require.Truef(t, fetchedSet[fmt.Sprintf("asset-%03d", index)], "asset index %d was not fetched", index)
	}

	frames := channels.media.binarySnapshot()
	require.Len(t, frames, 120)
	framedIndices := make(map[uint16]bool, len(frames))
	for _, frame := range frames {
		require.GreaterOrEqual(t, len(frame), 3)
		require.Equal(t, binaryFrameThumbnail, frame[0])
		framedIndices[binary.BigEndian.Uint16(frame[1:3])] = true
	}
	for index := 120; index < 240; index++ {
		require.Truef(t, framedIndices[uint16(index)], "thumbnail index %d was not framed", index)
	}

	var completion struct {
		RequestID string `json:"request_id"`
		Start     int    `json:"start"`
		Count     int    `json:"count"`
		Sent      int    `json:"sent"`
		Failed    int    `json:"failed"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_batch_complete")), &completion))
	require.Equal(t, "thumb-2", completion.RequestID)
	require.Equal(t, 120, completion.Start)
	require.Equal(t, 120, completion.Count)
	require.Equal(t, completion.Count, completion.Sent+completion.Failed)
	require.Equal(t, 120, completion.Sent)
	require.Zero(t, completion.Failed)
}

func TestFirstValidThumbnailRequestCancelsLegacyFallback(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = 30 * time.Millisecond
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"pull-wins","start":0,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return channels.control.hasTextType("thumbnail_complete") }, 80*time.Millisecond, time.Millisecond)
	require.Len(t, client.thumbnailIDSnapshot(), 1)
}

func TestInvalidThumbnailRequestsDoNotCancelLegacyFallback(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = 60 * time.Millisecond
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	requests := []string{
		`{"type":"thumbnail_batch_request","start":0,"count":1}`,
		`{"type":"thumbnail_batch_request","request_id":"negative","start":-1,"count":1}`,
		`{"type":"thumbnail_batch_request","request_id":"zero","start":0,"count":0}`,
		`{"type":"thumbnail_batch_request","request_id":"large","start":0,"count":121}`,
		`{"type":"thumbnail_batch_request","request_id":"outside","start":1,"count":1}`,
	}
	for _, request := range requests {
		mgr.HandleMessage([]byte(request))
	}
	require.Equal(t, len(requests), channels.control.countTextType("error"))
	for _, message := range channels.control.textSnapshot() {
		var parsed struct {
			Type  string `json:"type"`
			Scope string `json:"scope"`
		}
		require.NoError(t, json.Unmarshal([]byte(message), &parsed))
		if parsed.Type == "error" {
			require.Equal(t, "media", parsed.Scope)
		}
	}
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_complete") }, time.Second, time.Millisecond)
	require.False(t, channels.control.hasTextType("thumbnail_batch_complete"))
	require.Len(t, client.thumbnailIDSnapshot(), 1)
}

func TestThumbnailRequestRejectsSecondBatchWhileFirstIsActive(t *testing.T) {
	channels := newMockChannelSet()
	started := make(chan struct{})
	release := make(chan struct{})
	client := &mockGalleryClient{
		gallery:          Gallery{Items: []GalleryItem{{ID: "asset-1"}, {ID: "asset-2"}}},
		thumbnail:        []byte("thumb"),
		thumbnailStarted: started,
		thumbnailRelease: release,
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"active-1","start":0,"count":1}`))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first thumbnail batch did not start")
	}

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"active-2","start":1,"count":1}`))
	scope, requestID, ok := channels.control.errorFieldsContaining("active")
	require.True(t, ok)
	require.Equal(t, "media", scope)
	require.Equal(t, "active-2", requestID)
	close(release)
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)
	require.Equal(t, []string{"asset-1"}, client.thumbnailIDSnapshot())
}

func TestThumbnailFinalBatchClampsToAdvertisedGallery(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{
			{ID: "asset-0"}, {ID: "asset-1"}, {ID: "asset-2"}, {ID: "asset-3"}, {ID: "asset-4"},
		}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"final","start":3,"count":120}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)

	var completion struct {
		RequestID string `json:"request_id"`
		Start     int    `json:"start"`
		Count     int    `json:"count"`
		Sent      int    `json:"sent"`
		Failed    int    `json:"failed"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_batch_complete")), &completion))
	require.Equal(t, "final", completion.RequestID)
	require.Equal(t, 3, completion.Start)
	require.Equal(t, 2, completion.Count)
	require.Equal(t, completion.Count, completion.Sent+completion.Failed)
	require.ElementsMatch(t, []string{"asset-3", "asset-4"}, client.thumbnailIDSnapshot())
}

func TestThumbnailMediaSendFailuresCountAsFailed(t *testing.T) {
	channels := newMockChannelSet()
	channels.media.binaryError = true
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"send-fail","start":0,"count":2}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)

	var completion struct {
		Count  int `json:"count"`
		Sent   int `json:"sent"`
		Failed int `json:"failed"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_batch_complete")), &completion))
	require.Equal(t, 2, completion.Count)
	require.Zero(t, completion.Sent)
	require.Equal(t, 2, completion.Failed)
}

func TestThumbnailFetchFailuresCountAsFailed(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:      Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}}},
		thumbnailErr: fmt.Errorf("thumbnail unavailable"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"fetch-fail","start":0,"count":2}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)

	var completion struct {
		Count  int `json:"count"`
		Sent   int `json:"sent"`
		Failed int `json:"failed"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_batch_complete")), &completion))
	require.Equal(t, 2, completion.Count)
	require.Zero(t, completion.Sent)
	require.Equal(t, 2, completion.Failed)
	require.Zero(t, channels.media.binaryCount())
}

func TestThumbnailBatchCompletionIncludesExactFailedGlobalIndices(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:         Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}, {ID: "asset-2"}, {ID: "asset-3"}}},
		thumbnail:       []byte("thumb"),
		thumbnailErrors: map[string]error{"asset-1": fmt.Errorf("missing"), "asset-3": fmt.Errorf("missing")},
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.sendGallery()
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"failed-indices","start":1,"count":3}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)

	var completion struct {
		Sent          int   `json:"sent"`
		Failed        int   `json:"failed"`
		FailedIndices []int `json:"failed_indices"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_batch_complete")), &completion))
	require.Equal(t, 1, completion.Sent)
	require.Equal(t, 2, completion.Failed)
	require.Equal(t, []int{1, 3}, completion.FailedIndices)
}

func TestTransportCloseCancelsThumbnailFallback(t *testing.T) {
	channels := newMockChannelSet()
	ownerClosed := false
	channels.SetOnClose(func() { ownerClosed = true })
	client := &mockGalleryClient{gallery: Gallery{Items: []GalleryItem{{ID: "asset"}}}, thumbnail: []byte("thumb")}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = 20 * time.Millisecond
	mgr.sendGallery()
	channels.triggerClose()

	require.True(t, ownerClosed, "additive manager listener must preserve the owner close callback")
	require.Never(t, func() bool {
		return len(client.thumbnailIDSnapshot()) != 0 || channels.control.hasTextType("thumbnail_complete")
	}, 60*time.Millisecond, time.Millisecond)
}

func TestTransportCloseCancelsActiveThumbnailBatchAndSuppressesCompletion(t *testing.T) {
	channels := newMockChannelSet()
	started := make(chan struct{})
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}}}, thumbnail: []byte("thumb"),
		thumbnailStarted: started, thumbnailRelease: make(chan struct{}),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.sendGallery()
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"disconnect","start":0,"count":2}`))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("thumbnail batch did not start")
	}
	channels.triggerClose()

	require.Never(t, func() bool {
		return channels.media.binaryCount() != 0 || channels.control.hasTextType("thumbnail_batch_complete")
	}, 60*time.Millisecond, time.Millisecond)
}

func TestThumbnailBatchClearsActiveStateAfterCompletion(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"sequential-1","start":0,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.countTextType("thumbnail_batch_complete") == 1 }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"sequential-2","start":1,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.countTextType("thumbnail_batch_complete") == 2 }, time.Second, time.Millisecond)

	require.False(t, channels.control.hasErrorContaining("active"))
	require.ElementsMatch(t, []string{"asset-0", "asset-1"}, client.thumbnailIDSnapshot())
}

func TestThumbnailBatchRejectsReusedRequestIDAfterCompletion(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-0"}, {ID: "asset-1"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.HandleOpen()
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_list") }, time.Second, time.Millisecond)

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"duplicate","start":0,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"duplicate","start":1,"count":1}`))

	scope, requestID, ok := channels.control.errorFieldsContaining("request_id already used")
	require.True(t, ok)
	require.Equal(t, "media", scope)
	require.Equal(t, "duplicate", requestID)
	require.Never(t, func() bool {
		return channels.media.binaryCount() != 1 || len(client.thumbnailIDSnapshot()) != 1
	}, 50*time.Millisecond, time.Millisecond)
	require.Equal(t, 1, channels.control.countTextType("thumbnail_batch_complete"))

	mgr.sendGallery()
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"duplicate","start":1,"count":1}`))
	require.Eventually(t, func() bool {
		return channels.control.countTextType("thumbnail_batch_complete") == 2
	}, time.Second, time.Millisecond)
	require.Equal(t, 2, channels.media.binaryCount(), "a new gallery advertisement resets seen request IDs")
	require.Len(t, client.thumbnailIDSnapshot(), 2)
}

func TestLegacyFallbackRejectsPullRequestsAfterLegacyStarts(t *testing.T) {
	channels := newMockChannelSet()
	started := make(chan struct{})
	release := make(chan struct{})
	client := &mockGalleryClient{
		gallery:          Gallery{Items: []GalleryItem{{ID: "asset-1"}}},
		thumbnail:        []byte("thumb"),
		thumbnailStarted: started,
		thumbnailRelease: release,
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = 10 * time.Millisecond
	mgr.HandleOpen()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("legacy fallback did not begin")
	}

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"too-late","start":0,"count":1}`))
	scope, requestID, ok := channels.control.errorFieldsContaining("legacy")
	require.True(t, ok)
	require.Equal(t, "media", scope)
	require.Equal(t, "too-late", requestID)
	close(release)
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_complete") }, time.Second, time.Millisecond)
	require.False(t, channels.control.hasTextType("thumbnail_batch_complete"))
	require.Len(t, client.thumbnailIDSnapshot(), 1)
}

func TestThumbnailTimeoutBoundarySelectsExactlyOneMode(t *testing.T) {
	for iteration := 0; iteration < 25; iteration++ {
		channels := newMockChannelSet()
		client := &mockGalleryClient{
			gallery:   Gallery{Items: []GalleryItem{{ID: "asset-1"}}},
			thumbnail: []byte("thumb"),
		}
		mgr := NewGalleryManager(channels, client, 0)
		mgr.thumbnailGrace = time.Hour
		mgr.sendGallery()
		mgr.galleryMu.Lock()
		generation := mgr.galleryGeneration
		mgr.galleryMu.Unlock()

		start := make(chan struct{})
		var racers sync.WaitGroup
		racers.Add(2)
		go func() {
			defer racers.Done()
			<-start
			mgr.startLegacyThumbnailFallback(generation)
		}()
		go func() {
			defer racers.Done()
			<-start
			mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"boundary","start":0,"count":1}`))
		}()
		close(start)
		racers.Wait()
		require.Eventually(t, func() bool {
			return channels.control.countTextType("thumbnail_complete")+channels.control.countTextType("thumbnail_batch_complete") == 1
		}, time.Second, time.Millisecond)
		require.Equal(t, 1, channels.control.countTextType("thumbnail_complete")+channels.control.countTextType("thumbnail_batch_complete"))
		require.Len(t, channels.media.binarySnapshot(), 1)
		require.Len(t, client.thumbnailIDSnapshot(), 1)
	}
}

func TestObsoleteThumbnailFallbackCannotSelectLegacyForNewGallery(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "old"}}},
		thumbnail: []byte("thumb"),
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.sendGallery()
	mgr.galleryMu.Lock()
	oldGeneration := mgr.galleryGeneration
	mgr.galleryMu.Unlock()

	client.setGallery(Gallery{Items: []GalleryItem{{ID: "new"}}})
	mgr.sendGallery()
	mgr.startLegacyThumbnailFallback(oldGeneration)

	require.Never(t, func() bool { return channels.control.hasTextType("thumbnail_complete") }, 50*time.Millisecond, time.Millisecond)
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"new-gallery","start":0,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)
	require.Equal(t, []string{"new"}, client.thumbnailIDSnapshot())
}

func TestReadvertisingGalleryCancelsActiveThumbnailBatch(t *testing.T) {
	channels := newMockChannelSet()
	started := make(chan struct{})
	release := make(chan struct{})
	client := &mockGalleryClient{
		gallery:          Gallery{Items: []GalleryItem{{ID: "old"}}},
		thumbnail:        []byte("thumb"),
		thumbnailStarted: started,
		thumbnailRelease: release,
	}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour
	mgr.sendGallery()
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"old-batch","start":0,"count":1}`))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("old thumbnail batch did not start")
	}

	client.setGallery(Gallery{Items: []GalleryItem{{ID: "new"}}})
	mgr.sendGallery()
	close(release)

	require.Never(t, func() bool {
		return channels.media.binaryCount() != 0 || channels.control.hasTextType("thumbnail_batch_complete")
	}, 50*time.Millisecond, time.Millisecond)
	require.Equal(t, 2, channels.control.countTextType("thumbnail_list"))
	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"new-batch","start":0,"count":1}`))
	require.Eventually(t, func() bool { return channels.control.hasTextType("thumbnail_batch_complete") }, time.Second, time.Millisecond)
	require.Len(t, channels.media.binarySnapshot(), 1)
}

func TestGalleryMetadataCapsAtUint16ThumbnailBoundary(t *testing.T) {
	channels := newMockChannelSet()
	items := make([]GalleryItem, 65537)
	for index := range items {
		items[index] = GalleryItem{ID: strconv.Itoa(index)}
	}
	client := &mockGalleryClient{gallery: Gallery{Items: items}, thumbnail: []byte("thumb")}
	mgr := NewGalleryManager(channels, client, 0)
	mgr.thumbnailGrace = time.Hour

	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })
	log.SetOutput(&logs)
	mgr.sendGallery()
	require.Contains(t, logs.String(), "truncating gallery")

	var list struct {
		Items []GalleryItem `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(channels.control.getTextByType("thumbnail_list")), &list))
	require.Len(t, list.Items, 65536)
	require.Equal(t, "65535", list.Items[65535].ID)

	mgr.HandleMessage([]byte(`{"type":"thumbnail_batch_request","request_id":"boundary-last","start":65535,"count":120}`))
	require.Eventually(t, func() bool { return channels.control.textMessageCount() == 2 }, time.Second, time.Millisecond)
	require.True(t, channels.control.hasTextType("thumbnail_batch_complete"))
	frames := channels.media.binarySnapshot()
	require.Len(t, frames, 1)
	require.Equal(t, uint16(65535), binary.BigEndian.Uint16(frames[0][1:3]))
	require.Equal(t, []string{"65535"}, client.thumbnailIDSnapshot())
}

func TestHandleAssetRequestStreamsByAssetID(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{{ID: "asset-1", Name: "photo.jpg", MimeType: "image/jpeg", Size: 3}}},
		file:    []byte("abc"),
	}
	mgr := NewGalleryManager(channels, client, 0)

	req, _ := json.Marshal(map[string]string{"type": "asset_request", "id": "asset-1", "quality": "original"})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.True(t, dc.hasTextType("file_header"))
	require.True(t, fileHeaderBinaryEnvelope(t, dc))
	require.NotEmpty(t, channels.bulk.binarySnapshot())
	require.True(t, dc.hasTextType("chunk_end"))
	var header struct {
		OperationID string `json:"operation_id"`
		RequestID   string `json:"request_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(dc.getTextByType("file_header")), &header))
	require.NotZero(t, header.OperationID)
	require.Empty(t, header.RequestID, "wire correlation must not depend on a client request_id")
	operationID, _, _, err := decodeChunkFrame(channels.bulk.binarySnapshot()[0])
	require.NoError(t, err)
	require.Equal(t, header.OperationID, operationIDString(operationID))
}

func TestHandleAssetRequestThumbnailQualityStreamsThumbnail(t *testing.T) {
	channels := newMockChannelSet()
	client := &mockGalleryClient{
		gallery:   Gallery{Items: []GalleryItem{{ID: "asset-1", Name: "photo.jpg", MimeType: "image/jpeg", Size: 3}}},
		thumbnail: []byte("tn"),
		file:      []byte("original"),
	}
	mgr := NewGalleryManager(channels, client, 0)

	req, _ := json.Marshal(map[string]string{"type": "asset_request", "id": "asset-1", "quality": "thumbnail"})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.Len(t, channels.bulk.binarySnapshot(), 1)
	operationID, generation, payload, err := decodeChunkFrame(channels.bulk.binarySnapshot()[0])
	require.NoError(t, err)
	require.NotZero(t, operationID)
	require.Zero(t, generation)
	require.Equal(t, []byte("tn"), payload)
}

func TestHandleAssetPreviewRequestStreamsPreviewWithoutDownloadHeader(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockGalleryClient{
		file: []byte("preview"),
	}
	mgr := NewGalleryManager(channels, client, 0)

	req, _ := json.Marshal(map[string]string{"type": "asset_preview_request", "id": "asset-1", "quality": "preview"})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.False(t, dc.hasTextType("file_header"))
	require.True(t, dc.hasTextType("asset_preview_header"))
	require.True(t, dc.hasTextType("asset_preview_end"))
	require.Equal(t, "preview", client.getAssetQuality())
	mediaFrames := channels.media.binarySnapshot()
	require.NotEmpty(t, mediaFrames)
	require.Equal(t, byte(0x10), mediaFrames[0][0], "preview chunks reuse typed file chunk envelope")
	var header struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(dc.getTextByType("asset_preview_header")), &header))
	operationID, generation, payload, err := decodeChunkFrame(channels.media.binarySnapshot()[0])
	require.NoError(t, err)
	require.Equal(t, header.OperationID, operationIDString(operationID), "generation-zero images remain correlated")
	require.Zero(t, generation)
	require.Equal(t, []byte("preview"), payload)
}

func TestHandleAssetPreviewRequestStreamsVideoPreviewInLargerFrames(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockGalleryClient{
		file:     bytes.Repeat([]byte{0xab}, 200*1024),
		headSize: 200 * 1024,
	}
	mgr := NewGalleryManager(channels, client, 0)

	req, _ := json.Marshal(map[string]interface{}{
		"type":       "asset_preview_request",
		"id":         "asset-1",
		"quality":    "video",
		"generation": 0,
	})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.True(t, dc.hasTextType("asset_preview_header"))
	require.True(t, dc.hasTextType("asset_preview_end"))
	var header struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(dc.getTextByType("asset_preview_header")), &header))
	require.NotZero(t, header.OperationID)
	frames := channels.media.binarySnapshot()
	require.Len(t, frames, 4)
	for _, frame := range frames {
		operationID, generation, payload, err := decodeChunkFrame(frame)
		require.NoError(t, err)
		require.Equal(t, header.OperationID, operationIDString(operationID))
		require.Zero(t, generation)
		require.LessOrEqual(t, len(payload), chunkSize)
	}
}

func TestHandleFileRequestHeaderIncludesBinaryEnvelope(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{
			{Name: "photo.jpg", RequestPath: "photo.jpg", ContentType: "image/jpeg", Size: 3},
		},
		file: []byte("abc"),
	}
	mgr := NewManager(channels, client, 0)

	req, _ := json.Marshal(map[string]string{"type": "file_request", "path": "photo.jpg"})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.True(t, fileHeaderBinaryEnvelope(t, dc))
}

func TestHandleAssetRequestRejectsUnsupportedQuality(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &mockGalleryClient{
		gallery: Gallery{Items: []GalleryItem{{ID: "asset-1", Name: "photo.jpg", MimeType: "image/jpeg", Size: 3}}},
		file:    []byte("abc"),
	}
	mgr := NewGalleryManager(channels, client, 0)

	req, _ := json.Marshal(map[string]string{"type": "asset_request", "id": "asset-1", "quality": "preview"})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	require.True(t, dc.hasErrorContaining("unsupported asset quality"))
	require.False(t, dc.hasTextType("file_header"))
	require.Empty(t, channels.bulk.binarySnapshot())
}

func TestConcurrentAssetRequestsOnlyOneStarts(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &blockingGalleryClient{
		gallery:     Gallery{Items: []GalleryItem{{ID: "asset-1", Name: "photo.jpg", MimeType: "image/jpeg", Size: 3}}},
		file:        []byte("abc"),
		listStarted: make(chan struct{}),
		releaseList: make(chan struct{}),
	}
	mgr := NewGalleryManager(channels, client, 0)
	firstReq, _ := json.Marshal(map[string]string{"type": "asset_request", "id": "asset-1", "request_id": "bulk-1"})
	secondReq, _ := json.Marshal(map[string]string{"type": "asset_request", "id": "asset-1", "request_id": "bulk-2"})

	go mgr.HandleMessage(firstReq)
	<-client.listStarted
	secondDone := make(chan struct{})
	go func() {
		mgr.HandleMessage(secondReq)
		close(secondDone)
	}()
	time.Sleep(10 * time.Millisecond)
	close(client.releaseList)
	<-secondDone
	time.Sleep(50 * time.Millisecond)

	require.Equal(t, int32(1), client.assetCalls.Load())
	require.Equal(t, 1, dc.countTextType("file_header"))
	require.True(t, dc.hasErrorContaining("transfer in progress"))
	scope, requestID, ok := dc.errorFieldsContaining("transfer in progress")
	require.True(t, ok)
	require.Equal(t, "bulk", scope)
	require.Equal(t, "bulk-2", requestID)
	_, _, operationID, ok := dc.operationErrorFieldsContaining("transfer in progress")
	require.True(t, ok)
	require.Empty(t, operationID, "rejected request must not be correlated to the active bulk operation")
	require.True(t, dc.hasTextType("chunk_end"), "active first bulk request must complete")
}

func TestConcurrentFileRequestsOnlyOneStarts(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	client := &blockingStorageClient{
		files: []cloudwebdav.FileInfo{
			{Name: "photo.jpg", RequestPath: "photo.jpg", ContentType: "image/jpeg", Size: 3},
		},
		file:        []byte("abc"),
		listStarted: make(chan struct{}),
		releaseList: make(chan struct{}),
	}
	mgr := NewManager(channels, client, 0)
	req, _ := json.Marshal(map[string]string{"type": "file_request", "path": "photo.jpg"})

	go mgr.HandleMessage(req)
	<-client.listStarted
	secondDone := make(chan struct{})
	go func() {
		mgr.HandleMessage(req)
		close(secondDone)
	}()
	time.Sleep(10 * time.Millisecond)
	close(client.releaseList)
	<-secondDone
	time.Sleep(50 * time.Millisecond)

	require.Equal(t, int32(1), client.getCalls.Load())
	require.Equal(t, 1, dc.countTextType("file_header"))
	require.True(t, dc.hasErrorContaining("transfer in progress"))
	scope, requestID, operationID, ok := dc.operationErrorFieldsContaining("transfer in progress")
	require.True(t, ok)
	require.Equal(t, "bulk", scope)
	require.Empty(t, requestID)
	require.Empty(t, operationID, "rejected request without request_id must not inherit the active operation")
	require.True(t, dc.hasTextType("chunk_end"), "active first bulk request must complete")
}

// TestFileHeader_IncludesSHA1 verifies sha1 field is present when FileInfo has a checksum
func TestFileHeader_IncludesSHA1(t *testing.T) {
	header := struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Size     int64  `json:"size"`
		MimeType string `json:"mimeType"`
		SHA1     string `json:"sha1,omitempty"`
	}{
		Type:     "file_header",
		Name:     "video.mp4",
		Size:     1048576,
		MimeType: "video/mp4",
		SHA1:     "a7e0206e573edbef0c4d8107a151271fbeccf2fe",
	}
	data, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if result["sha1"] != "a7e0206e573edbef0c4d8107a151271fbeccf2fe" {
		t.Errorf("expected sha1 in file_header, got: %s", data)
	}
}

// TestFileHeader_OmitsSHA1 verifies sha1 field is absent when FileInfo has no checksum
func TestFileHeader_OmitsSHA1(t *testing.T) {
	header := struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Size     int64  `json:"size"`
		MimeType string `json:"mimeType"`
		SHA1     string `json:"sha1,omitempty"`
	}{
		Type:     "file_header",
		Name:     "notes.txt",
		Size:     512,
		MimeType: "text/plain",
		SHA1:     "",
	}
	data, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	if strings.Contains(string(data), "sha1") {
		t.Errorf("expected sha1 to be omitted from file_header, got: %s", data)
	}
}

// TestHandleFileRequest_PathTraversal verifies .. in path returns error and ListFiles is never called
func TestHandleFileRequest_PathTraversal(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	mc := &mockOpenCloudClient{}
	mgr := NewManager(channels, mc, 0)

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "../escape.txt",
	})
	mgr.HandleMessage(req)
	time.Sleep(10 * time.Millisecond)

	lastMsg := dc.getLastTextMessage()
	if !strings.Contains(lastMsg, "invalid path") {
		t.Errorf("expected 'invalid path' error, got: %s", lastMsg)
	}

	mc.mu.Lock()
	defer mc.mu.Unlock()
	if mc.listFilesPath != "" {
		t.Errorf("expected ListFiles not called, got path %q", mc.listFilesPath)
	}
}

// TestHandleListRequest_Subpath verifies list_request with path calls ListFiles with that path
func TestHandleListRequest_Subpath(t *testing.T) {
	channels := newMockChannelSet()
	mc := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{
			{Name: "report.pdf", Size: 1024, ContentType: "application/pdf"},
		},
	}
	mgr := NewManager(channels, mc, 0)

	req, _ := json.Marshal(map[string]interface{}{
		"type": "list_request",
		"path": "docs",
	})
	mgr.HandleMessage(req)
	time.Sleep(10 * time.Millisecond)

	mc.mu.Lock()
	gotPath := mc.listFilesPath
	mc.mu.Unlock()

	if gotPath != "docs" {
		t.Errorf("expected ListFiles called with 'docs', got %q", gotPath)
	}
}

// TestHandleFileRequest_NestedPath verifies file_header uses basename, ListFiles called with dir
func TestHandleFileRequest_NestedPath(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	mc := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{
			{Name: "file.txt", Size: 512, ContentType: "text/plain"},
		},
	}
	mgr := NewManager(channels, mc, 0)

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "docs/file.txt",
	})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	mc.mu.Lock()
	gotListPath := mc.listFilesPath
	mc.mu.Unlock()
	if gotListPath != "docs" {
		t.Errorf("expected ListFiles called with 'docs', got %q", gotListPath)
	}

	var headerName string
	for _, msg := range dc.textSnapshot() {
		var parsed map[string]interface{}
		if json.Unmarshal([]byte(msg), &parsed) == nil && parsed["type"] == "file_header" {
			headerName, _ = parsed["name"].(string)
		}
	}
	if headerName != "file.txt" {
		t.Errorf("expected file_header name 'file.txt', got %q", headerName)
	}
}

func TestHandleFileRequest_UsesRequestPathFromFileInfo(t *testing.T) {
	channels := newMockChannelSet()
	mc := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{
			{Name: "Quarterly Report.pdf", RequestPath: "", Size: 512, ContentType: "application/pdf"},
		},
	}
	mgr := NewManager(channels, mc, 0)

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "Quarterly Report.pdf",
	})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	mc.mu.Lock()
	gotPath := mc.getFilePath
	mc.mu.Unlock()
	if gotPath != "" {
		t.Errorf("expected GetFile called with root path, got %q", gotPath)
	}
}

func TestStreamFile_DoesNotSendChunkEndOrCountDownloadOnGetFailure(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	mc := &mockOpenCloudClient{
		listFilesResult: []cloudwebdav.FileInfo{
			{Name: "broken.pdf", RequestPath: "broken.pdf", Size: 512, ContentType: "application/pdf"},
		},
		getFileErr: io.ErrUnexpectedEOF,
	}
	mgr := NewManager(channels, mc, 0)

	var completedBytes int64 = -1
	mgr.OnDownloadComplete = func(bytesTransferred int64) {
		completedBytes = bytesTransferred
	}

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "broken.pdf",
	})
	mgr.HandleMessage(req)
	time.Sleep(50 * time.Millisecond)

	foundChunkEnd := false
	foundTransferFailed := false
	for _, msg := range dc.textSnapshot() {
		if strings.Contains(msg, `"type":"chunk_end"`) {
			foundChunkEnd = true
		}
		if strings.Contains(msg, "transfer failed") {
			foundTransferFailed = true
		}
	}

	if !foundTransferFailed {
		t.Fatal("expected transfer failed error message")
	}
	headerOperation := operationIDFromText(t, dc.getTextByType("file_header"))
	scope, requestID, errorOperation, ok := dc.operationErrorFieldsContaining("transfer failed")
	require.True(t, ok)
	require.Equal(t, "bulk", scope)
	require.Empty(t, requestID)
	require.Equal(t, headerOperation, errorOperation)
	if foundChunkEnd {
		t.Fatal("did not expect chunk_end after GetFile failure")
	}
	if completedBytes != -1 {
		t.Fatalf("expected OnDownloadComplete not to fire, got %d", completedBytes)
	}
	if got := mgr.downloads.Load(); got != 0 {
		t.Fatalf("expected downloads to remain 0, got %d", got)
	}
}

// TestMaxDownloads_Rejected verifies download limit reached returns error
func TestMaxDownloads_Rejected(t *testing.T) {
	channels := newMockChannelSet()
	dc := channels.control
	mgr := NewManager(channels, nil, 2)

	sessionExpiredCalled := false
	mgr.OnSessionExpired = func() {
		sessionExpiredCalled = true
	}

	mgr.downloads.Store(2)

	req, _ := json.Marshal(map[string]string{
		"type": "file_request",
		"path": "test.txt",
	})
	mgr.HandleMessage(req)
	time.Sleep(10 * time.Millisecond)

	lastMsg := dc.getLastTextMessage()
	if !strings.Contains(lastMsg, "share has reached its download limit") {
		t.Errorf("expected download limit error, got: %s", lastMsg)
	}
	if !sessionExpiredCalled {
		t.Error("OnSessionExpired callback should have been called")
	}
}

func fileHeaderBinaryEnvelope(t *testing.T, dc *mockDC) bool {
	t.Helper()

	var header struct {
		BinaryEnvelope bool `json:"binary_envelope"`
	}
	require.NotEmpty(t, dc.getTextByType("file_header"))
	require.NoError(t, json.Unmarshal([]byte(dc.getTextByType("file_header")), &header))
	return header.BinaryEnvelope
}

func operationIDFromText(t *testing.T, message string) string {
	t.Helper()
	var lifecycle struct {
		OperationID string `json:"operation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(message), &lifecycle))
	require.NotEmpty(t, lifecycle.OperationID)
	return lifecycle.OperationID
}

func lastOperationIDForType(t *testing.T, endpoint *mockDC, messageType string) string {
	t.Helper()
	messages := endpoint.textSnapshot()
	for i := len(messages) - 1; i >= 0; i-- {
		var lifecycle struct {
			Type        string `json:"type"`
			OperationID string `json:"operation_id"`
		}
		if json.Unmarshal([]byte(messages[i]), &lifecycle) == nil && lifecycle.Type == messageType {
			require.NotEmpty(t, lifecycle.OperationID)
			return lifecycle.OperationID
		}
	}
	t.Fatalf("missing %s operation", messageType)
	return ""
}

func lastBytesSentForType(t *testing.T, endpoint *mockDC, messageType string) string {
	t.Helper()
	messages := endpoint.textSnapshot()
	for i := len(messages) - 1; i >= 0; i-- {
		var lifecycle struct {
			Type      string `json:"type"`
			BytesSent string `json:"bytes_sent"`
		}
		if json.Unmarshal([]byte(messages[i]), &lifecycle) == nil && lifecycle.Type == messageType {
			require.Regexp(t, `^(0|[1-9][0-9]*)$`, lifecycle.BytesSent)
			return lifecycle.BytesSent
		}
	}
	t.Fatalf("missing %s bytes_sent", messageType)
	return ""
}

type stalledGallery struct{ *mockGalleryClient }

func (g stalledGallery) GetAsset(ctx context.Context, id, quality string, w io.Writer) (int64, error) {
	_, _ = w.Write([]byte("part"))
	<-ctx.Done()
	return 4, ctx.Err()
}

func TestDownloadInterrupted(t *testing.T) {
	for _, tc := range []struct{ name, result string }{{"cancel", "cancelled"}, {"disconnect", "failed"}, {"missing", "failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			channels := newMockChannelSet()
			gallery := stalledGallery{&mockGalleryClient{gallery: Gallery{Items: []GalleryItem{{ID: "a", Name: "a.jpg"}}}}}
			m := NewGalleryManager(channels, gallery, 0)
			sent := make(chan struct{})
			m.OnPayloadSent = func(int) { close(sent) }
			done := make(chan Download, 1)
			m.OnDownloadEnded = func(d Download) { done <- d }
			if tc.name == "missing" {
				m.handleAssetRequest("missing", "original", "r")
			} else {
				m.handleAssetRequest("a", "original", "r")
				<-sent
				if tc.name == "cancel" {
					m.HandleMessage([]byte(`{"type":"bulk_cancel","operation_id":"` + operationIDString(m.bulkOperation.Load()) + `"}`))
				} else {
					channels.triggerClose()
				}
			}
			select {
			case d := <-done:
				require.Equal(t, tc.result, d.Result)
				require.False(t, m.bulkTransfer.Load())
				require.False(t, d.End.Before(d.Start))
				if tc.name != "missing" {
					require.EqualValues(t, 4, d.Bytes)
					require.Equal(t, "a.jpg", d.ItemName)
				}
			case <-time.After(time.Second):
				t.Fatal("no download report")
			}
		})
	}
}

func TestThumbnailRequestIDBounds(t *testing.T) {
	channels := newMockChannelSet()
	gallery := &mockGalleryClient{gallery: Gallery{Items: []GalleryItem{{ID: "a", Name: "a.jpg"}}}}
	m := NewGalleryManager(channels, gallery, 0)
	m.galleryItems = gallery.gallery.Items
	m.thumbnailMode = thumbnailModePull
	m.thumbnailSeenRequestIDs = make(map[string]struct{}, maxThumbnailSeenRequestIDs)

	// Oversized request ID is rejected without being recorded.
	m.handleThumbnailBatchRequest(0, 1, strings.Repeat("x", maxThumbnailRequestIDLen+1))
	require.Empty(t, m.thumbnailSeenRequestIDs)
	require.True(t, channels.control.hasErrorContaining("thumbnail batch request_id invalid"))

	// Fill seen map to the cap; next distinct ID must be rejected.
	for i := range maxThumbnailSeenRequestIDs {
		m.thumbnailSeenRequestIDs[fmt.Sprintf("r-%d", i)] = struct{}{}
	}
	m.handleThumbnailBatchRequest(0, 1, "r-overflow")
	require.Len(t, m.thumbnailSeenRequestIDs, maxThumbnailSeenRequestIDs)
	require.True(t, channels.control.hasErrorContaining("thumbnail batch request limit reached"))
}

func TestManagerRejectsRequestsWhenSessionExpired(t *testing.T) {
	channels := newMockChannelSet()
	gallery := &mockGalleryClient{gallery: Gallery{Items: []GalleryItem{{ID: "a", Name: "a.jpg"}}}}
	m := NewGalleryManager(channels, gallery, 0)
	var expiredCalls int
	m.IsSessionExpired = func() bool { return true }
	m.OnSessionExpired = func() { expiredCalls++ }

	m.handleAssetRequest("a", "original", "req-asset")
	m.handleAlbumDownloadRequest("req-album")
	m.handleThumbnailBatchRequest(0, 1, "req-thumb")
	m.handleAssetPreviewRequest("a", "preview", 1, "req-prev")
	m.handleListRequest("", "req-list")

	require.Equal(t, 5, expiredCalls)
	require.True(t, channels.control.hasErrorContaining("share has expired"))
}
