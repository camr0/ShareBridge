package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/multilane"
)

const (
	maxBuffer                      = 5 * 1024 * 1024 // 5MB — deep pipeline for smooth streaming
	sleepInterval                  = 10 * time.Millisecond
	maxConcurrentGalleryThumbnails = 6
	maxAdvertisedGalleryItems      = 65536
	maxThumbnailBatchSize          = 120
	defaultThumbnailGrace          = 5 * time.Second

	binaryFrameFileChunk = byte(0x10)
	binaryFrameThumbnail = byte(0x11)
	chunkEnvelopeVersion = byte(0x01)
	chunkEnvelopeSize    = 14 // type + version + uint64 operation + uint32 generation

	// chunkSize is the largest chunk that fits one Relay Noise record: 65535 less the tag, lane byte and envelope.
	chunkSize = 65535 - 16 - 1 - chunkEnvelopeSize
)

type thumbnailMode uint8

const (
	thumbnailModeWaiting thumbnailMode = iota
	thumbnailModePull
	thumbnailModeLegacy
)

type ctrl map[string]any

type StorageBackend interface {
	ListFiles(subpath string) ([]cloudwebdav.FileInfo, error)
	GetFile(filePath string, w io.Writer) (int64, error)
	GetSHA1(subpath string) string
}

type GalleryBackend interface {
	ListGallery(ctx context.Context) (Gallery, error)
	GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error)
	GetAsset(ctx context.Context, id string, quality string, w io.Writer) (int64, error)
	GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) // name, size, mimeType
	HeadVideoPlayback(ctx context.Context, id string) (int64, error)            // Content-Length of transcoded video (0 if unknown)
	GetAssetRange(ctx context.Context, id string, quality string, startOffset int64, w io.Writer) (int64, error)
}

type AlbumDownloadBackend interface {
	GetAlbumDownload(ctx context.Context) (AlbumDownload, error)
	StreamAlbumArchive(ctx context.Context, assetIDs []string, w io.Writer) (int64, error)
}

type AlbumArchive struct {
	AssetIDs      []string
	EstimatedSize int64
}

type AlbumDownload struct {
	AlbumName string
	TotalSize int64
	Archives  []AlbumArchive
}

type Gallery struct {
	AlbumName        string        `json:"albumName"`
	AlbumDescription string        `json:"albumDescription"`
	Items            []GalleryItem `json:"items"`
}

type GalleryItem struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	MimeType string   `json:"mimeType"`
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Size     int64    `json:"size"`
	Duration *float64 `json:"duration"`
	SHA1     string   `json:"sha1,omitempty"`
}

type Download struct {
	ItemName, ItemType, Result string
	Start, End                 time.Time
	Bytes                      int64
}

// DownloadQuota enforces share-wide download limits across concurrent requests
// and multiple browser connections.
type DownloadQuota interface {
	CanDownload() bool
	QuotaExhausted() bool
	ReserveDownload() bool
	CompleteDownload() int
	ReleaseDownload()
}

type downloadReservation struct {
	once     sync.Once
	complete func() int
	release  func()
}

func (r *downloadReservation) Complete() (int, bool) {
	if r == nil {
		return 0, false
	}
	var count int
	var completed bool
	r.once.Do(func() {
		if r.complete != nil {
			count = r.complete()
		}
		completed = true
	})
	return count, completed
}

func (r *downloadReservation) Release() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.release != nil {
			r.release()
		}
	})
}

// Manager handles file transfer state and backpressure.
// Authentication is handled at the signaling layer (HMAC pre-challenge)
// before the WebRTC peer is created — no auth needed here.
type Manager struct {
	OnDownloadEnded    func(Download)
	download           Download
	bulkBytes          atomic.Int64
	recipientCancelled bool

	channels          multilane.ChannelSet
	control           multilane.Endpoint
	media             multilane.Endpoint
	bulk              multilane.Endpoint
	stripeHost        multilane.DirectStripeHost
	stripes           stripePoolState
	client            StorageBackend
	gallery           GalleryBackend
	bulkTransfer      atomic.Bool
	maxDownloads      int
	downloads         atomic.Int32
	localQuotaMu      sync.Mutex
	inFlightDownloads int
	quota             DownloadQuota

	mediaMu                 sync.Mutex
	mediaClosed             bool
	mediaCancel             context.CancelFunc
	mediaID                 string
	mediaQuality            string
	mediaReservation        *downloadReservation
	mediaCommitted          bool
	operationSequence       atomic.Uint64
	mediaOperation          atomic.Uint64
	bulkOperation           atomic.Uint64
	bulkMu                  sync.Mutex
	bulkClosed              bool
	bulkCtx                 context.Context
	bulkCancel              context.CancelFunc
	bulkReservation         *downloadReservation
	bulkCommitted           bool
	bulkNotified            bool
	bulkCommittedBytes      int64
	currentGeneration       atomic.Uint32
	albumMu                 sync.Mutex
	albumBatch              *albumBatch
	albumAckTimeout         time.Duration
	galleryMu               sync.Mutex
	galleryItems            []GalleryItem
	galleryGeneration       uint64
	galleryContext          context.Context
	galleryCancel           context.CancelFunc
	thumbnailMode           thumbnailMode
	thumbnailBatchActive    bool
	thumbnailBatchRequestID string
	thumbnailSeenRequestIDs map[string]struct{}
	thumbnailFallback       *time.Timer
	thumbnailGrace          time.Duration

	OnSessionExpired   func()
	OnDownloadComplete func(bytesTransferred int64)
	// OnPayloadSent reports payload bytes the transport accepted, once per
	// chunk. It runs on the send path, so it must not block.
	OnPayloadSent func(n int)
}

type albumBatch struct {
	requestID string
	ack       chan albumArchiveAck
}

type albumArchiveAck struct {
	partIndex   int
	operationID uint64
	ok          bool
}

// NewManager creates a transfer manager with an optional download limit.
func NewManager(channels multilane.ChannelSet, client StorageBackend, maxDownloads int) *Manager {
	return newManager(channels, client, nil, maxDownloads, nil)
}

// NewManagerWithQuota creates a transfer manager with a shared quota installed
// before endpoint message handlers are attached.
func NewManagerWithQuota(channels multilane.ChannelSet, client StorageBackend, maxDownloads int, quota DownloadQuota) *Manager {
	return newManager(channels, client, nil, maxDownloads, quota)
}

func NewGalleryManager(channels multilane.ChannelSet, backend GalleryBackend, maxDownloads int) *Manager {
	return newManager(channels, nil, backend, maxDownloads, nil)
}

// NewGalleryManagerWithQuota creates a gallery transfer manager with a shared
// quota installed before endpoint message handlers are attached.
func NewGalleryManagerWithQuota(channels multilane.ChannelSet, backend GalleryBackend, maxDownloads int, quota DownloadQuota) *Manager {
	return newManager(channels, nil, backend, maxDownloads, quota)
}

