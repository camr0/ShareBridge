package transfer

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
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
	operationID = binary.BigEndian.Uint64(data[2:10])
	nextIndex = binary.BigEndian.Uint64(data[10:18])
	uniqueBytes = binary.BigEndian.Uint64(data[18:26])
	return operationID, nextIndex, uniqueBytes, true
}

type stripePoolState struct {
	mu             sync.Mutex
	enabled        bool
	maxStripes     int
	rtt            time.Duration
	auxStripes     map[int]multilane.BulkStripe
	activeTransfer *stripedTransfer
	ackHandler     func([]byte)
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

func (m *Manager) initWebTransportHost() {
	if host, ok := m.channels.(multilane.DirectWebTransportHost); ok {
		m.wtHost = host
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
			msg, _ := json.Marshal(struct {
				Type string `json:"type"`
			}{Type: "wt_ready"})
			_ = m.control.SendText(string(msg))
		})
	}
	if !canStripe && wtOffer == nil {
		return
	}

	ack, _ := json.Marshal(struct {
		Type         string                             `json:"type"`
		BulkCancel   bool                               `json:"bulk_cancel"`
		StripedBulk  bool                               `json:"striped_bulk"`
		TS           float64                            `json:"ts"`
		WebTransport *multilane.DirectWebTransportOffer `json:"webtransport,omitempty"`
	}{
		Type:         "direct_caps_ack",
		BulkCancel:   true,
		StripedBulk:  canStripe,
		TS:           ts,
		WebTransport: wtOffer,
	})
	_ = m.control.SendText(string(ack))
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
			if nw > 0 {
				w.total += int64(nw)
				copied += int64(nw)
			}
			if ew != nil {
				w.writeErr = ew
				return copied, ew
			}
			if nr != nw {
				w.writeErr = io.ErrShortWrite
				return copied, io.ErrShortWrite
			}
		}
		if er != nil {
			if er == io.EOF {
				return copied, nil
			}
			return copied, er
		}
	}
}

func (m *Manager) pumpBulkWebTransport(ctx context.Context, _ uint64, stream io.WriteCloser, produce func(io.Writer) error) (total int64, totalChunks int64, sendFailed bool, err error) {
	if w, ok := stream.(interface{ SetWriteDeadline(time.Time) error }); ok {
		stop := context.AfterFunc(ctx, func() { _ = w.SetWriteDeadline(time.Now()) })
		defer stop()
	}
	bw := bufio.NewWriterSize(stream, wtWriteBufferSize)
	cw := &wtCountingWriter{raw: stream, bw: bw}

	produceErr := produce(cw)
	if produceErr != nil {
		_ = stream.Close()
		if cw.writeErr != nil {
			m.wtHost.CloseWebTransport()
			return cw.total, bulkTransportWebTransport, true, cw.writeErr
		}
		return cw.total, bulkTransportWebTransport, false, produceErr
	}
	if err := bw.Flush(); err != nil {
		_ = stream.Close()
		m.wtHost.CloseWebTransport()
		return cw.total, bulkTransportWebTransport, true, err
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
	if rttMs < 1 {
		rttMs = 1
	}
	rtt := time.Duration(rttMs * float64(time.Millisecond))
	m.stripes.mu.Lock()
	if !m.stripes.enabled {
		m.stripes.mu.Unlock()
		return
	}
	m.stripes.rtt = rtt
	auxCount := m.stripes.maxStripes - 1
	if rtt < highRTTThreshold && auxCount > lowRTTMaxAuxStripes {
		auxCount = lowRTTMaxAuxStripes
	}
	m.stripes.mu.Unlock()

	if auxCount <= 0 {
		return
	}
	m.stripeHost.OpenAuxStripes(
		auxCount,
		rtt,
		func(stripeID int, sdp string) {
			msg, _ := json.Marshal(struct {
				Type     string `json:"type"`
				StripeID int    `json:"stripe_id"`
				SDP      string `json:"sdp"`
			}{Type: "stripe_offer", StripeID: stripeID, SDP: sdp})
			_ = m.control.SendText(string(msg))
		},
		func(stripeID int, candidateJSON []byte) {
			msg, _ := json.Marshal(struct {
				Type      string          `json:"type"`
				StripeID  int             `json:"stripe_id"`
				Candidate json.RawMessage `json:"candidate"`
			}{Type: "stripe_ice", StripeID: stripeID, Candidate: candidateJSON})
			_ = m.control.SendText(string(msg))
		},
		func(stripe multilane.BulkStripe) {
			stripe.SetOnMessage(m.handleBulkAckMessage)
			m.stripes.mu.Lock()
			if m.stripes.auxStripes == nil {
				m.stripes.auxStripes = make(map[int]multilane.BulkStripe)
			}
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
				active.noteStripeClosed(stripeID)
			}
		},
	)
}

