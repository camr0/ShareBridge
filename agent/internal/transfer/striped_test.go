package transfer

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/multilane"
)

type mockBulkStripe struct {
	id     int
	mu     sync.Mutex
	open   bool
	onMsg  func([]byte)
	onSend func(stripeID int, frame []byte) error
	lowFn  func()
	bufAmt uint64
}

func (s *mockBulkStripe) StripeID() int { return s.id }
func (s *mockBulkStripe) SendBinary(b []byte) error {
	s.mu.Lock()
	open := s.open
	fn := s.onSend
	s.mu.Unlock()
	if !open {
		return errors.New("stripe closed")
	}
	return fn(s.id, append([]byte(nil), b...))
}
func (s *mockBulkStripe) BufferedAmount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bufAmt
}
func (s *mockBulkStripe) SetBufferedAmountLowThreshold(uint64) {}
func (s *mockBulkStripe) OnBufferedAmountLow(fn func()) {
	s.mu.Lock()
	s.lowFn = fn
	s.mu.Unlock()
}
func (s *mockBulkStripe) SetOnMessage(fn func([]byte)) {
	s.mu.Lock()
	s.onMsg = fn
	s.mu.Unlock()
}
func (s *mockBulkStripe) IsOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}
func (s *mockBulkStripe) close() {
	s.mu.Lock()
	s.open = false
	s.mu.Unlock()
}
func (s *mockBulkStripe) deliverAck(opID, nextIdx, uniqueBytes uint64) {
	ack := make([]byte, bulkAckFrameSize)
	ack[0] = binaryFrameBulkAck
	ack[1] = chunkEnvelopeVersion
	binary.BigEndian.PutUint64(ack[2:10], opID)
	binary.BigEndian.PutUint64(ack[10:18], nextIdx)
	binary.BigEndian.PutUint64(ack[18:26], uniqueBytes)
	s.mu.Lock()
	fn := s.onMsg
	s.mu.Unlock()
	if fn != nil {
		fn(ack)
	}
}

type stripeTestEndpoint struct {
	lane      multilane.Lane
	mu        sync.Mutex
	sentTexts []string
	queued    []byte
	onMsg     func([]byte)
	buffered  atomic.Uint64
}

func (e *stripeTestEndpoint) SendText(s string) error {
	e.mu.Lock()
	e.sentTexts = append(e.sentTexts, s)
	e.mu.Unlock()
	return nil
}
func (e *stripeTestEndpoint) SendBinary([]byte) error                              { return nil }
func (e *stripeTestEndpoint) SendBinaryClass(multilane.TrafficClass, []byte) error { return nil }
func (e *stripeTestEndpoint) BufferedAmount() uint64                               { return e.buffered.Load() }
func (e *stripeTestEndpoint) SetOnMessage(fn func([]byte)) {
	e.mu.Lock()
	e.onMsg = fn
	queued := e.queued
	e.queued = nil
	e.mu.Unlock()
	if queued != nil {
		fn(queued)
	}
}

type mockStripeChannelSet struct {
	control *stripeTestEndpoint
	media   *stripeTestEndpoint
	bulk    *stripeTestEndpoint

	mu             sync.Mutex
	primary        *mockBulkStripe
	aux            []*mockBulkStripe
	openAuxCount   int
	pacerActivated atomic.Int32
	pacerAcks      atomic.Int64
	pacerDeact     atomic.Int32
	onStripeOpen   func(multilane.BulkStripe)
	onStripeClose  func(int)
	closeListeners []func()
}

func (c *mockStripeChannelSet) Endpoint(lane multilane.Lane) multilane.Endpoint {
	switch lane {
	case multilane.LaneControl:
		return c.control
	case multilane.LaneMedia:
		return c.media
	case multilane.LaneBulk:
		return c.bulk
	default:
		return nil
	}
}
func (c *mockStripeChannelSet) SetOnOpen(func())  {}
func (c *mockStripeChannelSet) SetOnClose(func()) {}
func (c *mockStripeChannelSet) Close() error      { return nil }
func (c *mockStripeChannelSet) AddOnClose(fn func()) {
	c.mu.Lock()
	c.closeListeners = append(c.closeListeners, fn)
	c.mu.Unlock()
}
func (c *mockStripeChannelSet) PrimaryBulkStripe() multilane.BulkStripe { return c.primary }
func (c *mockStripeChannelSet) OpenAuxStripes(
	count int,
	_ time.Duration,
	onOffer func(int, string),
	_ func(int, []byte),
	onOpen func(multilane.BulkStripe),
	onClose func(int),
) {
	c.mu.Lock()
	c.openAuxCount = count
	c.onStripeOpen = onOpen
	c.onStripeClose = onClose
	aux := append([]*mockBulkStripe(nil), c.aux...)
	c.mu.Unlock()
	for _, st := range aux {
		onOffer(st.id, "mock-offer")
		onOpen(st)
	}
}
func (c *mockStripeChannelSet) HandleStripeAnswer(int, string) error { return nil }
func (c *mockStripeChannelSet) HandleStripeICE(int, []byte) error    { return nil }
func (c *mockStripeChannelSet) ActivatePacer(time.Duration)          { c.pacerActivated.Add(1) }
func (c *mockStripeChannelSet) OnPacerAck(b int64, _ time.Time)      { c.pacerAcks.Store(b) }
func (c *mockStripeChannelSet) DeactivatePacer()                     { c.pacerDeact.Add(1) }
func (c *mockStripeChannelSet) CloseAuxStripes()                     {}

