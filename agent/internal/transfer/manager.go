// Package transfer answers a recipient's requests. docs/channels.md describes the
// messages. Each data channel has one worker, and only it sends there, so a full
// channel never delays the control handler or another channel.
package transfer

import (
	"context"
	"encoding/json"
	"io"
	"log"

	"sharebridge/agent/internal/multilane"
)

const (
	maxGalleryItems = 65536 // thumbnails are numbered with a u16
	maxListPart     = 256 * 1024
	// maxQueued requests per channel is far more than the page ever has open.
	maxQueued = 256

	// chunkSize fills one frame.
	chunkSize = multilane.MaxFrameData
)

// Channels is the part of multilane.Set that transfers use.
type Channels interface {
	Send(ctx context.Context, channel multilane.Channel, kind multilane.Kind, payload []byte) error
	OnControl(func([]byte))
	Context() context.Context
	Close() error
}

// Config is what one recipient may request. Gallery or Storage is set.
type Config struct {
	Gallery GalleryBackend
	Storage StorageBackend
	Quota   DownloadQuota

	// Expired reports that the share has ended. OnExpired runs when a request is
	// refused for that reason or for the download limit.
	Expired   func() bool
	OnExpired func()
	// OnDownloadEnded gets every download that started, whatever its result.
	OnDownloadEnded func(Download)
	// OnDownloadComplete runs when a download was sent in full.
	OnDownloadComplete func(bytesTransferred int64)
	// OnPayloadSent runs on the send path, so it must not block.
	OnPayloadSent func(n int)
}

type request struct {
	Type        string `json:"type"`
	RequestID   string `json:"request_id"`
	ID          string `json:"id"`
	Path        string `json:"path"`
	Quality     string `json:"quality"`
	StartOffset int64  `json:"start_offset"`
	Start       int    `json:"start"`
	Count       int    `json:"count"`
}

// message is what goes to the page as JSON.
type message map[string]any

type manager struct {
	Config
	channels  Channels
	ctx       context.Context
	downloads *queue
	thumbs    *queue
	media     mediaChannel
	items     chan []GalleryItem // holds the gallery once it is loaded
}

// Start serves requests until the channels close.
func Start(channels Channels, cfg Config) {
	m := &manager{Config: cfg, channels: channels, ctx: channels.Context(), items: make(chan []GalleryItem, 1)}
	m.media.turn = make(chan struct{}, 1)
	m.downloads, m.thumbs = newQueue(m.ctx), newQueue(m.ctx)
	go m.downloads.work(m.download)
	go m.sendGallery()
	go m.thumbs.work(m.sendThumbnails)
	channels.OnControl(m.handleControl)
}

// handleControl only records and cancels. Anything that could wait is left to the
// workers, so a cancel always gets through.
func (m *manager) handleControl(data []byte) {
	var req request
	if err := json.Unmarshal(data, &req); err != nil || req.RequestID == "" {
		log.Printf("transfer: ignoring malformed request of %d bytes", len(data))
		return
	}
	accepted := true
	switch req.Type {
	case "file_request", "asset_request", "album_download_request", "list_request":
		accepted = m.downloads.add(req)
	case "thumbnail_batch_request":
		accepted = m.thumbs.add(req)
	case "asset_preview_request":
		m.startPreview(req)
	case "asset_preview_seek":
		m.startSeek(req)
	case "cancel":
		m.downloads.cancel(req.RequestID)
		m.thumbs.cancel(req.RequestID)
		m.media.cancel(req.RequestID)
	default:
		log.Printf("transfer: unknown request type %q", req.Type)
	}
	if !accepted {
		log.Printf("transfer: closing connection with too many requests")
		_ = m.channels.Close()
	}
}

func (m *manager) send(ctx context.Context, channel multilane.Channel, msg message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return m.channels.Send(ctx, channel, multilane.Text, data)
}

func (m *manager) sendError(ctx context.Context, channel multilane.Channel, requestID, text string) {
	_ = m.send(ctx, channel, message{"type": "error", "request_id": requestID, "message": text})
}

func (m *manager) sendEnd(ctx context.Context, channel multilane.Channel, requestID string, sent int64) error {
	return m.send(ctx, channel, message{"type": "end", "request_id": requestID, "bytes_sent": sent})
}

// expired answers the request itself when the share has ended.
func (m *manager) expired(ctx context.Context, channel multilane.Channel, requestID string) bool {
	if m.Expired == nil || !m.Expired() {
		return false
	}
	m.sendError(ctx, channel, requestID, "share has expired")
	if m.OnExpired != nil {
		m.OnExpired()
	}
	return true
}

func (m *manager) payloadSent(n int) {
	if m.OnPayloadSent != nil {
		m.OnPayloadSent(n)
	}
}

// source is the output of a backend call, read in chunks.
type source struct {
	*chunkPipe
	stop func() bool
}

// open runs produce in the background. A cancelled ctx ends the chunks at once,
// even if the backend does not notice.
func open(ctx context.Context, produce func(context.Context, io.Writer) error) source {
	pipe := newChunkPipe()
	go func() { pipe.CloseWithError(produce(ctx, pipe)) }()
	return source{pipe, context.AfterFunc(ctx, func() { pipe.CloseWithError(ctx.Err()) })}
}

func (s source) Close() {
	s.stop()
	s.chunkPipe.Close()
}

// copyChunks sends first, if any, and then the rest of src.
func (m *manager) copyChunks(ctx context.Context, channel multilane.Channel, src source, first []byte) (sent int64, err error) {
	for chunk := first; ; {
		if len(chunk) > 0 {
			// A download may not be cancelled for free once its last chunk went out, so
			// know which one that is before sending it.
			last := channel == multilane.Bulk && src.Last()
			if err := m.channels.Send(ctx, channel, multilane.Bytes, chunk); err != nil {
				return sent, err
			}
			sent += int64(len(chunk))
			m.payloadSent(len(chunk))
			if last {
				return sent, nil
			}
		}
		if chunk, err = src.Next(); err == io.EOF {
			return sent, ctx.Err()
		} else if err != nil {
			return sent, err
		}
	}
}
