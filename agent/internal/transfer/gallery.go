package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"log"
	"slices"
	"sync"

	"sharebridge/agent/internal/multilane"
)

const (
	maxThumbnailBatch   = 120
	thumbnailWorkers    = 6
	thumbnailIndexBytes = 2
)

// sendGallery sends the album's items on the control channel, in parts.
func (m *manager) sendGallery() {
	if m.Gallery == nil {
		_ = m.send(m.ctx, multilane.Control, message{"type": "hello"})
		return
	}
	gallery, err := m.Gallery.ListGallery(m.ctx)
	if err != nil {
		log.Printf("transfer: gallery unavailable: %v", err)
		_ = m.send(m.ctx, multilane.Control, message{
			"type": "error", "message": "Could not open this album. Try again or ask the sender for a new link.",
		})
		return
	}
	items := gallery.Items
	if len(items) > maxGalleryItems {
		log.Printf("transfer: showing %d of %d gallery items", maxGalleryItems, len(items))
		items = items[:maxGalleryItems]
	}
	m.items <- items

	encoded := []json.RawMessage{} // an empty album is [], not null
	size := 0
	flush := func(more bool) error {
		part := message{"type": "thumbnail_list", "items": encoded, "more": more}
		if !more {
			part["albumName"], part["albumDescription"] = gallery.AlbumName, gallery.AlbumDescription
		}
		encoded, size = []json.RawMessage{}, 0
		return m.send(m.ctx, multilane.Control, part)
	}
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			log.Printf("transfer: encode gallery item: %v", err)
			return
		}
		if size > 0 && size+len(data) > maxListPart {
			if flush(true) != nil {
				return
			}
		}
		encoded = append(encoded, data)
		size += len(data)
	}
	if flush(false) == nil {
		log.Printf("transfer: gallery sent items=%d", len(items))
	}
}

// sendThumbnails answers one batch on the thumbs channel.
func (m *manager) sendThumbnails(j *job) {
	if m.expired(j.ctx, multilane.Thumbs, j.RequestID) {
		return
	}
	var items []GalleryItem
	select {
	case items = <-m.items:
		m.items <- items
	default: // the page asked before it got the list
	}
	if j.Start < 0 || j.Start >= len(items) || j.Count < 1 || j.Count > maxThumbnailBatch {
		m.sendError(j.ctx, multilane.Thumbs, j.RequestID, "thumbnail batch range invalid")
		return
	}
	batch := items[j.Start:min(j.Start+j.Count, len(items))]

	type result struct {
		index int
		frame []byte
	}
	// Workers stop when the send loop does.
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	next := make(chan int, len(batch))
	for i := range batch {
		next <- i
	}
	close(next)
	results := make(chan result)
	var workers sync.WaitGroup
	for range min(len(batch), thumbnailWorkers) {
		workers.Go(func() {
			for i := range next {
				index := j.Start + i
				frame := bytes.NewBuffer(binary.BigEndian.AppendUint16(nil, uint16(index)))
				_, err := m.Gallery.GetThumbnail(ctx, batch[i].ID, frame)
				r := result{index, frame.Bytes()}
				if err != nil || frame.Len() > multilane.MaxMessage {
					if ctx.Err() == nil {
						log.Printf("transfer: thumbnail failed index=%d id=%s bytes=%d: %v", index, batch[i].ID, frame.Len(), err)
					}
					r.frame = nil
				}
				select {
				case results <- r:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	go func() {
		workers.Wait()
		close(results)
	}()

	failed := []int{}
	for r := range results {
		if r.frame == nil {
			failed = append(failed, r.index)
			continue
		}
		if m.channels.Send(j.ctx, multilane.Thumbs, multilane.Bytes, r.frame) != nil {
			return
		}
		m.payloadSent(len(r.frame) - thumbnailIndexBytes)
	}
	slices.Sort(failed)
	_ = m.send(j.ctx, multilane.Thumbs, message{
		"type": "thumbnail_batch_complete", "request_id": j.RequestID,
		"start": j.Start, "count": len(batch), "failed_indices": failed,
	})
}
