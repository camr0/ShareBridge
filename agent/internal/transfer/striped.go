package transfer

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"sharebridge/agent/internal/multilane"
)

const (
	binaryFrameIndexedFileChunk = byte(0x12)
	binaryFrameBulkAck          = byte(0x13)
	indexedChunkEnvelopeSize    = 22 // kind(1) + ver(1) + opID(8) + gen(4) + chunkIdx(8)
	bulkAckFrameSize            = 26 // kind(1) + ver(1) + opID(8) + nextIdx(8) + uniqueBytes(8)

	defaultMaxDirectStripes   = 5
	lowRTTMaxAuxStripes       = 3 // keep 4 total stripes (primary + 3 aux) when RTT < 30ms
	highRTTThreshold          = 30 * time.Millisecond
	stripeReorderWindow       = 32 * 1024 * 1024 // 32 MiB bounded reorder window
	minStripeHighWater        = 64 * 1024        // 64 KiB floor so slow/shallow links never over-buffer
	initialStripeHighWater    = 512 * 1024       // 512 KiB initial send-queue cap before rate is measured
	singleStripeHighWater     = 2 * 1024 * 1024  // 2 MiB max for N=1
	multiStripeHighWater      = 768 * 1024       // 768 KiB max per stripe for N>=2 (~3 MiB across 4 fast stripes)
	bulkTransportWebTransport = int64(-2)        // sentinel totalChunks signaling direct WebTransport
	wtWriteBufferSize         = 256 * 1024       // 256 KiB copy/write buffer for WT bulk streams
)

func encodeIndexedChunkFrame(operationID uint64, generation uint32, chunkIndex uint64, payload []byte) []byte {
	frame := make([]byte, indexedChunkEnvelopeSize+len(payload))
	frame[0] = binaryFrameIndexedFileChunk
	frame[1] = chunkEnvelopeVersion
	binary.BigEndian.PutUint64(frame[2:10], operationID)
	binary.BigEndian.PutUint32(frame[10:14], generation)
	binary.BigEndian.PutUint64(frame[14:22], chunkIndex)
	copy(frame[indexedChunkEnvelopeSize:], payload)
	return frame
}

