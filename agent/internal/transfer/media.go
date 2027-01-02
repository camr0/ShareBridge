package transfer

import (
	"context"
	"io"
	"log"
	"sync"
	"time"

	"sharebridge/agent/internal/multilane"
)

// seekStartTimeout is longer than the Immich client's 30s header timeout, so that
// error wins.
const seekStartTimeout = 45 * time.Second

// preview is one request on the media channel.
type preview struct {
	request
	ctx    context.Context
	cancel context.CancelFunc
}

// mediaChannel holds the one preview that may send and the seek that may replace it.
type mediaChannel struct {
	mu      sync.Mutex
	current *preview // also once sent in full, since it can still be seeked
	seek    *preview
	turn    chan struct{} // full while a preview sends its stream
}

// replace makes next the current preview, if it was not cancelled meanwhile.
func (c *mediaChannel) replace(next *preview) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if next.ctx.Err() != nil {
		return false
	}
	if c.current != nil {
		c.current.cancel()
	}
	if c.seek != nil && c.seek != next {
		c.seek.cancel()
	}
	c.current, c.seek = next, nil
	return true
}

// enter waits for the stream that p replaced to stop. A p that is replaced itself
// gives up, so only one ever waits.
func (c *mediaChannel) enter(p *preview) bool {
	select {
	case c.turn <- struct{}{}:
		return true
	case <-p.ctx.Done():
		return false
	}
}

func (c *mediaChannel) leave() { <-c.turn }

func (c *mediaChannel) cancel(requestID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seek != nil && c.seek.RequestID == requestID {
		c.seek.cancel()
		c.seek = nil
	}
	if c.current != nil && c.current.RequestID == requestID {
		c.current.cancel()
		c.current = nil
	}
}

func (m *manager) newPreview(req request) *preview {
	p := &preview{request: req}
	p.ctx, p.cancel = context.WithCancel(m.ctx)
	return p
}

// startPreview replaces everything on the media channel.
func (m *manager) startPreview(req request) {
	p := m.newPreview(req)
	m.media.replace(p)
	go func() {
		defer p.cancel()
		if !m.media.enter(p) {
			return
		}
		defer m.media.leave()
		if !m.expired(p.ctx, multilane.Media, p.RequestID) {
			m.runPreview(p)
		}
	}()
}

func (m *manager) runPreview(p *preview) {
	quality := p.Quality
	if quality == "" {
		quality = "preview"
	}
	if m.Gallery == nil || p.ID == "" || (quality != "preview" && quality != "video") {
		m.sendError(p.ctx, multilane.Media, p.RequestID, "unsupported preview request")
		return
	}
	header := message{"id": p.ID, "byte_offset": 0, "mimeType": "image/jpeg", "size": 0}
	if quality == "video" {
		// Immich may stream a transcoded copy, so only its own length is right.
		header["mimeType"] = "video/mp4"
		if size, err := m.Gallery.HeadVideoPlayback(p.ctx, p.ID); err == nil {
			header["size"] = size
		}
	} else if _, size, _, err := m.Gallery.GetAssetInfo(p.ctx, p.ID); err == nil {
		header["size"] = size
	}
	src := open(p.ctx, func(ctx context.Context, w io.Writer) error {
		_, err := m.Gallery.GetAsset(ctx, p.ID, quality, w)
		return err
	})
	defer src.Close()
	m.streamPreview(p, header, src, nil)
}

// startSeek asks the backend for the rest of a video from an offset. The running
// stream goes on until the backend has answered, so a refused seek costs nothing.
func (m *manager) startSeek(req request) {
	p := m.newPreview(req)
	m.media.mu.Lock()
	valid := m.media.current != nil && m.media.current.ID == req.ID
	// An invalid one too, so that refusals cannot pile up while the channel is full.
	if m.media.seek != nil {
		m.media.seek.cancel()
	}
	m.media.seek = p
	m.media.mu.Unlock()
	go func() {
		defer p.cancel()
		if m.expired(p.ctx, multilane.Media, p.RequestID) {
			return
		}
		if !valid || m.Gallery == nil || req.Quality != "video" || req.StartOffset < 0 {
			m.sendError(p.ctx, multilane.Media, p.RequestID, "preview seek failed")
			return
		}
		m.runSeek(p)
	}()
}

func (m *manager) runSeek(p *preview) {
	src := open(p.ctx, func(ctx context.Context, w io.Writer) error {
		_, err := m.Gallery.GetAssetRange(ctx, p.ID, p.Quality, p.StartOffset, w)
		return err
	})
	defer src.Close()
	late := time.AfterFunc(seekStartTimeout, func() { src.CloseWithError(context.DeadlineExceeded) })
	first, err := src.Next()
	late.Stop()
	if err != nil {
		log.Printf("transfer: seek failed id=%s start_offset=%d: %v", p.ID, p.StartOffset, err)
		m.sendError(p.ctx, multilane.Media, p.RequestID, "preview seek failed")
		return
	}
	if !m.media.replace(p) || !m.media.enter(p) {
		return
	}
	defer m.media.leave()
	m.streamPreview(p, message{
		"id": p.ID, "byte_offset": p.StartOffset, "mimeType": "video/mp4", "size": 0,
	}, src, first)
}

func (m *manager) streamPreview(p *preview, header message, src source, first []byte) {
	header["type"], header["request_id"] = "asset_preview_header", p.RequestID
	if m.send(p.ctx, multilane.Media, header) != nil {
		return
	}
	sent, err := m.copyChunks(p.ctx, multilane.Media, src, first)
	if p.ctx.Err() != nil {
		return
	}
	log.Printf("transfer: preview ended id=%s offset=%d bytes=%d err=%v", p.ID, p.StartOffset, sent, err)
	if err != nil {
		m.sendError(p.ctx, multilane.Media, p.RequestID, "preview failed")
		return
	}
	_ = m.sendEnd(p.ctx, multilane.Media, p.RequestID, sent)
}
