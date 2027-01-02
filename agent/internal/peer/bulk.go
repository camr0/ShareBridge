package peer

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"sharebridge/agent/internal/multilane"
)

const (
	sequenceBytes = 8
	ackBytes      = 16 // next sequence u64, received bytes u64

	highRTTThreshold       = 30 * time.Millisecond
	defaultRTT             = 30 * time.Millisecond // until the first pong
	minStripeHighWater     = 64 * 1024             // so slow links never over-buffer
	initialStripeHighWater = 512 * 1024            // before the rate is measured
	singleStripeHighWater  = 2 * 1024 * 1024
	multiStripeHighWater   = 768 * 1024

	maxQueuedFrames = 8
	// resendFrontier is how many frames from the oldest missing one may be resent
	// on a timeout. Later ones have mostly arrived and only wait for it.
	resendFrontier  = 4
	maxResendDelay  = 2 * time.Second
	resendTick      = 15 * time.Millisecond
	pacerIdleReset  = time.Second
	rateWindow      = 100 * time.Millisecond
	bufferPollDelay = 5 * time.Millisecond
)

var errBadAck = errors.New("acknowledgement for bulk that was never sent")

// stripe is one DataChannel that can carry bulk. Stripe 0 is the primary connection.
type stripe interface {
	Send([]byte) error
	BufferedAmount() uint64
	SetBufferedAmountLowThreshold(uint64)
	OnBufferedAmountLow(func())
}

type bulkFrame struct {
	data     []byte // sequence and frame
	sequence uint64
	stripe   int // that last took it, -1 before the first
	queuedAt time.Time
	sentAt   time.Time
	sends    int
	// resend marks a frame that waits for a stripe again.
	resend bool
}

// bulkSender spreads the frames of the bulk channel over all open stripes and
// resends what was lost with one of them. Sequences count over the whole connection.
type bulkSender struct {
	ctx   context.Context
	pacer *UDPPacer

	mu       sync.Mutex
	rtt      time.Duration
	stripes  map[int]chan struct{} // wakes the worker of each open stripe
	frames   []*bulkFrame          // unacknowledged, in order, from sequence acked
	unsent   int                   // how many at the end of frames no stripe has taken
	retained int64
	acked    uint64
	ackedAt  time.Time // last time acked moved, or bulk started again
	resends  int
	changed  chan struct{} // closed and replaced when there is room again
	busy     chan struct{} // starts the resend loop

	receivedBytes int64
	sentBytes     int64 // first sends only
	idleSince     time.Time
	rate          float64 // observed delivery in bytes per second, 0 until measured
	rateAt        time.Time
	rateBytes     int64
}

func newBulkSender(ctx context.Context, pacer *UDPPacer) *bulkSender {
	b := &bulkSender{
		ctx: ctx, pacer: pacer, rtt: defaultRTT,
		stripes: make(map[int]chan struct{}), changed: make(chan struct{}), busy: make(chan struct{}, 1),
	}
	go b.resendLoop()
	return b
}

func (b *bulkSender) setRTT(rtt time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rtt = rtt
	if len(b.frames) > 0 {
		b.pacer.Activate(rtt, b.receivedBytes)
	}
}