func (m *Manager) handleStripeAnswer(stripeID int, sdp string) {
	if m.stripeHost == nil {
		return
	}
	if err := m.stripeHost.HandleStripeAnswer(stripeID, sdp); err != nil {
		log.Printf("transfer: stripe %d answer error: %v", stripeID, err)
	}
}

func (m *Manager) handleStripeICE(stripeID int, candidate json.RawMessage) {
	if m.stripeHost == nil || len(candidate) == 0 {
		return
	}
	if err := m.stripeHost.HandleStripeICE(stripeID, candidate); err != nil {
		log.Printf("transfer: stripe %d ice error: %v", stripeID, err)
	}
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

type stripedTransfer struct {
	operationID uint64
	host        multilane.DirectStripeHost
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
	primaryClosed    atomic.Bool

	rateMu       sync.Mutex
	rateLastAt   time.Time
	rateLastByte int64

	inflightMu sync.Mutex
	inflight   map[int64][]byte
	chunkOwner map[int64]int

	workerMu sync.Mutex
	started  map[int]bool
	wg       sync.WaitGroup
}

func (t *stripedTransfer) finishSignal() {
	t.doneOnce.Do(func() { close(t.doneCh) })
}

func (t *stripedTransfer) wakeAckWaiters() {
	select {
	case t.ackWakeCh <- struct{}{}:
	default:
	}
}

func (t *stripedTransfer) onAck(nextIdx, uniqueBytes int64, now time.Time) {
	advanced := false
	for {
		cur := t.ackedIdx.Load()
		if nextIdx <= cur {
			break
		}
		if t.ackedIdx.CompareAndSwap(cur, nextIdx) {
			t.lastFrontierNano.Store(now.UnixNano())
			advanced = true
			break
		}
	}
	if advanced {
		t.inflightMu.Lock()
		for k := range t.inflight {
			if k < nextIdx {
				delete(t.inflight, k)
				delete(t.chunkOwner, k)
			}
		}
		t.inflightMu.Unlock()
		t.wakeAckWaiters()
	}

	for {
		cur := t.ackedBytes.Load()
		if uniqueBytes <= cur {
			break
		}
		if t.ackedBytes.CompareAndSwap(cur, uniqueBytes) {
			t.host.OnPacerAck(uniqueBytes, now)
			t.updateRateEstimate(uniqueBytes, now)
			break
		}
	}

	if tc := t.totalChunks.Load(); tc >= 0 && t.ackedIdx.Load() >= tc {
		t.finishSignal()
	}
}

func (t *stripedTransfer) updateRateEstimate(uniqueBytes int64, now time.Time) {
	t.rateMu.Lock()
	if t.rateLastAt.IsZero() {
		t.rateLastAt = now
		t.rateLastByte = uniqueBytes
		t.rateMu.Unlock()
		return
	}
	dt := now.Sub(t.rateLastAt)
	if dt < 100*time.Millisecond {
		t.rateMu.Unlock()
		return
	}
	dBytes := uniqueBytes - t.rateLastByte
	t.rateLastAt = now
	t.rateLastByte = uniqueBytes
	t.rateMu.Unlock()
	if dBytes <= 0 {
		return
	}
	inst := int64(float64(dBytes) / dt.Seconds())
	prev := t.estRateBps.Load()
	if prev == 0 || inst > prev {
		t.estRateBps.Store(inst)
	} else {
		t.estRateBps.Store((prev*3 + inst) / 4)
	}
}

func (t *stripedTransfer) wakeAuxWaiters() {
	select {
	case t.auxWakeCh <- struct{}{}:
	default:
	}
}

// primaryYieldsBulk reports whether stripe 0 (primary PC, created before RTT is
// known and therefore running stock cwndCAStep=0) should yield bulk work to the
// faster RTT-tuned auxiliary stripes on high-RTT WANs. Keeping stripe 0 out of
// bulk prevents it from head-of-line blocking the 32 MiB reorder window and
// keeps control/ACK latency uncongested, while still falling back immediately
// if auxiliary stripes drop below 2.
func (t *stripedTransfer) primaryYieldsBulk() bool {
	return t.rtt >= highRTTThreshold && t.auxOpenCount.Load() >= 2
}

func (t *stripedTransfer) highWaterBytes() uint64 {
	n := t.openCount.Load()
	if t.primaryYieldsBulk() {
		n = t.auxOpenCount.Load()
	}
	if n < 1 {
		n = 1
	}
	maxHW := uint64(multiStripeHighWater)
	if n == 1 {
		maxHW = singleStripeHighWater
	}
	rate := t.estRateBps.Load()
	if t.rtt < 10*time.Millisecond {
		return maxHW
	}
	if rate <= 0 {
		if n == 1 {
			return singleStripeHighWater
		}
		return initialStripeHighWater
	}
	// Size per-stripe send buffer to ~2.5x BDP/N (clamped to [64 KiB, maxHW]) so
	// high-BDP WANs unlock up to 768 KiB/stripe while constrained/policed
	// low-BDP links stay tight instead of over-queuing into shallow buffers.
	bdpBytes := float64(rate) * t.rtt.Seconds()
	hw := uint64((bdpBytes * 2.5) / float64(n))
	if hw < minStripeHighWater {
		hw = minStripeHighWater
	}
	if hw > maxHW {
		hw = maxHW
	}
	return hw
}

func (t *stripedTransfer) noteStripeClosed(stripeID int) {
	// Force immediate frontier hedge on surviving stripes so chunks in flight
	// on the closed stripe are rescued without waiting for a timeout.
	t.lastFrontierNano.Store(0)
	t.wakeAckWaiters()
	if stripeID == 0 {
		t.primaryClosed.Store(true)
	}
}

func (t *stripedTransfer) addStripe(stripe multilane.BulkStripe) {
	if stripe == nil || !stripe.IsOpen() {
		return
	}
	id := stripe.StripeID()
	t.workerMu.Lock()
	select {
	case <-t.doneCh:
		t.workerMu.Unlock()
		return
	case <-t.ctx.Done():
		t.workerMu.Unlock()
		return
	default:
	}
	if t.started[id] {
		t.workerMu.Unlock()
		return
	}
	t.started[id] = true
	t.openCount.Add(1)
	if id > 0 {
		t.auxOpenCount.Add(1)
		t.wakeAuxWaiters()
	}
	t.wg.Add(1)
	t.workerMu.Unlock()

	go t.runStripeWorker(stripe)
}

func (t *stripedTransfer) runStripeWorker(stripe multilane.BulkStripe) {
	stripeID := stripe.StripeID()
	defer func() {
		t.openCount.Add(-1)
		if stripeID > 0 {
			t.auxOpenCount.Add(-1)
			t.wakeAuxWaiters()
		}
		t.noteStripeClosed(stripeID)
		t.wg.Done()
	}()

	lowCh := make(chan struct{}, 1)
	stripe.SetBufferedAmountLowThreshold(multiStripeHighWater)
	stripe.OnBufferedAmountLow(func() {
		select {
		case lowCh <- struct{}{}:
		default:
		}
	})

	for {
		select {
		case <-t.doneCh:
			return
		case <-t.ctx.Done():
			return
		default:
		}

		// On high-RTT WANs, once >=2 fast RTT-tuned aux stripes are open, let
		// stripe 0 stay idle for bulk so its stock cwndCAStep=0 association
		// never HoL-blocks the reorder window or delays reverse bulk ACKs.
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

		// Wait for send-buffer headroom on THIS stripe BEFORE pulling a chunk,
		// so a stalled stripe never grabs and HoL-pins future chunks.
		hw := t.highWaterBytes()
		if stripe.BufferedAmount() > hw {
			stripe.SetBufferedAmountLowThreshold(hw)
			for stripe.BufferedAmount() > t.highWaterBytes() {
				if !stripe.IsOpen() {
					return
				}
				select {
				case <-t.doneCh:
					return
				case <-t.ctx.Done():
					return
				case <-lowCh:
				case <-time.After(5 * time.Millisecond):
				}
			}
		}

		var idx int64 = -1
		var isHedge bool

		// Priority 1: serve a hedged frontier chunk (avoiding its stalled stripe).
		select {
		case h := <-t.hedgeCh:
			if h.idx >= t.ackedIdx.Load() {
				if h.avoidStripe == stripeID && t.openCount.Load() > 1 {
					select {
					case t.hedgeCh <- h:
					default:
					}
					time.Sleep(2 * time.Millisecond)
					continue
				}
				idx = h.idx
				isHedge = true
			}
		default:
		}

		if !isHedge {
			select {
			case <-t.doneCh:
				return
			case <-t.ctx.Done():
				return
			case h := <-t.hedgeCh:
				if h.idx >= t.ackedIdx.Load() {
					if h.avoidStripe == stripeID && t.openCount.Load() > 1 {
						select {
						case t.hedgeCh <- h:
						default:
						}
						time.Sleep(2 * time.Millisecond)
						continue
					}
					idx = h.idx
					isHedge = true
				}
			case cIdx, ok := <-t.workCh:
				if !ok {
					// All new chunks issued; stay alive to help hedge any tail stalls
					// until all chunks are acked.
					select {
					case <-t.doneCh:
						return
					case <-t.ctx.Done():
						return
					case h := <-t.hedgeCh:
						if h.idx >= t.ackedIdx.Load() {
							idx = h.idx
							isHedge = true
						}
					case <-time.After(15 * time.Millisecond):
						continue
					}
				} else {
					idx = cIdx
				}
			}
		}

		if idx < 0 {
			continue
		}

		t.inflightMu.Lock()
		frame := t.inflight[idx]
		if frame != nil {
			t.chunkOwner[idx] = stripeID
		}
		t.inflightMu.Unlock()
		if frame == nil {
			continue
		}

		if err := stripe.SendBinary(frame); err != nil {
			return
		}
	}
}

func (t *stripedTransfer) hedgeDelay() time.Duration {
	if t.rtt <= 15*time.Millisecond {
		return 120 * time.Millisecond
	}
	d := 3 * t.rtt
	if d < 180*time.Millisecond {
		d = 180 * time.Millisecond
	}
	if d > 350*time.Millisecond {
		d = 350 * time.Millisecond
	}
	return d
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
			front := t.ackedIdx.Load()
			issued := t.issuedIdx.Load()
			if tc := t.totalChunks.Load(); tc >= 0 && front >= tc {
				t.finishSignal()
				return
			}
			if front >= issued {
				pendingSince = time.Time{}
				continue
			}
			// Only count time with outstanding data. Slow backend reads and
			// stripe closures must not be mistaken for a missing browser ACK.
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
			lastMove := time.Unix(0, t.lastFrontierNano.Load())
			if now.Sub(lastMove) < hedgeDur {
				continue
			}
			for k := int64(0); k < 4; k++ {
				cIdx := front + k
				if cIdx >= issued {
					break
				}
				if prev, ok := lastHedged[cIdx]; ok && now.Sub(prev) < hedgeDur {
					continue
				}
				t.inflightMu.Lock()
				_, exists := t.inflight[cIdx]
				owner, hasOwner := t.chunkOwner[cIdx]
				t.inflightMu.Unlock()
				if !exists {
					continue
				}
				avoid := -1
				if hasOwner {
					avoid = owner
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
		rtt:         rtt,
		ctx:         tCtx,
		cancel:      cancel,
		workCh:      make(chan int64, 8),
		hedgeCh:     make(chan hedgeItem, 128),
		ackWakeCh:   make(chan struct{}, 1),
		auxWakeCh:   make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
		inflight:    make(map[int64][]byte),
		chunkOwner:  make(map[int64]int),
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
		for (nextIdx-tr.ackedIdx.Load())*int64(chunkSize) >= stripeReorderWindow {
			if tr.openCount.Load() <= 0 {
				return total, 0, true, errors.New("all direct bulk stripes closed")
			}
			select {
			case <-tCtx.Done():
				return total, 0, true, tCtx.Err()
			case <-tr.ackWakeCh:
			case <-time.After(10 * time.Millisecond):
			}
		}

		idx := nextIdx
		indexedFrame := encodeIndexedChunkFrame(operationID, 0, uint64(idx), payload)
		tr.inflightMu.Lock()
		tr.inflight[idx] = indexedFrame
		tr.inflightMu.Unlock()
		tr.issuedIdx.Store(idx + 1)
		nextIdx++
		total += int64(len(payload))

		for {
			if tr.openCount.Load() <= 0 {
				return total, 0, true, errors.New("all direct bulk stripes closed")
			}
			select {
			case tr.workCh <- idx:
				goto queued
			case <-tCtx.Done():
				return total, 0, true, tCtx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	queued:
	}

	close(tr.workCh)
	tr.totalChunks.Store(nextIdx)
	if nextIdx == 0 || tr.ackedIdx.Load() >= nextIdx {
		tr.finishSignal()
		return total, nextIdx, false, nil
	}

	// Wait for browser to acknowledge all chunks in order (hedger rescues any tail stall).
	for tr.ackedIdx.Load() < nextIdx {
		if tr.openCount.Load() <= 0 {
			return total, 0, true, errors.New("direct bulk stripes closed before tail ack")
		}
		select {
		case <-tr.doneCh:
			return total, nextIdx, false, nil
		case <-tCtx.Done():
			return total, 0, true, tCtx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	return total, nextIdx, false, nil
}