func decodeBulkAckFrame(data []byte) (operationID, nextIndex, uniqueBytes uint64, ok bool) {
	if len(data) < bulkAckFrameSize || data[0] != binaryFrameBulkAck || data[1] != chunkEnvelopeVersion {
		return 0, 0, 0, false
	}
	return binary.BigEndian.Uint64(data[2:10]), binary.BigEndian.Uint64(data[10:18]), binary.BigEndian.Uint64(data[18:26]), true
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func atomicMax(a *atomic.Int64, v int64) bool {
	for {
		cur := a.Load()
		if v <= cur {
			return false
		}
		if a.CompareAndSwap(cur, v) {
			return true
		}
	}
}

type stripePoolState struct {
	mu             sync.Mutex
	enabled        bool
	maxStripes     int
	rtt            time.Duration
	auxStripes     map[int]multilane.BulkStripe
	activeTransfer *stripedTransfer
}

func (m *Manager) initStripeHost() {
	host, ok := m.channels.(multilane.DirectStripeHost)
	if !ok {
		return
	}
	m.stripeHost = host
	m.stripes.auxStripes = make(map[int]multilane.BulkStripe)
	if primary := host.PrimaryBulkStripe(); primary != nil {
		primary.SetOnMessage(m.handleBulkAckMessage)
	}
}

func (m *Manager) isStripedEnabled() bool {
	if m.stripeHost == nil {
		return false
	}
	m.stripes.mu.Lock()
	enabled := m.stripes.enabled
	m.stripes.mu.Unlock()
	return enabled
}

func (m *Manager) handleDirectCaps(stripedBulk bool, maxStripes int, ts float64) {
	canStripe := m.stripeHost != nil && stripedBulk
	if !canStripe && m.wtHost == nil {
		return
	}
	if canStripe {
		if maxStripes <= 0 || maxStripes > defaultMaxDirectStripes {
			maxStripes = defaultMaxDirectStripes
		}
		m.stripes.mu.Lock()
		m.stripes.enabled = true
		m.stripes.maxStripes = maxStripes
		m.stripes.mu.Unlock()
	}

	var wtOffer *multilane.DirectWebTransportOffer
	if m.wtHost != nil {
		wtOffer = m.wtHost.RegisterWebTransport(func() {
			_ = m.sendControl(ctrl{"type": "wt_ready"})
		})
	}
	if !canStripe && wtOffer == nil {
		return
	}

	ack := ctrl{"type": "direct_caps_ack", "bulk_cancel": true, "striped_bulk": canStripe, "ts": ts}
	if wtOffer != nil {
		ack["webtransport"] = wtOffer
	}
	_ = m.sendControl(ack)
}

// wtSentWriter reports bytes as the stream accepts them, below the buffering
// that would otherwise count data that never left.
type wtSentWriter struct {
	io.Writer
	onSent func(int)
}

func (w wtSentWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.onSent(n)
	return n, err
}

type wtCountingWriter struct {
	raw      io.Writer
	bw       *bufio.Writer
	total    int64
	writeErr error
}

func (w *wtCountingWriter) Write(p []byte) (int, error) {
	n, err := w.bw.Write(p)
	w.total += int64(n)
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

func (w *wtCountingWriter) ReadFrom(r io.Reader) (int64, error) {
	if err := w.bw.Flush(); err != nil {
		w.writeErr = err
		return 0, err
	}
	buf := make([]byte, wtWriteBufferSize)
	var copied int64
	for {
		nr, er := r.Read(buf)
		if nr > 0 {
			nw, ew := w.raw.Write(buf[:nr])
			w.total += int64(nw)
			copied += int64(nw)
			if ew != nil {
				w.writeErr = ew
				return copied, ew
			}
			if nr != nw {
				w.writeErr = io.ErrShortWrite
				return copied, io.ErrShortWrite
			}
		}
		if er == io.EOF {
			return copied, nil
		}
		if er != nil {
			return copied, er
		}
	}
}

func (m *Manager) pumpBulkWebTransport(ctx context.Context, _ uint64, stream io.WriteCloser, produce func(io.Writer) error) (int64, int64, bool, error) {
	if w, ok := stream.(interface{ SetWriteDeadline(time.Time) error }); ok {
		stop := context.AfterFunc(ctx, func() { _ = w.SetWriteDeadline(time.Now()) })
		defer stop()
	}
	sent := wtSentWriter{Writer: stream, onSent: m.bulkPayloadSent}
	bw := bufio.NewWriterSize(sent, wtWriteBufferSize)
	cw := &wtCountingWriter{raw: sent, bw: bw}

	failTransport := func(err error) (int64, int64, bool, error) {
		_ = stream.Close()
		m.wtHost.CloseWebTransport()
		return cw.total, bulkTransportWebTransport, true, err
	}
	if err := produce(cw); err != nil {
		if cw.writeErr != nil {
			return failTransport(cw.writeErr)
		}
		_ = stream.Close()
		return cw.total, bulkTransportWebTransport, false, err
	}
	if err := bw.Flush(); err != nil {
		return failTransport(err)
	}
	if err := stream.Close(); err != nil {
		m.wtHost.CloseWebTransport()
		return cw.total, bulkTransportWebTransport, true, err
	}
	return cw.total, bulkTransportWebTransport, false, nil
}

func (m *Manager) handleDirectRTT(rttMs float64) {
	if m.stripeHost == nil {
		return
	}
	rtt := time.Duration(max(rttMs, 1) * float64(time.Millisecond))
	m.stripes.mu.Lock()
	if !m.stripes.enabled {
		m.stripes.mu.Unlock()
		return
	}
	m.stripes.rtt = rtt
	auxCount := m.stripes.maxStripes - 1
	if rtt < highRTTThreshold {
		auxCount = min(auxCount, lowRTTMaxAuxStripes)
	}
	m.stripes.mu.Unlock()
	if auxCount <= 0 {
		return
	}

	m.stripeHost.OpenAuxStripes(
		auxCount,
		rtt,
		func(stripeID int, sdp string) {
			_ = m.sendControl(ctrl{"type": "stripe_offer", "stripe_id": stripeID, "sdp": sdp})
		},
		func(stripeID int, candidateJSON []byte) {
			_ = m.sendControl(ctrl{"type": "stripe_ice", "stripe_id": stripeID, "candidate": json.RawMessage(candidateJSON)})
		},
		func(stripe multilane.BulkStripe) {
			stripe.SetOnMessage(m.handleBulkAckMessage)
			m.stripes.mu.Lock()
			m.stripes.auxStripes[stripe.StripeID()] = stripe
			active := m.stripes.activeTransfer
			m.stripes.mu.Unlock()
			if active != nil {
				active.addStripe(stripe)
			}
		},
		func(stripeID int) {
			m.stripes.mu.Lock()
			delete(m.stripes.auxStripes, stripeID)
			active := m.stripes.activeTransfer
			m.stripes.mu.Unlock()
			if active != nil {
				active.noteStripeClosed()
			}
		},
	)
}

func (m *Manager) handleBulkAckMessage(data []byte) {
	opID, nextIdx, uniqueBytes, ok := decodeBulkAckFrame(data)
	if !ok {
		return
	}
	m.stripes.mu.Lock()
	active := m.stripes.activeTransfer
	m.stripes.mu.Unlock()
	if active != nil && active.operationID == opID {
		active.onAck(int64(nextIdx), int64(uniqueBytes), time.Now())
	}
}

type hedgeItem struct {
	idx         int64
	avoidStripe int
}

type inflightChunk struct {
	frame []byte
	owner int         // stripe that last took the chunk, -1 before the first
	sent  atomic.Bool // set by the first successful send so hedges are not counted
}

type stripedTransfer struct {
	operationID uint64
	host        multilane.DirectStripeHost
	onSent      func(payloadBytes int)
	rtt         time.Duration
	ctx         context.Context
	cancel      context.CancelFunc

	workCh    chan int64
	hedgeCh   chan hedgeItem
	ackWakeCh chan struct{}
	auxWakeCh chan struct{}
	doneCh    chan struct{}
	doneOnce  sync.Once

	ackedIdx         atomic.Int64
	ackedBytes       atomic.Int64
	issuedIdx        atomic.Int64
	totalChunks      atomic.Int64 // -1 until producer finishes
	lastFrontierNano atomic.Int64
	estRateBps       atomic.Int64 // observed delivery rate (bytes/sec), 0 until first window
	openCount        atomic.Int32
	auxOpenCount     atomic.Int32

	rateMu       sync.Mutex
	rateLastAt   time.Time
	rateLastByte int64

	inflightMu sync.Mutex
	inflight   map[int64]*inflightChunk

	workerMu sync.Mutex
	started  map[int]bool
	wg       sync.WaitGroup
}

func (t *stripedTransfer) finishSignal() {
	t.doneOnce.Do(func() { close(t.doneCh) })
}

func (t *stripedTransfer) isStopped() bool {
	select {
	case <-t.doneCh:
		return true
	case <-t.ctx.Done():
		return true
	default:
		return false
	}
}

func (t *stripedTransfer) onAck(nextIdx, uniqueBytes int64, now time.Time) {
	if atomicMax(&t.ackedIdx, nextIdx) {
		t.lastFrontierNano.Store(now.UnixNano())
		t.inflightMu.Lock()
		for k := range t.inflight {
			if k < nextIdx {
				delete(t.inflight, k)
			}
		}
		t.inflightMu.Unlock()
		notify(t.ackWakeCh)
	}
	if atomicMax(&t.ackedBytes, uniqueBytes) {
		t.host.OnPacerAck(uniqueBytes, now)
		t.updateRateEstimate(uniqueBytes, now)
	}
	if tc := t.totalChunks.Load(); tc >= 0 && t.ackedIdx.Load() >= tc {
		t.finishSignal()
	}
}

func (t *stripedTransfer) updateRateEstimate(uniqueBytes int64, now time.Time) {
	t.rateMu.Lock()
	if t.rateLastAt.IsZero() {
		t.rateLastAt, t.rateLastByte = now, uniqueBytes
		t.rateMu.Unlock()
		return
	}
	dt := now.Sub(t.rateLastAt)
	if dt < 100*time.Millisecond {
		t.rateMu.Unlock()
		return
	}
	dBytes := uniqueBytes - t.rateLastByte
	t.rateLastAt, t.rateLastByte = now, uniqueBytes
	t.rateMu.Unlock()
	if dBytes <= 0 {
		return
	}
	inst := int64(float64(dBytes) / dt.Seconds())
	if prev := t.estRateBps.Load(); prev == 0 || inst > prev {
		t.estRateBps.Store(inst)
	} else {
		t.estRateBps.Store((prev*3 + inst) / 4)
	}
}

// primaryYieldsBulk reports whether stripe 0 (stock cwndCAStep=0) should yield
// bulk work to >=2 RTT-tuned auxiliary stripes on high-RTT WANs.
func (t *stripedTransfer) primaryYieldsBulk() bool {
	return t.rtt >= highRTTThreshold && t.auxOpenCount.Load() >= 2
}

func (t *stripedTransfer) highWaterBytes() uint64 {
	n := t.openCount.Load()
	if t.primaryYieldsBulk() {
		n = t.auxOpenCount.Load()
	}
	n = max(n, 1)
	maxHW := uint64(multiStripeHighWater)
	if n == 1 {
		maxHW = singleStripeHighWater
	}
	if t.rtt < 10*time.Millisecond {
		return maxHW
	}
	rate := t.estRateBps.Load()
	if rate <= 0 {
		if n == 1 {
			return singleStripeHighWater
		}
		return initialStripeHighWater
	}
	// Size per-stripe send buffer to ~2.5x BDP/N, clamped to [64 KiB, maxHW].
	hw := uint64((float64(rate) * t.rtt.Seconds() * 2.5) / float64(n))
	return min(max(hw, minStripeHighWater), maxHW)
}

func (t *stripedTransfer) noteStripeClosed() {
	// Force immediate frontier hedge on surviving stripes so chunks in flight
	// on the closed stripe are rescued without waiting for a timeout.
	t.lastFrontierNano.Store(0)
	notify(t.ackWakeCh)
}

func (t *stripedTransfer) addStripe(stripe multilane.BulkStripe) {
	if stripe == nil || !stripe.IsOpen() {
		return
	}
	id := stripe.StripeID()
	t.workerMu.Lock()
	if t.isStopped() || t.started[id] {
		t.workerMu.Unlock()
		return
	}
	t.started[id] = true
	t.openCount.Add(1)
	if id > 0 {
		t.auxOpenCount.Add(1)
		notify(t.auxWakeCh)
	}
	t.wg.Add(1)
	t.workerMu.Unlock()

	go t.runStripeWorker(stripe)
}

func (t *stripedTransfer) tryTakeHedge(h hedgeItem, stripeID int) (int64, bool) {
	if h.idx < t.ackedIdx.Load() {
		return -1, false
	}
	if h.avoidStripe == stripeID && t.openCount.Load() > 1 {
		select {
		case t.hedgeCh <- h:
		default:
		}
		time.Sleep(2 * time.Millisecond)
		return -1, false
	}
	return h.idx, true
}

func (t *stripedTransfer) runStripeWorker(stripe multilane.BulkStripe) {
	stripeID := stripe.StripeID()
	defer func() {
		t.openCount.Add(-1)
		if stripeID > 0 {
			t.auxOpenCount.Add(-1)
			notify(t.auxWakeCh)
		}
		t.noteStripeClosed()
		t.wg.Done()
	}()

	lowCh := make(chan struct{}, 1)
	stripe.SetBufferedAmountLowThreshold(multiStripeHighWater)
	stripe.OnBufferedAmountLow(func() { notify(lowCh) })

	workCh := t.workCh
	for !t.isStopped() {
		if stripeID == 0 && t.primaryYieldsBulk() {
			select {
			case <-t.doneCh:
				return
			case <-t.ctx.Done():
				return
			case <-t.auxWakeCh:
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}

		// Wait for send-buffer headroom on THIS stripe BEFORE pulling a chunk.
		for hw := t.highWaterBytes(); stripe.BufferedAmount() > hw; hw = t.highWaterBytes() {
			if !stripe.IsOpen() {
				return
			}
			stripe.SetBufferedAmountLowThreshold(hw)
			select {
			case <-t.doneCh:
				return
			case <-t.ctx.Done():
				return
			case <-lowCh:
			case <-time.After(5 * time.Millisecond):
			}
		}

		idx := int64(-1)
		// Priority 1: serve a hedged frontier chunk (avoiding its stalled stripe).
		select {
		case h := <-t.hedgeCh:
			if cIdx, ok := t.tryTakeHedge(h, stripeID); ok {
				idx = cIdx
			} else {
				continue
			}
		default:
		}

		if idx < 0 {
			select {
			case <-t.doneCh:
				return
			case <-t.ctx.Done():
				return
			case h := <-t.hedgeCh:
				if cIdx, ok := t.tryTakeHedge(h, stripeID); ok {
					idx = cIdx
				}
			case cIdx, ok := <-workCh:
				if !ok {
					// All new chunks issued; stay alive for tail hedges until doneCh.
					workCh = nil
					continue
				}
				idx = cIdx
			}
		}
		if idx < 0 {
			continue
		}

		t.inflightMu.Lock()
		chunk := t.inflight[idx]
		if chunk != nil {
			chunk.owner = stripeID
		}
		t.inflightMu.Unlock()
		if chunk != nil {
			if err := stripe.SendBinary(chunk.frame); err != nil {
				return
			}
			if chunk.sent.CompareAndSwap(false, true) {
				t.onSent(len(chunk.frame) - indexedChunkEnvelopeSize)
			}
		}
	}
}

func (t *stripedTransfer) hedgeDelay() time.Duration {
	if t.rtt <= 15*time.Millisecond {
		return 120 * time.Millisecond
	}
	return min(max(3*t.rtt, 180*time.Millisecond), 350*time.Millisecond)
}

func (t *stripedTransfer) runHedger(ackTimeout time.Duration) {
	defer t.wg.Done()
	hedgeDur := t.hedgeDelay()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	lastHedged := make(map[int64]time.Time)
	var pendingSince time.Time
	var pendingIdx int64

	for {
		select {
		case <-t.doneCh:
			return
		case <-t.ctx.Done():
			return
		case now := <-tick.C:
			front, issued := t.ackedIdx.Load(), t.issuedIdx.Load()
			if tc := t.totalChunks.Load(); tc >= 0 && front >= tc {
				t.finishSignal()
				return
			}
			if front >= issued {
				pendingSince = time.Time{}
				continue
			}
			// Only count time with outstanding data.
			if pendingSince.IsZero() || pendingIdx != front {
				pendingSince, pendingIdx = now, front
				for idx := range lastHedged {
					if idx < front {
						delete(lastHedged, idx)
					}
				}
			} else if now.Sub(pendingSince) >= ackTimeout {
				t.cancel()
				return
			}
			if now.Sub(time.Unix(0, t.lastFrontierNano.Load())) < hedgeDur {
				continue
			}
			for cIdx := front; cIdx < min(front+4, issued); cIdx++ {
				if prev, ok := lastHedged[cIdx]; ok && now.Sub(prev) < hedgeDur {
					continue
				}
				t.inflightMu.Lock()
				avoid := -1
				chunk := t.inflight[cIdx]
				if chunk != nil {
					avoid = chunk.owner
				}
				t.inflightMu.Unlock()
				if chunk == nil {
					continue
				}
				select {
				case t.hedgeCh <- hedgeItem{idx: cIdx, avoidStripe: avoid}:
					lastHedged[cIdx] = now
				default:
				}
			}
		}
	}
}

// pumpBulkStriped streams produce's output across all open direct bulk stripes
// using indexed frames (0x12), bounded 32 MiB reorder backpressure, adaptive
// UDP pacing, and frontier tail-hedging.
func (m *Manager) pumpBulkStriped(ctx context.Context, operationID uint64, produce func(io.Writer) error) (total int64, totalChunks int64, sendFailed bool, err error) {
	m.stripes.mu.Lock()
	rtt := m.stripes.rtt
	if rtt <= 0 {
		rtt = 30 * time.Millisecond
	}
	initialStripes := make([]multilane.BulkStripe, 0, 1+len(m.stripes.auxStripes))
	if primary := m.stripeHost.PrimaryBulkStripe(); primary != nil {
		initialStripes = append(initialStripes, primary)
	}
	for _, st := range m.stripes.auxStripes {
		if st != nil && st.IsOpen() {
			initialStripes = append(initialStripes, st)
		}
	}
	tCtx, cancel := context.WithCancel(ctx)
	tr := &stripedTransfer{
		operationID: operationID,
		host:        m.stripeHost,
		onSent:      m.bulkPayloadSent,
		rtt:         rtt,
		ctx:         tCtx,
		cancel:      cancel,
		workCh:      make(chan int64, 8),
		hedgeCh:     make(chan hedgeItem, 128),
		ackWakeCh:   make(chan struct{}, 1),
		auxWakeCh:   make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
		inflight:    make(map[int64]*inflightChunk),
		started:     make(map[int]bool),
	}
	tr.totalChunks.Store(-1)
	tr.lastFrontierNano.Store(time.Now().UnixNano())
	m.stripes.activeTransfer = tr
	m.stripes.mu.Unlock()

	m.stripeHost.ActivatePacer(rtt)
	defer func() {
		m.stripeHost.DeactivatePacer()
		cancel()
		// Synchronize with late-opening auxiliary workers before waiting.
		tr.workerMu.Lock()
		tr.finishSignal()
		tr.workerMu.Unlock()
		tr.wg.Wait()
		m.stripes.mu.Lock()
		if m.stripes.activeTransfer == tr {
			m.stripes.activeTransfer = nil
		}
		m.stripes.mu.Unlock()
	}()

	tr.wg.Add(1)
	go tr.runHedger(time.Minute)
	for _, st := range initialStripes {
		tr.addStripe(st)
	}

	pipe := newChunkPipe(operationID)
	defer pipe.Close()
	stop := context.AfterFunc(tCtx, func() { pipe.CloseWithError(tCtx.Err()) })
	defer stop()
	go func() { pipe.CloseWithError(produce(pipe)) }()

	waitStripe := func(stillWaiting func() bool, wake <-chan struct{}, poll time.Duration, closedMsg string) error {
		for stillWaiting() {
			if tr.openCount.Load() <= 0 {
				return errors.New(closedMsg)
			}
			select {
			case <-wake:
			case <-tCtx.Done():
				return tCtx.Err()
			case <-time.After(poll):
			}
		}
		return nil
	}

	var nextIdx int64
	for {
		frame, readErr := pipe.Next()
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return total, 0, false, readErr
		}
		payload := frame[chunkEnvelopeSize:]
		if len(payload) == 0 {
			continue
		}

		// Bound sender lead ahead of browser in-order frontier to <= 32 MiB.
		if err := waitStripe(func() bool { return (nextIdx-tr.ackedIdx.Load())*int64(chunkSize) >= stripeReorderWindow }, tr.ackWakeCh, 10*time.Millisecond, "all direct bulk stripes closed"); err != nil {
			return total, 0, true, err
		}

		idx := nextIdx
		tr.inflightMu.Lock()
		tr.inflight[idx] = &inflightChunk{frame: encodeIndexedChunkFrame(operationID, 0, uint64(idx), payload), owner: -1}
		tr.inflightMu.Unlock()
		tr.issuedIdx.Store(idx + 1)
		nextIdx++
		total += int64(len(payload))

		for queued := false; !queued; {
			if tr.openCount.Load() <= 0 {
				return total, 0, true, errors.New("all direct bulk stripes closed")
			}
			select {
			case tr.workCh <- idx:
				queued = true
			case <-tCtx.Done():
				return total, 0, true, tCtx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}

	close(tr.workCh)
	tr.totalChunks.Store(nextIdx)
	if nextIdx == 0 || tr.ackedIdx.Load() >= nextIdx {
		tr.finishSignal()
		return total, nextIdx, false, nil
	}

	// Wait for browser to acknowledge all chunks in order (hedger rescues tail stalls).
	if err := waitStripe(func() bool { return tr.ackedIdx.Load() < nextIdx }, tr.doneCh, 25*time.Millisecond, "direct bulk stripes closed before tail ack"); err != nil {
		return total, 0, true, err
	}
	return total, nextIdx, false, nil
}