// write queues buf, whose frame starts at multilane.Headroom. It waits while
// enough frames are queued already or too much is unacknowledged.
func (b *bulkSender) write(ctx context.Context, buf []byte) error {
	data := buf[multilane.Headroom-sequenceBytes:]
	for {
		b.mu.Lock()
		if b.unsent < maxQueuedFrames && b.retained+int64(len(data)) <= multilane.Windows[multilane.Bulk] {
			break
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer b.mu.Unlock()
	now := time.Now()
	if len(b.frames) == 0 {
		b.startedLocked(now)
	}
	frame := &bulkFrame{data: data, sequence: b.acked + uint64(len(b.frames)), stripe: -1, queuedAt: now}
	binary.BigEndian.PutUint64(data, frame.sequence)
	b.frames = append(b.frames, frame)
	b.unsent++
	b.retained += int64(len(data))
	b.wakeLocked()
	notify(b.busy)
	return nil
}

// startedLocked begins new rate samples, since the time without bulk says nothing
// about the link. After a longer pause the pacer starts over.
func (b *bulkSender) startedLocked(now time.Time) {
	b.ackedAt = now
	b.rateAt, b.rateBytes = now, b.receivedBytes
	if b.idleSince.IsZero() || now.Sub(b.idleSince) >= pacerIdleReset {
		b.rate = 0
		b.pacer.Activate(b.rtt, b.receivedBytes)
	} else {
		b.pacer.Resume(b.receivedBytes, now)
	}
}

func notify(signal chan struct{}) {
	select {
	case signal <- struct{}{}:
	default:
	}
}

func (b *bulkSender) wakeLocked() {
	for _, wake := range b.stripes {
		notify(wake)
	}
}

// acknowledge handles the page's report of what arrived on any stripe.
func (b *bulkSender) acknowledge(data []byte) error {
	if len(data) != ackBytes {
		return errors.New("malformed bulk acknowledgement")
	}
	next, received := binary.BigEndian.Uint64(data), binary.BigEndian.Uint64(data[8:])
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if next > b.acked+uint64(len(b.frames)-b.unsent) || received > uint64(b.sentBytes) {
		return errBadAck
	}
	if next > b.acked {
		count := int(next - b.acked)
		for i, frame := range b.frames[:count] {
			b.retained -= int64(len(frame.data))
			if frame.resend {
				b.resends--
			}
			b.frames[i] = nil
		}
		b.frames = b.frames[count:]
		b.acked, b.ackedAt = next, now
		close(b.changed)
		b.changed = make(chan struct{})
	}
	if int64(received) > b.receivedBytes {
		b.receivedBytes = int64(received)
		b.pacer.OnAck(b.receivedBytes, now)
		b.measureLocked(now)
	}
	if len(b.frames) == 0 {
		b.idleSince = now
		b.pacer.Deactivate()
	}
	return nil
}

func (b *bulkSender) measureLocked(now time.Time) {
	elapsed := now.Sub(b.rateAt)
	if elapsed < rateWindow {
		return
	}
	rate := float64(b.receivedBytes-b.rateBytes) / elapsed.Seconds()
	b.rateAt, b.rateBytes = now, b.receivedBytes
	if rate > b.rate {
		b.rate = rate
	} else {
		b.rate = (b.rate*3 + rate) / 4
	}
}

// primaryYieldsLocked: on long links the extra stripes are tuned for the round
// trip and the primary is not, so two or more of them carry the bulk alone.
func (b *bulkSender) primaryYieldsLocked() bool {
	_, primary := b.stripes[0]
	return primary && b.rtt >= highRTTThreshold && len(b.stripes) >= 3
}

func (b *bulkSender) highWaterLocked() uint64 {
	carrying := len(b.stripes)
	if b.primaryYieldsLocked() {
		carrying--
	}
	carrying = max(carrying, 1)
	highest := uint64(multiStripeHighWater)
	if carrying == 1 {
		highest = singleStripeHighWater
	}
	if b.rtt < 10*time.Millisecond {
		return highest
	}
	if b.rate <= 0 {
		if carrying == 1 {
			return singleStripeHighWater
		}
		return initialStripeHighWater
	}
	// About 2.5 round trips of data, shared by the stripes.
	wanted := uint64(b.rate * b.rtt.Seconds() * 2.5 / float64(carrying))
	return min(max(wanted, minStripeHighWater), highest)
}

func (b *bulkSender) resendDelayLocked() time.Duration {
	if b.rtt <= 15*time.Millisecond {
		return 120 * time.Millisecond
	}
	return min(max(3*b.rtt, 180*time.Millisecond), 350*time.Millisecond)
}

// take gives stripe id its next frame, or nil if there is none for it.
func (b *bulkSender) take(id int, now time.Time) *bulkFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	late := b.resendDelayLocked()
	sent := len(b.frames) - b.unsent
	if b.resends > 0 {
		for _, frame := range b.frames[:sent] {
			if !frame.resend {
				continue
			}
			// Another stripe should try first, unless none does.
			if frame.stripe == id && len(b.stripes) > 1 && now.Sub(frame.queuedAt) < late {
				continue
			}
			frame.resend = false
			b.resends--
			b.takenLocked(frame, id, now)
			return frame
		}
	}
	if b.unsent == 0 {
		return nil
	}
	frame := b.frames[sent]
	if id == 0 && b.primaryYieldsLocked() && now.Sub(frame.queuedAt) < late {
		return nil
	}
	b.unsent--
	b.sentBytes += int64(len(frame.data) - sequenceBytes)
	b.takenLocked(frame, id, now)
	close(b.changed)
	b.changed = make(chan struct{})
	return frame
}

func (b *bulkSender) takenLocked(frame *bulkFrame, id int, now time.Time) {
	frame.stripe, frame.sentAt = id, now
	frame.sends++
}

// run sends over one stripe until gone ends or the connection closes. A stripe
// whose buffer stays full takes nothing, so others carry its share.
func (b *bulkSender) run(id int, st stripe, gone <-chan struct{}) {
	wake := make(chan struct{}, 1)
	b.mu.Lock()
	b.stripes[id] = wake
	b.wakeLocked()
	b.mu.Unlock()
	defer b.leave(id)

	low := make(chan struct{}, 1)
	st.OnBufferedAmountLow(func() { notify(low) })
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		b.mu.Lock()
		limit := b.highWaterLocked()
		b.mu.Unlock()
		wait, signal := 50*time.Millisecond, wake
		if st.BufferedAmount() > limit {
			st.SetBufferedAmountLowThreshold(limit)
			wait, signal = bufferPollDelay, low
		} else if frame := b.take(id, time.Now()); frame != nil {
			if err := st.Send(frame.data); err != nil {
				return
			}
			continue
		}
		if b.idle() {
			// Nothing can become late while nothing is waiting.
			select {
			case <-wake:
			case <-gone:
				return
			case <-b.ctx.Done():
				return
			}
			continue
		}
		timer.Reset(wait)
		select {
		case <-signal:
		case <-timer.C:
		case <-gone:
			return
		case <-b.ctx.Done():
			return
		}
	}
}