func newManager(channels multilane.ChannelSet, client StorageBackend, gallery GalleryBackend, maxDownloads int, quota DownloadQuota) *Manager {
	m := &Manager{
		channels:        channels,
		client:          client,
		gallery:         gallery,
		maxDownloads:    maxDownloads,
		quota:           quota,
		albumAckTimeout: 60 * time.Second,
		thumbnailGrace:  defaultThumbnailGrace,
	}
	if channels != nil {
		m.control = channels.Endpoint(multilane.LaneControl)
		m.media = channels.Endpoint(multilane.LaneMedia)
		m.bulk = channels.Endpoint(multilane.LaneBulk)
		// Installing the handler can synchronously deliver queued direct_caps.
		m.initStripeHost()
		if lifecycle, ok := channels.(multilane.CloseListenerChannelSet); ok {
			lifecycle.AddOnClose(m.handleClose)
		}
		if m.control != nil {
			m.control.SetOnMessage(m.HandleMessage)
		}
	}
	return m
}

func (m *Manager) handleClose() {
	var res *downloadReservation
	m.bulkMu.Lock()
	m.bulkClosed = true
	if m.bulkCancel != nil {
		m.bulkCancel()
	}
	res = m.bulkReservation
	m.bulkReservation = nil
	m.bulkMu.Unlock()
	res.Release()

	var mediaRes *downloadReservation
	m.mediaMu.Lock()
	m.mediaClosed = true
	if m.mediaCancel != nil {
		m.mediaCancel()
		m.mediaCancel = nil
	}
	mediaRes = m.mediaReservation
	m.mediaReservation = nil
	m.mediaMu.Unlock()
	mediaRes.Release()

	m.stripes.mu.Lock()
	active := m.stripes.activeTransfer
	m.stripes.mu.Unlock()
	if active != nil {
		active.cancel()
	}
	if m.stripeHost != nil {
		m.stripeHost.DeactivatePacer()
		m.stripeHost.CloseAuxStripes()
	}

	m.galleryMu.Lock()
	m.stopThumbnailFallbackLocked()
	if m.galleryCancel != nil {
		m.galleryCancel()
		m.galleryCancel = nil
	}
	m.galleryGeneration++
	m.thumbnailBatchActive = false
	m.thumbnailBatchRequestID = ""
	m.galleryMu.Unlock()
}

func (m *Manager) payloadSent(n int) {
	if m.OnPayloadSent != nil {
		m.OnPayloadSent(n)
	}
}

// HandleOpen sends the hello message when DataChannel opens.
func (m *Manager) HandleOpen() {
	if m.gallery != nil {
		go m.sendGallery()
		return
	}
	_ = m.sendControl(ctrl{"type": "hello"})
}