type mockMemStorage struct {
	data []byte
	sha1 string
}

func (s *mockMemStorage) ListFiles(string) ([]cloudwebdav.FileInfo, error) {
	return []cloudwebdav.FileInfo{{Name: "test.bin", Size: int64(len(s.data))}}, nil
}
func (s *mockMemStorage) GetFile(_ string, w io.Writer) (int64, error) {
	n, err := io.Copy(w, bytes.NewReader(s.data))
	return n, err
}
func (s *mockMemStorage) GetSHA1(string) string { return s.sha1 }

func TestStripedBulkTransferWithMidFlightDropAndHedging(t *testing.T) {
	payload := make([]byte, 2*1024*1024+12345) // ~2 MiB + odd tail (~33 chunks)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	sum := sha1.Sum(payload)
	expectedHex := hex.EncodeToString(sum[:])

	var rxMu sync.Mutex
	received := make(map[uint64][]byte)
	nextIdx := uint64(0)
	uniqueBytes := uint64(0)
	droppedOnce := false
	usedStripes := make(map[int]int)

	var cs *mockStripeChannelSet
	onSend := func(stripeID int, frame []byte) error {
		require.GreaterOrEqual(t, len(frame), indexedChunkEnvelopeSize)
		require.Equal(t, binaryFrameIndexedFileChunk, frame[0])
		require.Equal(t, chunkEnvelopeVersion, frame[1])
		opID := binary.BigEndian.Uint64(frame[2:10])
		chunkIdx := binary.BigEndian.Uint64(frame[14:22])
		chunkData := append([]byte(nil), frame[indexedChunkEnvelopeSize:]...)

		rxMu.Lock()
		usedStripes[stripeID]++
		// Simulate stripe 1 dropping a chunk and dying mid-download!
		if stripeID == 1 && !droppedOnce {
			droppedOnce = true
			rxMu.Unlock()
			cs.aux[0].close()
			if cs.onStripeClose != nil {
				cs.onStripeClose(1)
			}
			return errors.New("simulated stripe 1 drop")
		}
		if chunkIdx >= nextIdx {
			if _, exists := received[chunkIdx]; !exists {
				received[chunkIdx] = chunkData
				uniqueBytes += uint64(len(chunkData))
				for {
					if _, ok := received[nextIdx]; !ok {
						break
					}
					nextIdx++
				}
			}
		}
		ackNext := nextIdx
		ackBytes := uniqueBytes
		rxMu.Unlock()

		// Deliver ack back asynchronously on primary stripe.
		go cs.primary.deliverAck(opID, ackNext, ackBytes)
		return nil
	}

	primary := &mockBulkStripe{id: 0, open: true, onSend: onSend}
	aux1 := &mockBulkStripe{id: 1, open: true, onSend: onSend}
	aux2 := &mockBulkStripe{id: 2, open: true, onSend: onSend}
	aux3 := &mockBulkStripe{id: 3, open: true, onSend: onSend}

	controlEp := &stripeTestEndpoint{lane: multilane.LaneControl}
	mediaEp := &stripeTestEndpoint{lane: multilane.LaneMedia}
	bulkEp := &stripeTestEndpoint{lane: multilane.LaneBulk}

	cs = &mockStripeChannelSet{
		control: controlEp,
		media:   mediaEp,
		bulk:    bulkEp,
		primary: primary,
		aux:     []*mockBulkStripe{aux1, aux2, aux3},
	}
	storage := &mockMemStorage{data: payload, sha1: expectedHex}
	mgr := NewManager(cs, storage, 0)

	doneCh := make(chan int64, 1)
	mgr.OnDownloadComplete = func(n int64) { doneCh <- n }

	// Step 1: Browser advertises striped direct caps + RTT.
	mgr.HandleMessage([]byte(`{"type":"direct_caps","striped_bulk":true,"max_stripes":4,"ts":100}`))
	mgr.HandleMessage([]byte(`{"type":"direct_rtt","rtt_ms":40}`))
	require.Equal(t, 3, cs.openAuxCount)

	// Step 2: Request file download.
	mgr.HandleMessage([]byte(`{"type":"file_request","path":"/test.bin","request_id":"req-1"}`))

	select {
	case total := <-doneCh:
		require.Equal(t, int64(len(payload)), total)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for striped download to complete")
	}

	// Verify byte-exact SHA-1 reassembly across stripes!
	rxMu.Lock()
	var out bytes.Buffer
	for i := uint64(0); i < nextIdx; i++ {
		out.Write(received[i])
	}
	rxMu.Unlock()
	gotSum := sha1.Sum(out.Bytes())
	require.Equal(t, expectedHex, hex.EncodeToString(gotSum[:]))
	require.Equal(t, int32(1), cs.pacerActivated.Load())
	require.Equal(t, int32(1), cs.pacerDeact.Load())
	require.Equal(t, int64(len(payload)), cs.pacerAcks.Load())

	// Verify chunk_end included total_chunks matching nextIdx.
	controlEp.mu.Lock()
	var foundEnd bool
	for _, txt := range controlEp.sentTexts {
		var m map[string]any
		if json.Unmarshal([]byte(txt), &m) == nil && m["type"] == "chunk_end" {
			foundEnd = true
			require.Equal(t, float64(nextIdx), m["total_chunks"])
		}
	}
	controlEp.mu.Unlock()
	require.True(t, foundEnd, "expected chunk_end with total_chunks")
}

