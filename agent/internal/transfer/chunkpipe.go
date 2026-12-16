package transfer

import (
	"context"
	"encoding/binary"
	"io"
	"log"
	"sync"

	"sharebridge/agent/internal/multilane"
)

// chunkPipe is an io.Pipe that hands the reader ready-framed chunks. The reader
// takes everything already buffered (up to chunkSize) and blocks only while
// nothing is, so a fast backend yields full chunks while a stalled one never
// holds back bytes it has already produced.
type chunkPipe struct {
	mu     sync.Mutex
	cond   sync.Cond
	frame  []byte // envelope + buffered payload, filled by the writer
	spare  []byte // frame last returned by Next; reused on the following Next
	err    error  // writer's terminal error; io.EOF on success
	closed bool   // reader gone
}

func newChunkPipe(operationID uint64) *chunkPipe {
	p := &chunkPipe{frame: newChunkFrameBuffer(operationID), spare: newChunkFrameBuffer(operationID)}
	p.cond.L = &p.mu
	return p
}

func newChunkFrameBuffer(operationID uint64) []byte {
	frame := make([]byte, chunkEnvelopeSize, chunkEnvelopeSize+chunkSize)
	frame[0] = binaryFrameFileChunk
	frame[1] = chunkEnvelopeVersion
	binary.BigEndian.PutUint64(frame[2:10], operationID)
	return frame
}

func (p *chunkPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for len(b) > 0 {
		for len(p.frame) == cap(p.frame) && !p.closed {
			p.cond.Wait()
		}
		if p.closed {
			return written, io.ErrClosedPipe
		}
		n := copy(p.frame[len(p.frame):cap(p.frame)], b)
		p.frame = p.frame[:len(p.frame)+n]
		b = b[n:]
		written += n
		p.cond.Broadcast()
	}
	return written, nil
}

// CloseWithError ends the writer side; nil means a clean EOF.
func (p *chunkPipe) CloseWithError(err error) {
	if err == nil {
		err = io.EOF
	}
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

// Close ends the reader side, unblocking and failing the writer.
func (p *chunkPipe) Close() {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

// Next returns the buffered frame, valid until the next call, or the writer's
// terminal error once all buffered bytes have been returned.
func (p *chunkPipe) Next() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.frame) == chunkEnvelopeSize && p.err == nil {
		p.cond.Wait()
	}
	if len(p.frame) == chunkEnvelopeSize {
		return nil, p.err
	}
	out := p.frame
	p.frame, p.spare = p.spare[:chunkEnvelopeSize], out
	p.cond.Broadcast()
	return out, nil
}

// pumpBulk streams produce's output over the fastest available bulk transport:
//  1. Tier-1 direct WebTransport (HTTP/3 QUIC) -> returns totalChunks = -2.
//  2. Tier-2 striped multi-PC WebRTC -> returns totalChunks >= 0.
//  3. Tier-3 legacy 0x10 / relay -> returns totalChunks = -1.
//
// sendFailed reports that err came from the transport rather than from produce.
func (m *Manager) pumpBulk(ctx context.Context, operationID uint64, produce func(io.Writer) error) (total int64, totalChunks int64, sendFailed bool, err error) {
	if m.wtHost != nil && m.wtHost.HasWebTransport() {
		stream, openErr := m.wtHost.OpenWebTransportBulkStream(ctx, operationID)
		if openErr == nil {
			return m.pumpBulkWebTransport(ctx, operationID, stream, produce)
		}
		log.Printf("transfer: webtransport bulk stream open failed (falling back): %v", openErr)
		m.wtHost.CloseWebTransport()
	}
	if m.isStripedEnabled() {
		return m.pumpBulkStriped(ctx, operationID, produce)
	}
	pipe := newChunkPipe(operationID)
	defer pipe.Close()
	// A stalled backend must not hide a disconnect.
	stop := context.AfterFunc(ctx, func() { pipe.CloseWithError(ctx.Err()) })
	defer stop()
	go func() { pipe.CloseWithError(produce(pipe)) }()
	for {
		frame, readErr := pipe.Next()
		if readErr != nil {
			if readErr == io.EOF {
				return total, -1, false, nil
			}
			return total, -1, false, readErr
		}
		total += int64(len(frame) - chunkEnvelopeSize)
		if sendErr := m.sendWithBackpressure(ctx, m.bulk, multilane.ClassBulk, frame); sendErr != nil {
			return total, -1, true, sendErr
		}
		m.bulkPayloadSent(len(frame) - chunkEnvelopeSize)
	}
}