// HandleMessage processes incoming DataChannel messages.
func (m *Manager) HandleMessage(data []byte) {
	var msg struct {
		Type        string          `json:"type"`
		Path        string          `json:"path"`
		ID          string          `json:"id"`
		Quality     string          `json:"quality"`
		StartOffset int64           `json:"start_offset"`
		Generation  int             `json:"generation"`
		RequestID   string          `json:"request_id"`
		OperationID string          `json:"operation_id"`
		BatchID     string          `json:"batch_id"`
		PartIndex   int             `json:"part_index"`
		Start       int             `json:"start"`
		Count       int             `json:"count"`
		OK          bool            `json:"ok"`
		StripedBulk bool            `json:"striped_bulk"`
		MaxStripes  int             `json:"max_stripes"`
		TS          float64         `json:"ts"`
		RTTMs       float64         `json:"rtt_ms"`
		StripeID    int             `json:"stripe_id"`
		SDP         string          `json:"sdp"`
		Candidate   json.RawMessage `json:"candidate"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		m.sendError("connection", "", "invalid message format")
		return
	}

	switch msg.Type {
	case "bulk_cancel":
		if op, err := strconv.ParseUint(msg.OperationID, 10, 64); err == nil && op != 0 {
			m.bulkMu.Lock()
			if m.bulkOperation.Load() == op && m.bulkCancel != nil {
				m.recipientCancelled = true
				m.bulkCancel()
			}
			m.bulkMu.Unlock()
		}
	case "direct_caps":
		m.handleDirectCaps(msg.StripedBulk, msg.MaxStripes, msg.TS)
	case "direct_rtt":
		m.handleDirectRTT(msg.RTTMs)
	case "stripe_answer":
		if m.stripeHost != nil {
			if err := m.stripeHost.HandleStripeAnswer(msg.StripeID, msg.SDP); err != nil {
				log.Printf("transfer: stripe %d answer error: %v", msg.StripeID, err)
			}
		}
	case "stripe_ice":
		if m.stripeHost != nil && len(msg.Candidate) > 0 {
			if err := m.stripeHost.HandleStripeICE(msg.StripeID, msg.Candidate); err != nil {
				log.Printf("transfer: stripe %d ice error: %v", msg.StripeID, err)
			}
		}
	case "list_request":
		m.handleListRequest(msg.Path, msg.RequestID)
	case "file_request":
		m.handleFileRequest(msg.Path, msg.RequestID)
	case "asset_request":
		m.handleAssetRequest(msg.ID, msg.Quality, msg.RequestID)
	case "album_download_request":
		m.handleAlbumDownloadRequest(msg.RequestID)
	case "album_archive_ack":
		m.handleAlbumArchiveAck(msg.BatchID, msg.PartIndex, msg.OperationID, msg.OK)
	case "thumbnail_batch_request":
		m.handleThumbnailBatchRequest(msg.Start, msg.Count, msg.RequestID)
	case "asset_preview_request":
		m.handleAssetPreviewRequest(msg.ID, msg.Quality, msg.Generation, msg.RequestID)
	case "asset_preview_seek":
		if msg.OperationID == "" {
			m.sendError("media", msg.RequestID, "asset_preview_seek: operation_id required")
			return
		}
		parentOp, err := strconv.ParseUint(msg.OperationID, 10, 64)
		if err != nil || parentOp == 0 {
			m.sendError("media", msg.RequestID, "asset_preview_seek: invalid operation_id")
			return
		}
		m.handleAssetPreviewSeek(msg.ID, msg.Quality, msg.StartOffset, msg.Generation, msg.RequestID, parentOp)
	default:
		m.sendError("connection", msg.RequestID, "unknown message type: "+msg.Type)
	}
}

func (m *Manager) canStartDownload() bool {
	if m.quota != nil {
		return m.quota.CanDownload()
	}
	if m.maxDownloads <= 0 {
		return true
	}
	m.localQuotaMu.Lock()
	defer m.localQuotaMu.Unlock()
	return int(m.downloads.Load())+m.inFlightDownloads < m.maxDownloads
}

func (m *Manager) reserveDownload() (*downloadReservation, bool) {
	if m.quota != nil {
		if !m.quota.ReserveDownload() {
			return nil, false
		}
		return &downloadReservation{
			complete: m.quota.CompleteDownload,
			release:  m.quota.ReleaseDownload,
		}, true
	}
	if m.maxDownloads > 0 {
		m.localQuotaMu.Lock()
		if int(m.downloads.Load())+m.inFlightDownloads >= m.maxDownloads {
			m.localQuotaMu.Unlock()
			return nil, false
		}
		m.inFlightDownloads++
		m.localQuotaMu.Unlock()
		return &downloadReservation{
			complete: func() int {
				m.localQuotaMu.Lock()
				if m.inFlightDownloads > 0 {
					m.inFlightDownloads--
				}
				n := int(m.downloads.Add(1))
				m.localQuotaMu.Unlock()
				return n
			},
			release: func() {
				m.localQuotaMu.Lock()
				if m.inFlightDownloads > 0 {
					m.inFlightDownloads--
				}
				m.localQuotaMu.Unlock()
			},
		}, true
	}
	return &downloadReservation{
		complete: func() int {
			return int(m.downloads.Add(1))
		},
		release: func() {},
	}, true
}

func (m *Manager) isQuotaExhausted() bool {
	if m.quota != nil {
		return m.quota.QuotaExhausted()
	}
	return m.maxDownloads > 0 && int(m.downloads.Load()) >= m.maxDownloads
}

func (m *Manager) sendQuotaDenied(requestID string) {
	m.sendQuotaDeniedScoped("bulk", requestID)
}

func (m *Manager) sendQuotaDeniedScoped(scope, requestID string) {
	if m.isQuotaExhausted() {
		m.sendError(scope, requestID, "share has reached its download limit")
		if m.OnSessionExpired != nil {
			m.OnSessionExpired()
		}
		return
	}
	m.sendError(scope, requestID, "share download limit is currently in use, try again in a moment")
}

func (m *Manager) downloadLimitReached(requestID string) bool {
	if m.canStartDownload() {
		return false
	}
	m.sendQuotaDenied(requestID)
	return true
}

func (m *Manager) quotaExhaustedReached(requestID string) bool {
	if !m.isQuotaExhausted() {
		return false
	}
	m.sendError("bulk", requestID, "share has reached its download limit")
	if m.OnSessionExpired != nil {
		m.OnSessionExpired()
	}
	return true
}

func (m *Manager) isBulkActive(operation uint64) bool {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	return !m.bulkClosed && m.bulkOperation.Load() == operation
}

func (m *Manager) reserveBulkDownload(operation uint64, requestID string) bool {
	res, ok := m.reserveDownload()
	if !ok {
		m.sendQuotaDenied(requestID)
		return false
	}
	m.bulkMu.Lock()
	if m.bulkClosed || m.bulkOperation.Load() != operation {
		m.bulkMu.Unlock()
		res.Release()
		return false
	}
	m.bulkReservation = res
	m.bulkMu.Unlock()
	return true
}

func (m *Manager) isBulkCommitted(operation uint64) bool {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	return m.bulkOperation.Load() == operation && m.bulkCommitted
}

// commitBulkDownload atomically commits an active bulk reservation once all
// payload bytes for the transfer (or final album archive part) have been sent.
// It is idempotent and does not fire OnDownloadComplete so callers can still
// finish transport teardown and send chunk_end before notifying persistence.
func (m *Manager) commitBulkDownload(operation uint64, totalBytes int64) bool {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	return m.commitBulkLocked(operation, totalBytes)
}

func (m *Manager) commitBulkLocked(operation uint64, totalBytes int64) bool {
	if m.bulkOperation.Load() != operation {
		return false
	}
	if m.bulkCommitted {
		return true
	}
	if m.bulkClosed || m.bulkReservation == nil {
		return false
	}
	res := m.bulkReservation
	m.bulkReservation = nil
	newCount, ok := res.Complete()
	if !ok {
		return false
	}
	m.bulkCommitted = true
	m.bulkCommittedBytes = totalBytes
	m.download.Result = "sent"
	if m.quota != nil {
		m.downloads.Store(int32(newCount))
	}
	return true
}

// finishBulkDownload atomically transitions an active bulk reservation to
// completed under bulkMu and invokes OnDownloadComplete once. Close
// (handleClose) and completion are mutually exclusive: if the manager closed
// before all bytes were committed, completion is rejected and
// OnDownloadComplete is not invoked.
func (m *Manager) finishBulkDownload(operation uint64, totalBytes int64) bool {
	m.bulkMu.Lock()
	if !m.commitBulkLocked(operation, totalBytes) {
		m.bulkMu.Unlock()
		return false
	}
	if m.bulkNotified {
		m.bulkMu.Unlock()
		return true
	}
	m.bulkNotified = true
	notifyBytes := m.bulkCommittedBytes
	m.bulkMu.Unlock()

	if m.OnDownloadComplete != nil {
		m.OnDownloadComplete(notifyBytes)
	}
	return true
}

func (m *Manager) handleAlbumDownloadRequest(requestID string) {
	if m.downloadLimitReached(requestID) {
		return
	}
	if requestID == "" {
		m.sendError("bulk", requestID, "album download request_id required")
		return
	}
	backend, ok := m.gallery.(AlbumDownloadBackend)
	if !ok {
		m.sendError("bulk", requestID, "album download unavailable")
		return
	}
	operationID, ok := m.acquireBulk(requestID)
	if !ok {
		return
	}
	if !m.reserveBulkDownload(operationID, requestID) {
		m.releaseBulk(operationID)
		return
	}
	m.download.ItemType = "album"
	batch := &albumBatch{requestID: requestID, ack: make(chan albumArchiveAck, 1)}
	m.albumMu.Lock()
	m.albumBatch = batch
	m.albumMu.Unlock()

	go func() {
		ctx := m.bulkContext()
		download, err := backend.GetAlbumDownload(ctx)
		if err != nil {
			log.Printf("transfer: GetAlbumDownload failed request_id=%s: %v", requestID, err)
			m.sendBulkErrorIfActive(operationID, requestID, "album download unavailable")
			m.finishAlbumBatch(batch, operationID)
			return
		}
		m.streamAlbumDownload(ctx, backend, batch, operationID, download)
	}()
}

func (m *Manager) handleAlbumArchiveAck(batchID string, partIndex int, rawOperationID string, ok bool) {
	operationID, err := strconv.ParseUint(rawOperationID, 10, 64)
	if err != nil || operationID == 0 {
		return
	}
	m.albumMu.Lock()
	batch := m.albumBatch
	m.albumMu.Unlock()
	if batch == nil || batch.requestID != batchID {
		return
	}
	select {
	case batch.ack <- albumArchiveAck{partIndex: partIndex, operationID: operationID, ok: ok}:
	default:
	}
}

// streamAlbumDownload streams all ZIP archive parts for an Immich "Download All"
// batch under a single download reservation.
//
// Quota accounting policy: max_downloads commits once all bytes of the final
// archive part have been sent by the agent (agent-authoritative). Client ACKs
// are used strictly for inter-part flow control and the album_download_complete
// notification. If streaming fails before the final part finishes sending, the
// reservation is released without incrementing the completed download count.
func (m *Manager) streamAlbumDownload(ctx context.Context, backend AlbumDownloadBackend, batch *albumBatch, operationID uint64, download AlbumDownload) {
	m.download.ItemName = download.AlbumName
	currentOp := operationID
	defer func() { m.finishAlbumBatch(batch, currentOp) }()
	if len(download.Archives) == 0 {
		m.sendBulkErrorIfActive(currentOp, batch.requestID, "album contains no downloadable assets")
		return
	}

	var totalBytes int64
	for index, archive := range download.Archives {
		if index > 0 {
			nextOp, ok := m.advanceBulkOperation(currentOp)
			if !ok {
				return
			}
			currentOp = nextOp
		}
		partIndex := index + 1
		isFinalPart := index == len(download.Archives)-1
		suffix := ""
		if len(download.Archives) > 1 {
			suffix = "+" + strconv.Itoa(partIndex)
		}
		archiveName := download.AlbumName + suffix + "-" + time.Now().Format("20060102_150405") + ".zip"
		if err := m.sendControl(ctrl{
			"type": "file_header", "name": archiveName,
			"size": int64(0), "estimated_size": archive.EstimatedSize, "mimeType": "application/zip",
			"binary_envelope": true, "scope": "bulk", "request_id": batch.requestID, "operation_id": operationIDString(currentOp),
			"batch_id": batch.requestID, "part_index": partIndex, "part_count": len(download.Archives),
		}); err != nil {
			return
		}

		var onAllSent func(int64)
		if isFinalPart {
			baseBytes := totalBytes
			op := currentOp
			onAllSent = func(partBytes int64) {
				m.commitBulkDownload(op, baseBytes+partBytes)
			}
		}
		partBytes, partChunks, sendFailed, err := m.pumpBulk(ctx, currentOp, func(w io.Writer) error {
			_, err := backend.StreamAlbumArchive(ctx, archive.AssetIDs, w)
			return err
		}, onAllSent)
		if err != nil {
			if !sendFailed && !m.isBulkCommitted(currentOp) {
				log.Printf("transfer: StreamAlbumArchive failed request_id=%s part=%d: %v", batch.requestID, partIndex, err)
				m.sendBulkErrorIfActive(currentOp, batch.requestID, "album archive transfer failed")
			}
			return
		}
		totalBytes += partBytes
		if err := m.sendChunkEnd(batch.requestID, currentOp, partBytes, partChunks); err != nil {
			return
		}
		if isFinalPart {
			m.finishBulkDownload(currentOp, totalBytes)
		}

		timer := time.NewTimer(m.albumAckTimeout)
		var ack albumArchiveAck
		select {
		case ack = <-batch.ack:
			timer.Stop()
		case <-timer.C:
			m.sendBulkErrorIfActive(currentOp, batch.requestID, "album download acknowledgement timed out")
			return
		case <-ctx.Done():
			timer.Stop()
			return
		}
		if !ack.ok || ack.partIndex != partIndex || ack.operationID != currentOp {
			return
		}
	}

	_ = m.sendControl(ctrl{
		"type": "album_download_complete", "batch_id": batch.requestID,
		"part_count": len(download.Archives), "bytes_sent": strconv.FormatInt(totalBytes, 10),
	})
}

func (m *Manager) stopThumbnailFallbackLocked() {
	if m.thumbnailFallback != nil {
		m.thumbnailFallback.Stop()
		m.thumbnailFallback = nil
	}
}

func (m *Manager) sendGallery() {
	gallery, err := m.gallery.ListGallery(context.Background())
	if err != nil {
		log.Printf("gallery unavailable: %v", err)
		m.sendError("media", "", "Could not open this album. Try again or ask the sender for a new link.")
		return
	}
	if len(gallery.Items) > maxAdvertisedGalleryItems {
		log.Printf("transfer gallery: truncating gallery metadata from %d to %d items for uint16 thumbnail indices", len(gallery.Items), maxAdvertisedGalleryItems)
		gallery.Items = gallery.Items[:maxAdvertisedGalleryItems]
	}

	m.galleryMu.Lock()
	m.stopThumbnailFallbackLocked()
	if m.galleryCancel != nil {
		m.galleryCancel()
	}
	m.galleryGeneration++
	if m.galleryGeneration == 0 {
		m.galleryGeneration++
	}
	generation := m.galleryGeneration
	m.galleryContext, m.galleryCancel = context.WithCancel(context.Background())
	m.galleryItems = append(m.galleryItems[:0], gallery.Items...)
	m.thumbnailMode = thumbnailModeWaiting
	m.thumbnailBatchActive = false
	m.thumbnailBatchRequestID = ""
	m.thumbnailSeenRequestIDs = make(map[string]struct{})
	m.galleryMu.Unlock()

	if err := m.sendControl(ctrl{
		"type": "thumbnail_list", "thumbnailMode": "pull-v1",
		"albumName": gallery.AlbumName, "albumDescription": gallery.AlbumDescription, "items": gallery.Items,
	}); err != nil {
		log.Printf("transfer gallery: send thumbnail_list failed: %v", err)
		return
	}
	log.Printf("transfer gallery: thumbnail_list sent items=%d", len(gallery.Items))

	m.galleryMu.Lock()
	if m.galleryGeneration == generation && m.thumbnailMode == thumbnailModeWaiting {
		m.thumbnailFallback = time.AfterFunc(m.thumbnailGrace, func() {
			m.startLegacyThumbnailFallback(generation)
		})
	}
	m.galleryMu.Unlock()
}

func (m *Manager) startLegacyThumbnailFallback(generation uint64) {
	m.galleryMu.Lock()
	if m.galleryGeneration != generation || m.thumbnailMode != thumbnailModeWaiting {
		m.galleryMu.Unlock()
		return
	}
	m.stopThumbnailFallbackLocked()
	m.thumbnailMode = thumbnailModeLegacy
	items := append([]GalleryItem(nil), m.galleryItems...)
	ctx := m.galleryContext
	m.galleryMu.Unlock()

	sent, failed, failedIndices := m.sendGalleryThumbnails(ctx, generation, items, 0)
	log.Printf("transfer gallery: legacy thumbnail stream finished sent=%d failed=%d", sent, failed)
	msg := ctrl{"type": "thumbnail_complete", "sent": sent, "failed": failed}
	if len(failedIndices) > 0 {
		msg["failed_indices"] = failedIndices
	}
	data, _ := json.Marshal(msg)
	m.galleryMu.Lock()
	if m.galleryGeneration != generation || m.thumbnailMode != thumbnailModeLegacy || ctx.Err() != nil {
		m.galleryMu.Unlock()
		return
	}
	err := m.control.SendText(string(data))
	m.galleryMu.Unlock()
	if err != nil {
		log.Printf("transfer gallery: send thumbnail_complete failed: %v", err)
	}
}

func (m *Manager) handleThumbnailBatchRequest(start, count int, requestID string) {
	if requestID == "" {
		m.sendError("media", requestID, "thumbnail batch request_id required")
		return
	}
	if start < 0 || count < 1 || count > maxThumbnailBatchSize {
		m.sendError("media", requestID, "thumbnail batch range invalid")
		return
	}

	m.galleryMu.Lock()
	var errMsg string
	_, seen := m.thumbnailSeenRequestIDs[requestID]
	switch {
	case start >= len(m.galleryItems):
		errMsg = "thumbnail batch start outside gallery"
	case m.thumbnailMode == thumbnailModeLegacy:
		errMsg = "thumbnail batch unavailable after legacy stream started"
	case seen:
		errMsg = "thumbnail batch request_id already used"
	case m.thumbnailBatchActive:
		errMsg = "thumbnail batch already active"
	}
	if errMsg != "" {
		m.galleryMu.Unlock()
		m.sendError("media", requestID, errMsg)
		return
	}
	if m.thumbnailMode == thumbnailModeWaiting {
		m.thumbnailMode = thumbnailModePull
		m.stopThumbnailFallbackLocked()
	}
	items := append([]GalleryItem(nil), m.galleryItems[start:min(start+count, len(m.galleryItems))]...)
	generation, ctx := m.galleryGeneration, m.galleryContext
	m.thumbnailSeenRequestIDs[requestID] = struct{}{}
	m.thumbnailBatchActive = true
	m.thumbnailBatchRequestID = requestID
	m.galleryMu.Unlock()

	go m.sendThumbnailBatch(ctx, generation, start, items, requestID)
}

func (m *Manager) sendThumbnailBatch(ctx context.Context, generation uint64, start int, items []GalleryItem, requestID string) {
	sent, failed, failedIndices := m.sendGalleryThumbnails(ctx, generation, items, start)
	log.Printf("transfer gallery: thumbnail batch start=%d count=%d sent=%d failed=%d", start, len(items), sent, failed)
	msg := ctrl{"type": "thumbnail_batch_complete", "request_id": requestID, "start": start, "count": len(items), "sent": sent, "failed": failed}
	if len(failedIndices) > 0 {
		msg["failed_indices"] = failedIndices
	}
	data, _ := json.Marshal(msg)
	m.galleryMu.Lock()
	if m.galleryGeneration != generation || m.thumbnailMode != thumbnailModePull || m.thumbnailBatchRequestID != requestID || ctx.Err() != nil {
		m.galleryMu.Unlock()
		return
	}
	err := m.control.SendText(string(data))
	m.thumbnailBatchActive = false
	m.thumbnailBatchRequestID = ""
	m.galleryMu.Unlock()
	if err != nil {
		log.Printf("transfer gallery: send thumbnail_batch_complete failed: %v", err)
	}
}

func (m *Manager) sendGalleryThumbnails(ctx context.Context, generation uint64, items []GalleryItem, indexOffset int) (int, int, []int) {
	total := len(items)
	if total == 0 {
		return 0, 0, nil
	}
	type thumbResult struct {
		index int
		id    string
		data  []byte
		err   error
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	workers := min(total, maxConcurrentGalleryThumbnails)
	jobs := make(chan int)
	results := make(chan thumbResult, workers)
	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if workCtx.Err() != nil {
					return
				}
				var buf bytes.Buffer
				_, err := m.gallery.GetThumbnail(workCtx, items[i].ID, &buf)
				select {
				case results <- thumbResult{index: indexOffset + i, id: items[i].ID, data: buf.Bytes(), err: err}:
				case <-workCtx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for i := range total {
			select {
			case jobs <- i:
			case <-workCtx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	var sentThumbs int
	var failedIndices []int
	accounted := make([]bool, total)
	for res := range results {
		accounted[res.index-indexOffset] = true
		if res.err != nil {
			failedIndices = append(failedIndices, res.index)
			log.Printf("transfer gallery: thumbnail fetch failed index=%d id=%s: %v", res.index, res.id, res.err)
			continue
		}
		if err := m.sendThumbnailWithBackpressure(workCtx, generation, encodeThumbnailFrame(uint16(res.index), res.data)); err != nil {
			log.Printf("transfer gallery: thumbnail send failed index=%d id=%s bytes=%d: %v", res.index, res.id, len(res.data), err)
			failedIndices = append(failedIndices, res.index)
			cancelWork()
			continue
		}
		m.payloadSent(len(res.data))
		sentThumbs++
	}
	if ctx.Err() == nil {
		for i, ok := range accounted {
			if !ok {
				failedIndices = append(failedIndices, indexOffset+i)
			}
		}
	}
	sort.Ints(failedIndices)
	return sentThumbs, len(failedIndices), failedIndices
}

func (m *Manager) sendThumbnailWithBackpressure(ctx context.Context, generation uint64, data []byte) error {
	if err := waitBackpressure(ctx, m.media); err != nil {
		return err
	}
	m.galleryMu.Lock()
	defer m.galleryMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.galleryGeneration != generation {
		return context.Canceled
	}
	return m.media.SendBinaryClass(multilane.ClassThumbnail, data)
}

func (m *Manager) handleListRequest(subpath, requestID string) {
	if m.quotaExhaustedReached(requestID) {
		return
	}
	if m.client == nil {
		m.sendError("connection", requestID, "share unavailable: client not initialized")
		return
	}
	files, err := m.client.ListFiles(subpath)
	if err != nil {
		log.Printf("transfer: ListFiles failed request_id=%s: %v", requestID, err)
		m.sendError("connection", requestID, "share unavailable")
		return
	}
	_ = m.sendControl(ctrl{"type": "file_list", "files": files})
}

func (m *Manager) handleFileRequest(filePath, requestID string) {
	if m.downloadLimitReached(requestID) {
		return
	}
	if strings.Contains(filePath, "..") {
		m.sendError("bulk", requestID, "invalid path")
		return
	}
	if filePath == "" {
		m.sendError("bulk", requestID, "file path required")
		return
	}
	operationID, ok := m.acquireBulk(requestID)
	if !ok {
		return
	}
	if !m.reserveBulkDownload(operationID, requestID) {
		m.releaseBulk(operationID)
		return
	}
	dir, name := path.Dir(filePath), path.Base(filePath)
	m.download.ItemName, m.download.ItemType = name, "file"
	if dir == "." {
		dir = ""
	}
	if m.client == nil {
		m.failBulk(operationID, requestID, "share unavailable: client not initialized")
		return
	}
	files, err := m.client.ListFiles(dir)
	if !m.isBulkActive(operationID) {
		m.releaseBulk(operationID)
		return
	}
	if err != nil {
		m.failBulk(operationID, requestID, "share unavailable")
		return
	}

	var fileInfo *cloudwebdav.FileInfo
	for i := range files {
		if files[i].Name == name {
			fileInfo = &files[i]
			break
		}
	}
	if fileInfo == nil {
		m.failBulk(operationID, requestID, "file not found: "+name)
		return
	}

	sha1 := fileInfo.SHA1
	if sha1 == "" {
		// Nextcloud public shares don't expose oc:checksums in PROPFIND; fall back to the NC extension endpoint.
		sha1 = m.client.GetSHA1(filePath)
		if !m.isBulkActive(operationID) {
			m.releaseBulk(operationID)
			return
		}
	}
	if err := m.sendFileHeader(fileInfo.Name, fileInfo.Size, fileInfo.ContentType, sha1, requestID, operationID); err != nil {
		m.releaseBulk(operationID)
		return
	}

	reqPath := fileInfo.RequestPath
	if reqPath != "" && dir != "" {
		reqPath = path.Join(dir, reqPath)
	}
	go m.streamFile(reqPath, requestID, operationID)
}

func (m *Manager) handleAssetRequest(id, quality, requestID string) {
	log.Printf("transfer: asset_request id=%s quality=%s", id, quality)
	if m.downloadLimitReached(requestID) {
		return
	}
	if id == "" {
		m.sendError("bulk", requestID, "asset id required")
		return
	}
	switch quality {
	case "", "original":
		quality = "original"
	case "thumbnail", "video":
	default:
		m.sendError("bulk", requestID, "unsupported asset quality: "+quality)
		return
	}
	operationID, ok := m.acquireBulk(requestID)
	if !ok {
		return
	}
	if !m.reserveBulkDownload(operationID, requestID) {
		m.releaseBulk(operationID)
		return
	}
	if quality == "original" {
		m.download.ItemType = "file"
	}
	if m.gallery == nil {
		m.failBulk(operationID, requestID, "share unavailable: client not initialized")
		return
	}

	assetName, assetSize, assetMimeType, err := m.gallery.GetAssetInfo(context.Background(), id)
	if !m.isBulkActive(operationID) {
		m.releaseBulk(operationID)
		return
	}
	if err != nil {
		m.failBulk(operationID, requestID, "asset info unavailable")
		log.Printf("transfer: GetAssetInfo failed id=%s: %v", id, err)
		return
	}
	m.download.ItemName = assetName
	if err := m.sendFileHeader(assetName, assetSize, assetMimeType, "", requestID, operationID); err != nil {
		log.Printf("transfer: file_header send failed: %v", err)
		m.releaseBulk(operationID)
		return
	}

	go m.streamBulk(requestID, operationID, func(ctx context.Context, w io.Writer) error {
		if quality == "thumbnail" {
			_, err := m.gallery.GetThumbnail(ctx, id, w)
			return err
		}
		_, err := m.gallery.GetAsset(ctx, id, quality, w)
		return err
	})
}

func (m *Manager) handleAssetPreviewRequest(id, quality string, generation int, requestID string) {
	log.Printf("transfer: asset_preview_request id=%s quality=%s generation=%d", id, quality, generation)
	normalized, qualityOK := normalizePreviewQuality(quality)
	var errMsg string
	switch {
	case id == "":
		errMsg = "asset id required"
	case !qualityOK:
		errMsg = "unsupported preview quality: " + quality
	case m.gallery == nil:
		errMsg = "share unavailable: client not initialized"
	case generation < 0 || uint64(generation) > uint64(^uint32(0)):
		errMsg = "preview generation out of range"
	}
	if errMsg != "" {
		m.sendError("media", requestID, errMsg)
		return
	}
	quality = normalized

	var res *downloadReservation
	if quality == "video" {
		var ok bool
		res, ok = m.reserveDownload()
		if !ok {
			m.sendQuotaDeniedScoped("media", requestID)
			return
		}
	}

	m.mediaMu.Lock()
	if m.mediaClosed {
		m.mediaMu.Unlock()
		res.Release()
		return
	}
	ctx, mediaOperation, oldRes := m.beginMediaLocked(id, quality, uint32(generation), res)
	m.mediaMu.Unlock()
	oldRes.Release()

	mimeType := "image/jpeg"
	_, previewSize, _, _ := m.gallery.GetAssetInfo(context.Background(), id)
	var genPtr *int
	var offsetPtr *int64
	streamGen := uint32(0)
	if quality == "video" {
		mimeType = "video/mp4"
		// Prefer transcoded Content-Length so Chrome calculates accurate seek offsets.
		if transcodedSize, err := m.gallery.HeadVideoPlayback(context.Background(), id); err == nil && transcodedSize > 0 {
			log.Printf("transfer: video preview using transcoded size=%d (original=%d)", transcodedSize, previewSize)
			previewSize = transcodedSize
		} else {
			log.Printf("transfer: video preview no transcoded size (head_err=%v), omitting Content-Length", err)
			previewSize = 0
		}
		zeroOffset := int64(0)
		genPtr, offsetPtr, streamGen = &generation, &zeroOffset, uint32(generation)
	}

	if err := m.sendPreviewHeader(mediaOperation, id, mimeType, requestID, previewSize, genPtr, offsetPtr); err != nil {
		log.Printf("transfer: asset_preview_header send failed id=%s: %v", id, err)
		m.finishMedia(mediaOperation)
		return
	}
	log.Printf("transfer: asset_preview_header sent id=%s mime=%s size=%d generation=%d", id, mimeType, previewSize, streamGen)

	go func() {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			_, err := m.gallery.GetAsset(ctx, id, quality, pw)
			pw.CloseWithError(err)
		}()
		m.streamAssetPreviewFromReader(ctx, id, pr, streamGen, mediaOperation, requestID)
	}()
}

func (m *Manager) streamFile(filePath, requestID string, operationID uint64) {
	m.streamBulk(requestID, operationID, func(_ context.Context, w io.Writer) error {
		_, err := m.client.GetFile(filePath, w)
		return err
	})
}

func (m *Manager) streamBulk(requestID string, operationID uint64, produce func(context.Context, io.Writer) error) {
	defer m.releaseBulk(operationID)

	ctx := m.bulkContext()
	totalBytes, totalChunks, sendFailed, err := m.pumpBulk(ctx, operationID, func(w io.Writer) error {
		return produce(ctx, w)
	}, func(total int64) {
		m.commitBulkDownload(operationID, total)
	})
	if err != nil {
		if !sendFailed && !m.isBulkCommitted(operationID) {
			log.Printf("transfer: bulk transfer failed request_id=%s: %v", requestID, err)
			m.sendBulkErrorIfActive(operationID, requestID, "transfer failed")
		}
		return
	}
	if err := m.sendChunkEnd(requestID, operationID, totalBytes, totalChunks); err != nil {
		return
	}
	m.finishBulkDownload(operationID, totalBytes)
}

func (m *Manager) handleAssetPreviewSeek(id, quality string, startOffset int64, generation int, requestID string, parentOperation uint64) {
	log.Printf("transfer: asset_preview_seek id=%s start_offset=%d generation=%d", id, startOffset, generation)
	normalizedQuality, qualityOK := normalizePreviewQuality(quality)
	var errMsg string
	switch {
	case id == "" || quality == "":
		errMsg = "asset_preview_seek: id and quality required"
	case startOffset < 0:
		errMsg = "asset_preview_seek: start_offset must be >= 0"
	case !qualityOK || normalizedQuality != "video":
		errMsg = "asset_preview_seek: video quality required"
	case generation <= 0 || uint64(generation) > uint64(^uint32(0)):
		errMsg = "asset_preview_seek: generation out of range"
	case m.gallery == nil:
		errMsg = "share unavailable: client not initialized"
	}
	if errMsg != "" {
		m.sendMediaErrorIfActive(parentOperation, requestID, errMsg)
		return
	}
	if !m.isCurrentMediaOperation(parentOperation, id, normalizedQuality) {
		return
	}

	// Single GET with first-byte validation before cancelling the old stream.
	pr, pw := io.Pipe()
	go func() {
		_, err := m.gallery.GetAssetRange(context.Background(), id, quality, startOffset, pw)
		pw.CloseWithError(err)
	}()

	firstByte := make([]byte, 1)
	if _, readErr := io.ReadFull(pr, firstByte); readErr != nil {
		pr.Close()
		log.Printf("transfer: seek validation failed id=%s start_offset=%d: %v", id, startOffset, readErr)
		m.sendMediaErrorIfActive(parentOperation, requestID, "preview seek failed")
		return
	}

	// Accept only a strictly newer generation so delayed seeks cannot replace an active stream.
	ctx, mediaOperation, accepted := m.beginMediaIfNewer(parentOperation, id, normalizedQuality, uint32(generation))
	if !accepted {
		_ = pr.Close()
		return
	}

	if err := m.sendPreviewHeader(mediaOperation, id, "video/mp4", requestID, 0, &generation, &startOffset); err != nil {
		log.Printf("transfer: seek header send failed id=%s: %v", id, err)
		pr.Close()
		m.finishMedia(mediaOperation)
		return
	}
	log.Printf("transfer: seek header sent id=%s byte_offset=%d generation=%d", id, startOffset, generation)

	go m.streamAssetPreviewFromReader(ctx, id, io.MultiReader(bytes.NewReader(firstByte), pr), uint32(generation), mediaOperation, requestID)
}

// streamAssetPreviewFromReader streams chunks from reader, guarded by both the
// media operation and the video generation.
func (m *Manager) streamAssetPreviewFromReader(ctx context.Context, id string, reader io.Reader, generation uint32, mediaOperation uint64, requestID string) {
	defer m.finishMedia(mediaOperation)

	var totalBytes int64
	var transferErr error
	chunksSent := 0
	buf := make([]byte, chunkSize)
	for {
		if ctx.Err() != nil {
			log.Printf("transfer: preview stream cancelled generation=%d bytes=%d", generation, totalBytes)
			return
		}
		if m.currentGeneration.Load() != generation {
			log.Printf("transfer: preview stale generation=%d (current=%d), aborting", generation, m.currentGeneration.Load())
			return
		}

		n, err := reader.Read(buf)
		if n > 0 {
			if ctx.Err() != nil || m.mediaOperation.Load() != mediaOperation {
				log.Printf("transfer: discarding stale preview chunk operation=%d generation=%d size=%d", mediaOperation, generation, n)
				return
			}
			totalBytes += int64(n)
			chunksSent++
			if chunksSent == 1 {
				log.Printf("transfer: preview first chunk generation=%d size=%d", generation, n)
			}
			if sendErr := m.sendInteractiveMedia(ctx, mediaOperation, encodeChunkFrame(mediaOperation, generation, buf[:n])); sendErr != nil {
				log.Printf("transfer: preview send failed generation=%d bytes=%d chunks=%d: %v", generation, totalBytes, chunksSent, sendErr)
				return
			}
			m.payloadSent(n)
		}
		if err != nil {
			if err != io.EOF {
				transferErr = err
				log.Printf("transfer: preview read failed generation=%d bytes=%d: %v", generation, totalBytes, err)
				if ctx.Err() == nil {
					m.sendMediaErrorIfActive(mediaOperation, requestID, "preview failed")
				}
			}
			break
		}
	}

	log.Printf("transfer: preview finished generation=%d bytes=%d err=%v", generation, totalBytes, transferErr)
	if transferErr != nil || ctx.Err() != nil || m.mediaOperation.Load() != mediaOperation || m.currentGeneration.Load() != generation {
		return
	}
	m.commitMediaDownload(mediaOperation, totalBytes)
	end := ctrl{
		"type": "asset_preview_end", "id": id, "generation": int(generation),
		"scope": "media", "operation_id": operationIDString(mediaOperation), "bytes_sent": strconv.FormatInt(totalBytes, 10),
	}
	if requestID != "" {
		end["request_id"] = requestID
	}
	_ = m.sendMediaControlIfCurrent(mediaOperation, end)
}

func encodeThumbnailFrame(index uint16, jpg []byte) []byte {
	out := make([]byte, 3+len(jpg))
	out[0] = binaryFrameThumbnail
	binary.BigEndian.PutUint16(out[1:3], index)
	copy(out[3:], jpg)
	return out
}

// encodeChunkFrame creates the application envelope shared by bulk and
// interactive-media chunks. Physical lanes are independent, so operationID is
// required to correlate bytes with a control header even when bytes arrive
// first. generation is zero for bulk and still-image operations.
func encodeChunkFrame(operationID uint64, generation uint32, data []byte) []byte {
	out := make([]byte, chunkEnvelopeSize+len(data))
	out[0] = binaryFrameFileChunk
	out[1] = chunkEnvelopeVersion
	binary.BigEndian.PutUint64(out[2:10], operationID)
	binary.BigEndian.PutUint32(out[10:14], generation)
	copy(out[chunkEnvelopeSize:], data)
	return out
}

func decodeChunkFrame(frame []byte) (uint64, uint32, []byte, error) {
	if len(frame) < chunkEnvelopeSize {
		return 0, 0, nil, fmt.Errorf("chunk envelope too short: %d", len(frame))
	}
	if frame[0] != binaryFrameFileChunk {
		return 0, 0, nil, fmt.Errorf("unexpected chunk frame type: 0x%02x", frame[0])
	}
	if frame[1] != chunkEnvelopeVersion {
		return 0, 0, nil, fmt.Errorf("unsupported chunk envelope version: %d", frame[1])
	}
	return binary.BigEndian.Uint64(frame[2:10]), binary.BigEndian.Uint32(frame[10:14]), append([]byte(nil), frame[chunkEnvelopeSize:]...), nil
}

func normalizePreviewQuality(quality string) (string, bool) {
	switch quality {
	case "", "preview":
		return "preview", true
	case "video":
		return "video", true
	default:
		return quality, false
	}
}

func (m *Manager) acquireBulk(requestID string) (uint64, bool) {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	if m.bulkClosed {
		return 0, false
	}
	if m.bulkTransfer.Load() {
		// Belongs to the rejected request, not the active download — omit active operation_id.
		m.sendError("bulk", requestID, "transfer in progress")
		return 0, false
	}
	operation := m.nextOperationID()
	m.download = Download{Start: time.Now(), Result: "failed"}
	m.bulkBytes.Store(0)
	m.bulkCommitted = false
	m.bulkNotified = false
	m.bulkCommittedBytes = 0
	m.recipientCancelled = false
	m.bulkCtx, m.bulkCancel = context.WithCancel(context.Background())
	m.bulkOperation.Store(operation)
	m.bulkTransfer.Store(true)
	return operation, true
}

func (m *Manager) bulkContext() context.Context {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	if m.bulkCtx == nil {
		return context.Background()
	}
	return m.bulkCtx
}

func (m *Manager) bulkPayloadSent(n int) {
	m.bulkBytes.Add(int64(n))
	m.payloadSent(n)
}

func (m *Manager) releaseBulk(operation uint64) {
	var report Download
	var res *downloadReservation
	var shouldNotify bool
	var notifyBytes int64
	m.bulkMu.Lock()
	if m.bulkOperation.Load() == operation {
		if m.bulkCancel != nil {
			m.bulkCancel()
		}
		report = m.download
		report.End = time.Now()
		report.Bytes = m.bulkBytes.Load()
		if m.recipientCancelled && report.Result != "sent" {
			report.Result = "cancelled"
		}
		if m.bulkCommitted && !m.bulkNotified {
			m.bulkNotified = true
			shouldNotify = true
			notifyBytes = m.bulkCommittedBytes
		}
		res = m.bulkReservation
		m.bulkReservation = nil
		m.bulkCommitted = false
		m.bulkNotified = false
		m.bulkCommittedBytes = 0
		m.bulkCancel, m.bulkCtx = nil, nil
		m.bulkOperation.Store(0)
		m.bulkTransfer.Store(false)
	}
	m.bulkMu.Unlock()
	res.Release()
	if shouldNotify && m.OnDownloadComplete != nil {
		m.OnDownloadComplete(notifyBytes)
	}
	// Persistence must never keep the next request waiting for the bulk slot.
	if report.ItemType != "" && m.OnDownloadEnded != nil {
		m.OnDownloadEnded(report)
	}
}

func (m *Manager) advanceBulkOperation(current uint64) (uint64, bool) {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	if !m.bulkTransfer.Load() || m.bulkOperation.Load() != current {
		return 0, false
	}
	next := m.nextOperationID()
	m.bulkOperation.Store(next)
	return next, true
}

func (m *Manager) finishAlbumBatch(batch *albumBatch, operationID uint64) {
	m.albumMu.Lock()
	if m.albumBatch == batch {
		m.albumBatch = nil
	}
	m.albumMu.Unlock()
	m.releaseBulk(operationID)
}

func (m *Manager) beginMediaIfNewer(parentOperation uint64, id, quality string, generation uint32) (context.Context, uint64, bool) {
	m.mediaMu.Lock()
	defer m.mediaMu.Unlock()
	if m.mediaClosed || m.mediaOperation.Load() != parentOperation || m.mediaID != id || m.mediaQuality != "video" || quality != "video" || generation <= m.currentGeneration.Load() {
		return nil, 0, false
	}
	// Preserve the admitted video session's reservation and committed state across seeks.
	res := m.mediaReservation
	committed := m.mediaCommitted
	ctx, operation, _ := m.beginMediaLocked(id, quality, generation, res)
	m.mediaCommitted = committed
	return ctx, operation, true
}

func (m *Manager) isCurrentMediaOperation(operation uint64, id, quality string) bool {
	m.mediaMu.Lock()
	defer m.mediaMu.Unlock()
	return operation != 0 && m.mediaOperation.Load() == operation && m.mediaID == id && m.mediaQuality == quality
}

func (m *Manager) beginMediaLocked(id, quality string, generation uint32, res *downloadReservation) (context.Context, uint64, *downloadReservation) {
	if m.mediaCancel != nil {
		m.mediaCancel()
	}
	oldRes := m.mediaReservation
	m.mediaReservation = res
	m.mediaCommitted = false
	ctx, cancel := context.WithCancel(context.Background())
	m.mediaCancel = cancel
	operation := m.nextOperationID()
	m.mediaOperation.Store(operation)
	m.mediaID, m.mediaQuality = id, quality
	m.currentGeneration.Store(generation)
	return ctx, operation, oldRes
}

func (m *Manager) commitMediaDownload(operation uint64, totalBytes int64) bool {
	m.mediaMu.Lock()
	if m.mediaClosed || m.mediaOperation.Load() != operation || m.mediaReservation == nil || m.mediaCommitted {
		m.mediaMu.Unlock()
		return false
	}
	res := m.mediaReservation
	m.mediaReservation = nil
	newCount, ok := res.Complete()
	if !ok {
		m.mediaMu.Unlock()
		return false
	}
	m.mediaCommitted = true
	if m.quota != nil {
		m.downloads.Store(int32(newCount))
	}
	m.mediaMu.Unlock()

	if m.OnDownloadComplete != nil {
		m.OnDownloadComplete(totalBytes)
	}
	return true
}

func (m *Manager) nextOperationID() uint64 {
	for {
		if op := m.operationSequence.Add(1); op != 0 {
			return op
		}
	}
}

func operationIDString(operation uint64) string {
	return strconv.FormatUint(operation, 10)
}

func (m *Manager) finishMedia(operation uint64) {
	var res *downloadReservation
	m.mediaMu.Lock()
	if m.mediaOperation.Load() == operation {
		if m.mediaCancel != nil {
			m.mediaCancel()
		}
		m.mediaCancel = nil
		res = m.mediaReservation
		m.mediaReservation = nil
	}
	m.mediaMu.Unlock()
	res.Release()
}

func waitBackpressure(ctx context.Context, endpoint multilane.Endpoint) error {
	for endpoint.BufferedAmount() > maxBuffer {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleepInterval):
		}
	}
	return ctx.Err()
}

func (m *Manager) sendWithBackpressure(ctx context.Context, endpoint multilane.Endpoint, class multilane.TrafficClass, data []byte) error {
	if err := waitBackpressure(ctx, endpoint); err != nil {
		return err
	}
	return endpoint.SendBinaryClass(class, data)
}

func (m *Manager) sendInteractiveMedia(ctx context.Context, operation uint64, data []byte) error {
	if err := waitBackpressure(ctx, m.media); err != nil {
		return err
	}
	// Serialize the active-operation check with beginMediaLocked so stale bytes
	// cannot follow a replacement header.
	m.mediaMu.Lock()
	defer m.mediaMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.mediaOperation.Load() != operation {
		return context.Canceled
	}
	return m.media.SendBinaryClass(multilane.ClassInteractiveMedia, data)
}

func (m *Manager) sendControl(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.control.SendText(string(data))
}

func (m *Manager) sendFileHeader(name string, size int64, mimeType, sha1, requestID string, operationID uint64) error {
	msg := ctrl{
		"type": "file_header", "name": name, "size": size, "mimeType": mimeType,
		"binary_envelope": true, "scope": "bulk", "operation_id": operationIDString(operationID),
	}
	if sha1 != "" {
		msg["sha1"] = sha1
	}
	if requestID != "" {
		msg["request_id"] = requestID
	}
	return m.sendControl(msg)
}

func (m *Manager) sendChunkEnd(requestID string, operationID uint64, bytesSent, totalChunks int64) error {
	msg := ctrl{
		"type": "chunk_end", "scope": "bulk",
		"operation_id": operationIDString(operationID), "bytes_sent": strconv.FormatInt(bytesSent, 10),
	}
	if requestID != "" {
		msg["request_id"] = requestID
	}
	if totalChunks >= 0 {
		msg["total_chunks"] = totalChunks
	}
	return m.sendControl(msg)
}

func (m *Manager) sendPreviewHeader(operation uint64, id, mimeType, requestID string, size int64, generation *int, byteOffset *int64) error {
	hdr := ctrl{
		"type": "asset_preview_header", "id": id, "mimeType": mimeType, "size": size,
		"binary_envelope": true, "scope": "media", "operation_id": operationIDString(operation),
	}
	if requestID != "" {
		hdr["request_id"] = requestID
	}
	if generation != nil {
		hdr["generation"] = *generation
	}
	if byteOffset != nil {
		hdr["byte_offset"] = *byteOffset
	}
	return m.sendMediaControlIfCurrent(operation, hdr)
}

func (m *Manager) failBulk(operation uint64, requestID, message string) {
	m.sendBulkErrorIfActive(operation, requestID, message)
	m.releaseBulk(operation)
}

func (m *Manager) sendMediaControlIfCurrent(operation uint64, v any) error {
	data, _ := json.Marshal(v)
	// Hold mediaMu so the active-operation check and lifecycle send are atomic
	// relative to replacement.
	m.mediaMu.Lock()
	defer m.mediaMu.Unlock()
	if m.mediaOperation.Load() != operation {
		return context.Canceled
	}
	return m.control.SendText(string(data))
}

func (m *Manager) sendMediaErrorIfActive(operation uint64, requestID, message string) {
	m.mediaMu.Lock()
	defer m.mediaMu.Unlock()
	if m.mediaOperation.Load() == operation && operation != 0 {
		m.sendErrorOp("media", requestID, operation, message)
	}
}

func (m *Manager) sendBulkErrorIfActive(operation uint64, requestID, message string) {
	m.bulkMu.Lock()
	defer m.bulkMu.Unlock()
	if m.bulkOperation.Load() == operation && m.bulkTransfer.Load() && operation != 0 {
		m.sendErrorOp("bulk", requestID, operation, message)
	}
}

func (m *Manager) sendError(scope, requestID, message string) {
	m.sendErrorOp(scope, requestID, 0, message)
}

func (m *Manager) sendErrorOp(scope, requestID string, operation uint64, message string) {
	msg := ctrl{"type": "error", "scope": scope, "message": message}
	if requestID != "" {
		msg["request_id"] = requestID
	}
	if operation != 0 {
		msg["operation_id"] = operationIDString(operation)
	}
	_ = m.sendControl(msg)
}