func (b *bulkSender) idle() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.frames) == 0
}

// leave resends at once what the lost stripe had not delivered for certain.
func (b *bulkSender) leave(id int) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.stripes, id)
	for _, frame := range b.frames[:len(b.frames)-b.unsent] {
		if frame.stripe == id {
			b.resendLocked(frame, now)
		}
	}
	b.wakeLocked()
}

func (b *bulkSender) resendLocked(frame *bulkFrame, now time.Time) {
	if !frame.resend {
		frame.resend, frame.queuedAt = true, now
		b.resends++
	}
}

func (b *bulkSender) resendLoop() {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.busy:
			ticker.Reset(resendTick)
		case now := <-ticker.C:
			if b.idle() {
				ticker.Reset(time.Hour)
				continue
			}
			b.resendOverdue(now)
		}
	}
}

func (b *bulkSender) resendOverdue(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delay := b.resendDelayLocked()
	if now.Sub(b.ackedAt) < delay {
		return
	}
	sent := len(b.frames) - b.unsent
	for i, frame := range b.frames[:sent] {
		// With nothing new to send, resend all that the stripe of the missing frame took.
		if i >= resendFrontier && (b.unsent > 0 || frame.stripe != b.frames[0].stripe) {
			if b.unsent > 0 {
				break
			}
			continue
		}
		backoff := min(delay<<min(frame.sends-1, 8), maxResendDelay)
		if !frame.resend && now.Sub(frame.sentAt) >= backoff {
			b.resendLocked(frame, now)
		}
	}
	if b.resends > 0 {
		b.wakeLocked()
	}
}