func TestPrimaryBulkFallbackByRTTAndAvailableStripes(t *testing.T) {
	tr := &stripedTransfer{rtt: highRTTThreshold}
	tr.auxOpenCount.Store(2)
	tr.openCount.Store(3)
	require.True(t, tr.primaryYieldsBulk())
	require.EqualValues(t, initialStripeHighWater, tr.highWaterBytes())
	tr.estRateBps.Store(100_000_000)
	require.EqualValues(t, multiStripeHighWater, tr.highWaterBytes())
	tr.rtt -= time.Millisecond
	require.False(t, tr.primaryYieldsBulk())
	tr.rtt = highRTTThreshold
	tr.auxOpenCount.Store(1)
	require.False(t, tr.primaryYieldsBulk())
	tr.auxOpenCount.Store(0)
	tr.openCount.Store(1)
	require.EqualValues(t, singleStripeHighWater, tr.highWaterBytes())
}

func TestQueuedCapsDuringManagerInstallation(t *testing.T) {
	control := &stripeTestEndpoint{queued: []byte(`{"type":"direct_caps","striped_bulk":true,"max_stripes":5}`)}
	cs := &mockStripeChannelSet{control: control, primary: &mockBulkStripe{open: true}}
	m := NewManager(cs, nil, 0)
	require.True(t, m.isStripedEnabled())
	require.Len(t, control.sentTexts, 1)
	require.Contains(t, control.sentTexts[0], "direct_caps_ack")
}

func TestBulkCancelReleasesOnlyMatchingOperation(t *testing.T) {
	sent := make(chan struct{}, 1)
	cs := &mockStripeChannelSet{control: &stripeTestEndpoint{}, primary: &mockBulkStripe{open: true, onSend: func(int, []byte) error {
		select {
		case sent <- struct{}{}:
		default:
		}
		return nil // sink failed, so no ACK
	}}}
	m := NewManager(cs, &mockMemStorage{data: []byte("abc")}, 0)
	m.handleDirectCaps(true, 1, 0)
	id, ok := m.acquireBulk("a")
	require.True(t, ok)
	go m.streamFile("/test.bin", "a", id)
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("no frame sent")
	}
	cancel := func(op uint64) {
		m.HandleMessage([]byte(`{"type":"bulk_cancel","operation_id":"` + operationIDString(op) + `"}`))
	}
	cancel(id + 1)
	require.NoError(t, m.bulkContext().Err())
	cancel(id)
	require.Eventually(t, func() bool { return !m.bulkTransfer.Load() }, time.Second, time.Millisecond)
	require.Zero(t, m.downloads.Load())
	next, ok := m.acquireBulk("b")
	require.True(t, ok)
	defer m.releaseBulk(next)
	cancel(id)
	require.NoError(t, m.bulkContext().Err())
}

