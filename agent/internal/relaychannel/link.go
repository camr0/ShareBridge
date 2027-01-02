package relaychannel

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"sharebridge/agent/internal/multilane"
)

const (
	// queueBytes per channel keeps the socket busy without adding much delay.
	queueBytes = 256 * 1024
	// controlBurst stops a flood of control frames from starving data.
	controlBurst = 8
	closeTimeout = 2 * time.Second
)

// weights share the socket between data channels that have something to send.
var weights = [multilane.Channels]float64{multilane.Media: 12, multilane.Thumbs: 6, multilane.Bulk: 4}

type frameQueue struct {
	frames [][]byte
	bytes  int
	// pass is how much of its share the channel has used. The lowest goes next.
	pass float64
}

// relayLink writes the frames of all channels to one WebSocket.
type relayLink struct {
	mu      sync.Mutex
	conn    *websocket.Conn
	closed  bool
	queues  [multilane.Channels]frameQueue
	now     float64 // pass of the last data frame sent
	burst   int
	changed chan struct{} // closed and replaced whenever a queue shrinks
	work    chan struct{}
	done    chan struct{}
}

func newRelayLink() *relayLink {
	return &relayLink{changed: make(chan struct{}), work: make(chan struct{}, 1), done: make(chan struct{})}
}

func (l *relayLink) attach(conn *websocket.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.conn = conn
	return true
}

func (l *relayLink) Close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	conn := l.conn
	close(l.done)
	l.mu.Unlock()
	if conn != nil {
		// Closing politely waits for the other side, which callers must not.
		go func() {
			timer := time.AfterFunc(closeTimeout, func() { conn.CloseNow() })
			defer timer.Stop()
			_ = conn.Close(websocket.StatusNormalClosure, "relay closed")
		}()
	}
}

func (l *relayLink) WriteFrame(ctx context.Context, channel multilane.Channel, buf []byte) error {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return multilane.ErrClosed
		}
		queue := &l.queues[channel]
		if queue.bytes < queueBytes {
			if len(queue.frames) == 0 {
				queue.pass = max(queue.pass, l.now) // idle time earns no credit
			}
			queue.frames = append(queue.frames, buf)
			queue.bytes += len(buf)
			l.mu.Unlock()
			select {
			case l.work <- struct{}{}:
			default:
			}
			return nil
		}
		changed := l.changed
		l.mu.Unlock()
		select {
		case <-changed:
		case <-l.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// next takes the frame to send: control first, then data by weight.
func (l *relayLink) next() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	data := -1
	for channel := range l.queues {
		if weights[channel] > 0 && len(l.queues[channel].frames) > 0 &&
			(data < 0 || l.queues[channel].pass < l.queues[data].pass) {
			data = channel
		}
	}
	for _, channel := range []multilane.Channel{multilane.Internal, multilane.Control} {
		if len(l.queues[channel].frames) > 0 && (data < 0 || l.burst < controlBurst) {
			l.burst++
			return l.pop(int(channel))
		}
	}
	l.burst = 0
	if data < 0 {
		return nil
	}
	l.now = l.queues[data].pass
	buf := l.pop(data)
	l.queues[data].pass += float64(len(buf)) / weights[data]
	return buf
}

func (l *relayLink) pop(channel int) []byte {
	queue := &l.queues[channel]
	buf := queue.frames[0]
	queue.frames[0] = nil
	queue.frames = queue.frames[1:]
	queue.bytes -= len(buf)
	close(l.changed)
	l.changed = make(chan struct{})
	return buf
}

func (l *relayLink) writeLoop(send *noise.CipherState) error {
	for {
		buf := l.next()
		if buf == nil {
			select {
			case <-l.work:
				continue
			case <-l.done:
				return nil
			}
		}
		// Encrypt in place. The record header goes into the headroom before it.
		const head = multilane.Headroom - frameHeaderBytes
		sealed, err := send.Encrypt(buf[:multilane.Headroom], nil, buf[multilane.Headroom:])
		if err != nil {
			return fmt.Errorf("encrypt: %w", err)
		}
		sealed[head] = FrameRecord
		binary.BigEndian.PutUint32(sealed[head+1:], uint32(len(sealed)-multilane.Headroom))
		if err := l.conn.Write(context.Background(), websocket.MessageBinary, sealed[head:]); err != nil {
			return err
		}
	}
}
