package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
)

func TestPayloadSentCountsFileBytesWithoutFraming(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 2*chunkSize+123)
	for _, tc := range []struct {
		name, request, done string
	}{
		{"bulk", `{"type":"asset_request","id":"a","quality":"original","request_id":"r"}`, "chunk_end"},
		{"media", `{"type":"asset_preview_request","id":"a","quality":"preview","request_id":"r"}`, "asset_preview_end"},
		{"thumbnails", `{"type":"thumbnail_batch_request","start":0,"count":1,"request_id":"r"}`, "thumbnail_batch_complete"},
	} {
		for _, sendFails := range []bool{false, true} {
			name, want := tc.name, int64(len(payload))
			if sendFails {
				name, want = name+" send fails", 0
			}
			t.Run(name, func(t *testing.T) {
				channels := newMockChannelSet()
				channels.bulk.binaryError, channels.media.binaryError = sendFails, sendFails
				manager := NewGalleryManager(channels, &mockGalleryClient{
					gallery:   Gallery{Items: []GalleryItem{{ID: "a", Name: "a.jpg"}}},
					thumbnail: payload,
					file:      payload,
				}, 0)
				manager.thumbnailGrace = time.Hour
				var sent atomic.Int64
				manager.OnPayloadSent = func(n int) { sent.Add(int64(n)) }
				manager.sendGallery()
				manager.HandleMessage([]byte(tc.request))

				require.Eventually(t, func() bool {
					bulkIdle := !manager.bulkTransfer.Load()
					manager.mediaMu.Lock()
					mediaIdle := manager.mediaCancel == nil
					manager.mediaMu.Unlock()
					finished := sendFails && tc.name != "thumbnails"
					return bulkIdle && mediaIdle && (finished || channels.control.hasTextType(tc.done))
				}, time.Second, time.Millisecond)
				require.Equal(t, want, sent.Load())
			})
		}
	}
}

func TestPayloadSentCountsStripedChunksOnce(t *testing.T) {
	const chunks = 20
	payload := bytes.Repeat([]byte("x"), (chunks-1)*chunkSize+123)

	var mu sync.Mutex
	attempts := make(map[uint64]int)
	accepted := 0
	received := make(map[uint64]bool)
	var next uint64
	var channels *mockStripeChannelSet
	onSend := func(_ int, frame []byte) error {
		index := binary.BigEndian.Uint64(frame[14:22])
		mu.Lock()
		defer mu.Unlock()
		attempts[index]++
		if index == 3 && attempts[index] == 1 {
			return errors.New("stripe died before accepting the chunk")
		}
		accepted++
		if index == 1 && attempts[index] == 1 {
			return nil // accepted, then lost in transit
		}
		received[index] = true
		for received[next] {
			next++
		}
		go channels.primary.deliverAck(binary.BigEndian.Uint64(frame[2:10]), next, 0)
		return nil
	}
	channels = &mockStripeChannelSet{
		control: &stripeTestEndpoint{lane: multilane.LaneControl},
		media:   &stripeTestEndpoint{lane: multilane.LaneMedia},
		bulk:    &stripeTestEndpoint{lane: multilane.LaneBulk},
		primary: &mockBulkStripe{id: 0, open: true, onSend: onSend},
		aux:     []*mockBulkStripe{{id: 1, open: true, onSend: onSend}, {id: 2, open: true, onSend: onSend}},
	}
	manager := NewManager(channels, &mockMemStorage{data: payload}, 0)
	var sent atomic.Int64
	manager.OnPayloadSent = func(n int) { sent.Add(int64(n)) }
	done := make(chan struct{})
	manager.OnDownloadComplete = func(int64) { close(done) }

	manager.HandleMessage([]byte(`{"type":"direct_caps","striped_bulk":true,"max_stripes":3}`))
	manager.HandleMessage([]byte(`{"type":"direct_rtt","rtt_ms":5}`))
	manager.HandleMessage([]byte(`{"type":"file_request","path":"/test.bin","request_id":"r"}`))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("striped transfer did not finish")
	}
	require.Greater(t, accepted, chunks, "expected a hedged resend")
	require.EqualValues(t, len(payload), sent.Load())
}

// cappedStream accepts limit bytes, then fails.
type cappedStream struct{ limit int }

func (s *cappedStream) Write(p []byte) (int, error) {
	n := min(len(p), s.limit)
	s.limit -= n
	if n < len(p) {
		return n, errors.New("stream reset")
	}
	return n, nil
}

func (s *cappedStream) Close() error { return nil }

func TestPayloadSentCountsWebTransportBytesTheStreamAccepted(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 2*wtWriteBufferSize+123)
	producers := map[string]func(io.Writer) error{
		"buffered writes": func(w io.Writer) error {
			for rest := payload; len(rest) > 0; {
				n := min(len(rest), 1000)
				if _, err := w.Write(rest[:n]); err != nil {
					return err
				}
				rest = rest[n:]
			}
			return nil
		},
		"copy": func(w io.Writer) error {
			_, err := io.Copy(w, struct{ io.Reader }{bytes.NewReader(payload)})
			return err
		},
	}
	for name, produce := range producers {
		for _, limit := range []int{len(payload), wtWriteBufferSize + 7} {
			t.Run(name, func(t *testing.T) {
				manager := NewManager(&mockWTChannelSet{mockStripeChannelSet: &mockStripeChannelSet{
					control: &stripeTestEndpoint{}, media: &stripeTestEndpoint{}, bulk: &stripeTestEndpoint{},
					primary: &mockBulkStripe{},
				}}, &mockMemStorage{}, 0)
				sent := 0
				manager.OnPayloadSent = func(n int) { sent += n }

				_, _, failed, _ := manager.pumpBulkWebTransport(context.Background(), 1, &cappedStream{limit: limit}, produce)
				require.Equal(t, limit < len(payload), failed)
				require.Equal(t, limit, sent)
			})
		}
	}
}