func TestStripesWaitForTheFileHeaderToArrive(t *testing.T) {
	control := &stripeTestEndpoint{}
	var sent atomic.Int32
	cs := &mockStripeChannelSet{control: control, primary: &mockBulkStripe{open: true, onSend: func(int, []byte) error {
		sent.Add(1)
		return nil
	}}}
	m := NewManager(cs, &mockMemStorage{data: []byte("abc")}, 0)
	m.handleDirectCaps(true, 1, 0)
	id, ok := m.acquireBulk("a")
	require.True(t, ok)

	control.buffered.Store(1) // the header is still queued behind video
	go m.streamFile("/test.bin", "a", id)
	require.Never(t, func() bool { return sent.Load() > 0 }, 50*time.Millisecond, 5*time.Millisecond)

	control.buffered.Store(0)
	require.Eventually(t, func() bool { return sent.Load() > 0 }, time.Second, time.Millisecond)
	m.HandleMessage([]byte(`{"type":"bulk_cancel","operation_id":"` + operationIDString(id) + `"}`))
}

func TestHedgerCancelsUnacknowledgedTail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &stripedTransfer{ctx: ctx, cancel: cancel, doneCh: make(chan struct{})}
	tr.totalChunks.Store(1)
	tr.issuedIdx.Store(1)
	tr.wg.Add(1)
	go tr.runHedger(30 * time.Millisecond)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("missing ACK did not stop sender")
	}
	tr.wg.Wait()
}

func TestStripedAckRejectsUnissuedFrontierAndBytes(t *testing.T) {
	cs := &mockStripeChannelSet{control: &stripeTestEndpoint{}, primary: &mockBulkStripe{open: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &stripedTransfer{
		operationID: 7,
		host:        cs,
		ctx:         ctx,
		cancel:      cancel,
		ackWakeCh:   make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
		inflight:    map[int64]*inflightChunk{0: {owner: 0}},
	}
	tr.totalChunks.Store(2)
	tr.issuedIdx.Store(2)
	tr.dispatchedIdx.Store(1)
	tr.dispatchedBytes.Store(1024)

	now := time.Now()
	// Spoofed ACK jumping past dispatched chunk count must be ignored.
	tr.onAck(2, 1024, now)
	require.Zero(t, tr.ackedIdx.Load())
	require.Zero(t, tr.ackedBytes.Load())
	select {
	case <-tr.doneCh:
		t.Fatal("spoofed frontier ACK prematurely completed transfer")
	default:
	}

	// Spoofed ACK claiming more bytes than dispatched must be ignored.
	tr.onAck(1, 2048, now)
	require.Zero(t, tr.ackedIdx.Load())
	require.Zero(t, tr.ackedBytes.Load())
	require.Zero(t, cs.pacerAcks.Load())

	// Negative values must be ignored.
	tr.onAck(-1, 512, now)
	tr.onAck(1, -1, now)
	require.Zero(t, tr.ackedIdx.Load())
	require.Zero(t, tr.ackedBytes.Load())

	// Valid ACK within dispatched bounds advances frontier and pacer.
	tr.onAck(1, 1024, now)
	require.EqualValues(t, 1, tr.ackedIdx.Load())
	require.EqualValues(t, 1024, tr.ackedBytes.Load())
	require.EqualValues(t, 1024, cs.pacerAcks.Load())

	// Now dispatch chunk 1; valid completion ACK finishes transfer.
	tr.dispatchedIdx.Store(2)
	tr.dispatchedBytes.Store(2048)
	tr.onAck(2, 2048, now)
	select {
	case <-tr.doneCh:
	default:
		t.Fatal("valid completion ACK did not finish transfer")
	}
}

func TestHandleBulkAckMessageRejectsOverflow(t *testing.T) {
	cs := &mockStripeChannelSet{control: &stripeTestEndpoint{}, primary: &mockBulkStripe{open: true}}
	m := NewManager(cs, nil, 0)
	tr := &stripedTransfer{
		operationID: 9,
		host:        cs,
		ackWakeCh:   make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
		inflight:    make(map[int64]*inflightChunk),
	}
	tr.totalChunks.Store(1)
	tr.dispatchedIdx.Store(1)
	tr.dispatchedBytes.Store(512)
	m.stripes.activeTransfer = tr

	frame := make([]byte, bulkAckFrameSize)
	frame[0] = binaryFrameBulkAck
	frame[1] = chunkEnvelopeVersion
	binary.BigEndian.PutUint64(frame[2:10], 9)
	binary.BigEndian.PutUint64(frame[10:18], ^uint64(0))
	binary.BigEndian.PutUint64(frame[18:26], 100)
	m.handleBulkAckMessage(frame)
	require.Zero(t, tr.ackedIdx.Load())
	require.Zero(t, tr.ackedBytes.Load())
}
