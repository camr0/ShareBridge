package transfer

import (
	"io"
	"sync"
)

// chunkPipe is an io.Pipe that hands the reader whole chunks. The reader takes
// everything already buffered (up to chunkSize) and blocks only while nothing is,
// so a fast backend yields full chunks while a stalled one never holds back bytes
// it has already produced.
type chunkPipe struct {
	mu     sync.Mutex
	cond   sync.Cond
	chunk  []byte // filled by the writer
	spare  []byte // last returned by Next, reused on the following Next
	err    error  // writer's terminal error; io.EOF on success
	closed bool   // reader gone
}

func newChunkPipe() *chunkPipe {
	p := &chunkPipe{chunk: make([]byte, 0, chunkSize), spare: make([]byte, 0, chunkSize)}
	p.cond.L = &p.mu
	return p
}

func (p *chunkPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for len(b) > 0 {
		for len(p.chunk) == cap(p.chunk) && !p.closed {
			p.cond.Wait()
		}
		if p.closed {
			return written, io.ErrClosedPipe
		}
		n := copy(p.chunk[len(p.chunk):cap(p.chunk)], b)
		p.chunk = p.chunk[:len(p.chunk)+n]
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

// Next returns the buffered chunk, valid until the next call, or the writer's
// terminal error once all buffered bytes have been returned.
func (p *chunkPipe) Next() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.chunk) == 0 && p.err == nil {
		p.cond.Wait()
	}
	if len(p.chunk) == 0 {
		return nil, p.err
	}
	out := p.chunk
	p.chunk, p.spare = p.spare[:0], out
	p.cond.Broadcast()
	return out, nil
}

// Last waits until the writer ended or wrote more, and reports whether the chunk
// from Next was the end of complete output. That chunk stays valid.
func (p *chunkPipe) Last() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.chunk) == 0 && p.err == nil {
		p.cond.Wait()
	}
	return len(p.chunk) == 0 && p.err == io.EOF
}
