//go:build e2eparity

package e2eparity

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const shimCoalesceWindow = 500 * time.Microsecond

type shimConfig struct {
	RateMbps  float64
	QueueKB   float64
	RTTMs     float64
	LossModel string
	Loss      float64
	GEBurst   float64
}

type shimStats struct {
	Forwarded int64
	WriteErrs int64
	TailDrops int64
	LossDrops int64
	LateGt5ms int64
}

func (s shimStats) lateFracGt5ms() float64 {
	total := s.Forwarded + s.WriteErrs
	if total <= 0 {
		return 0
	}
	return float64(s.LateGt5ms) / float64(total)
}

type serialEntry struct {
	serialEnd time.Time
	size      int64
}

type shimPacket struct {
	conn      *net.UDPConn
	data      []byte
	dst       *net.UDPAddr
	deliverAt time.Time
	measured  bool
}

type dirLink struct {
	rateBytesPerSec float64
	maxQueueBytes   int64
	oneWayDelay     time.Duration
	lossModel       string
	loss            float64
	geBurst         float64

	transferActive atomic.Bool

	mu          sync.Mutex
	rng         *rand.Rand
	inBad       bool
	nextFree    time.Time
	inQueue     []serialEntry
	inQueueHead int
	queuedBytes int64
	deliver     []shimPacket
	deliverHead int
	notify      chan struct{}
	done        chan struct{}
	wg          sync.WaitGroup
	closed      bool

	forwarded atomic.Int64
	writeErrs atomic.Int64
	tailDrops atomic.Int64
	lossDrops atomic.Int64
	lateGt5ms atomic.Int64
}

func newDirLink(cfg shimConfig, seed1, seed2 uint64) *dirLink {
	rateBps := 0.0
	if cfg.RateMbps > 0 {
		rateBps = cfg.RateMbps * 1e6 / 8.0
	}
	maxQ := int64(0)
	if cfg.QueueKB > 0 {
		maxQ = int64(cfg.QueueKB * 1024)
	}
	oneWay := time.Duration(cfg.RTTMs * float64(time.Millisecond) / 2.0)
	model := strings.ToLower(strings.TrimSpace(cfg.LossModel))
	if model == "" {
		model = "bernoulli"
	}
	burst := cfg.GEBurst
	if burst < 1 {
		burst = 1
	}

	d := &dirLink{
		rateBytesPerSec: rateBps,
		maxQueueBytes:   maxQ,
		oneWayDelay:     oneWay,
		lossModel:       model,
		loss:            cfg.Loss,
		geBurst:         burst,
		rng:             rand.New(rand.NewPCG(seed1, seed2)),
		notify:          make(chan struct{}, 1),
		done:            make(chan struct{}),
	}
	d.wg.Add(1)
	go d.drainLoop()
	return d
}

// activateTransfer turns on rate limiting, tail-drop queueing, loss injection,
// and transfer metric accounting cleanly after ICE/DTLS/stripe setup finishes.
func (d *dirLink) activateTransfer() {
	d.mu.Lock()
	d.inBad = false
	d.nextFree = time.Time{}
	d.inQueue = d.inQueue[:0]
	d.inQueueHead = 0
	d.queuedBytes = 0
	d.forwarded.Store(0)
	d.writeErrs.Store(0)
	d.tailDrops.Store(0)
	d.lossDrops.Store(0)
	d.lateGt5ms.Store(0)
	d.transferActive.Store(true)
	d.mu.Unlock()
}

func (d *dirLink) shouldDropLocked() bool {
	if d.loss <= 0 {
		return false
	}
	if d.loss >= 1 {
		return true
	}
	if d.lossModel == "ge" || d.lossModel == "gilbert-elliott" {
		r := 1.0 / d.geBurst
		pGB := (d.loss * r) / (1.0 - d.loss)
		if pGB > 1 {
			pGB = 1
		}
		if d.inBad {
			if d.rng.Float64() < r {
				d.inBad = false
			}
		} else {
			if d.rng.Float64() < pGB {
				d.inBad = true
			}
		}
		return d.inBad
	}
	return d.rng.Float64() < d.loss
}

func (d *dirLink) enqueue(conn *net.UDPConn, data []byte, dst *net.UDPAddr) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}

	active := d.transferActive.Load()
	now := time.Now()

	var deliverAt time.Time
	if !active {
		// Pre-transfer setup phase: preserve propagation RTT so direct_caps
		// measures the real shaped RTT, without injecting loss or bottleneck
		// drops that could stall ICE/DTLS/stripe setup.
		deliverAt = now.Add(d.oneWayDelay)
	} else {
		if d.shouldDropLocked() {
			d.lossDrops.Add(1)
			d.mu.Unlock()
			return
		}

		for d.inQueueHead < len(d.inQueue) && !d.inQueue[d.inQueueHead].serialEnd.After(now) {
			d.queuedBytes -= d.inQueue[d.inQueueHead].size
			d.inQueueHead++
		}
		if d.inQueueHead == len(d.inQueue) {
			d.inQueue = d.inQueue[:0]
			d.inQueueHead = 0
			d.queuedBytes = 0
		} else if d.inQueueHead >= 256 && d.inQueueHead*2 >= len(d.inQueue) {
			n := copy(d.inQueue, d.inQueue[d.inQueueHead:])
			d.inQueue = d.inQueue[:n]
			d.inQueueHead = 0
		}

		n := int64(len(data))
		if d.maxQueueBytes > 0 && d.rateBytesPerSec > 0 && d.queuedBytes+n > d.maxQueueBytes {
			d.tailDrops.Add(1)
			d.mu.Unlock()
			return
		}

		serialStart := now
		if d.nextFree.After(serialStart) {
			serialStart = d.nextFree
		}
		var serDur time.Duration
		if d.rateBytesPerSec > 0 {
			serDur = time.Duration(float64(n) / d.rateBytesPerSec * float64(time.Second))
		}
		serialEnd := serialStart.Add(serDur)
		d.nextFree = serialEnd
		if d.maxQueueBytes > 0 && serDur > 0 {
			d.inQueue = append(d.inQueue, serialEntry{serialEnd: serialEnd, size: n})
			d.queuedBytes += n
		}
		deliverAt = serialEnd.Add(d.oneWayDelay)
	}

	wasEmpty := d.deliverHead == len(d.deliver)
	d.deliver = append(d.deliver, shimPacket{
		conn:      conn,
		data:      data,
		dst:       dst,
		deliverAt: deliverAt,
		measured:  active,
	})
	if wasEmpty {
		select {
		case d.notify <- struct{}{}:
		default:
		}
	}
	d.mu.Unlock()
}

func (d *dirLink) drainLoop() {
	defer d.wg.Done()
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	var batch []shimPacket
	for {
		select {
		case <-d.done:
			return
		case <-d.notify:
		}

		for {
			now := time.Now()
			d.mu.Lock()
			if d.deliverHead >= len(d.deliver) {
				d.deliver = d.deliver[:0]
				d.deliverHead = 0
				d.mu.Unlock()
				break
			}

			batch = batch[:0]
			for d.deliverHead < len(d.deliver) && !d.deliver[d.deliverHead].deliverAt.After(now) {
				batch = append(batch, d.deliver[d.deliverHead])
				d.deliver[d.deliverHead] = shimPacket{}
				d.deliverHead++
			}
			var wait time.Duration
			if d.deliverHead == len(d.deliver) {
				d.deliver = d.deliver[:0]
				d.deliverHead = 0
			} else {
				if d.deliverHead >= 256 && d.deliverHead*2 >= len(d.deliver) {
					n := copy(d.deliver, d.deliver[d.deliverHead:])
					d.deliver = d.deliver[:n]
					d.deliverHead = 0
				}
				if len(batch) == 0 {
					wait = d.deliver[d.deliverHead].deliverAt.Sub(now)
				}
			}
			d.mu.Unlock()

			if len(batch) > 0 {
				for _, pkt := range batch {
					sendTime := time.Now()
					if pkt.measured && sendTime.Sub(pkt.deliverAt) > 5*time.Millisecond {
						d.lateGt5ms.Add(1)
					}
					if _, err := pkt.conn.WriteToUDP(pkt.data, pkt.dst); err != nil {
						if pkt.measured {
							d.writeErrs.Add(1)
						}
					} else if pkt.measured {
						d.forwarded.Add(1)
					}
				}
				continue
			}

			if wait < shimCoalesceWindow {
				wait = shimCoalesceWindow
			}
			timer.Reset(wait)
			select {
			case <-d.done:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
			}
		}
	}
}

func (d *dirLink) stats() shimStats {
	return shimStats{
		Forwarded: d.forwarded.Load(),
		WriteErrs: d.writeErrs.Load(),
		TailDrops: d.tailDrops.Load(),
		LossDrops: d.lossDrops.Load(),
		LateGt5ms: d.lateGt5ms.Load(),
	}
}

func (d *dirLink) close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	close(d.done)
	d.mu.Unlock()
	d.wg.Wait()
}

// ShimFlow is one UDP 5-tuple socket (one PeerConnection / stripe) sharing a
// parent ShimLink bottleneck.
type ShimFlow struct {
	parent *ShimLink
	conn   *net.UDPConn

	mu    sync.Mutex
	peerA *net.UDPAddr
	peerB *net.UDPAddr
}

func (f *ShimFlow) Addr() *net.UDPAddr {
	return f.conn.LocalAddr().(*net.UDPAddr)
}

func (f *ShimFlow) SetPeerA(addr *net.UDPAddr) {
	f.mu.Lock()
	f.peerA = cloneUDPAddr(addr)
	f.mu.Unlock()
}

// ShimLink is a shared full-duplex 500us-coalesced loopback UDP bottleneck
// supporting multiple concurrent WebRTC PeerConnections (primary + aux stripes).
type ShimLink struct {
	aToB *dirLink
	bToA *dirLink

	mu     sync.Mutex
	flows  []*ShimFlow
	closed bool
	wg     sync.WaitGroup
}

func newShimLink(cfg shimConfig) (*ShimLink, error) {
	if cfg.Loss < 0 || cfg.Loss > 1 {
		return nil, errors.New("shim loss must be between 0 and 1")
	}
	return &ShimLink{
		aToB: newDirLink(cfg, 0x51a7e001, 0x9e3779b9),
		bToA: newDirLink(cfg, 0x51a7e002, 0x7f4a7c15),
	}, nil
}

// NewFlow binds a fresh 127.0.0.1 UDP socket feeding the shared ShimLink queues.
func (s *ShimLink) NewFlow() (*ShimFlow, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, fmt.Errorf("listen udp4 127.0.0.1: %w", err)
	}
	_ = conn.SetReadBuffer(16 << 20)
	_ = conn.SetWriteBuffer(16 << 20)

	f := &ShimFlow{parent: s, conn: conn}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return nil, errors.New("shim link closed")
	}
	s.flows = append(s.flows, f)
	s.wg.Add(1)
	s.mu.Unlock()

	go s.readLoop(f)
	return f, nil
}

// ActivateTransfer enables bottleneck rate limiting, FIFO tail-drop, loss
// injection, and metric collection for the data transfer phase.
func (s *ShimLink) ActivateTransfer() {
	s.aToB.activateTransfer()
	s.bToA.activateTransfer()
}

func (s *ShimLink) Stats() shimStats {
	a := s.aToB.stats()
	b := s.bToA.stats()
	return shimStats{
		Forwarded: a.Forwarded + b.Forwarded,
		WriteErrs: a.WriteErrs + b.WriteErrs,
		TailDrops: a.TailDrops + b.TailDrops,
		LossDrops: a.LossDrops + b.LossDrops,
		LateGt5ms: a.LateGt5ms + b.LateGt5ms,
	}
}

func (s *ShimLink) readLoop(f *ShimFlow) {
	defer s.wg.Done()
	buf := make([]byte, 64*1024)
	for {
		n, src, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		data := make([]byte, n)
		copy(data, buf[:n])

		f.mu.Lock()
		var (
			dst *net.UDPAddr
			dir *dirLink
		)
		switch {
		case sameUDPAddr(src, f.peerA):
			dst = f.peerB
			dir = s.aToB
		case sameUDPAddr(src, f.peerB):
			dst = f.peerA
			dir = s.bToA
		case f.peerB == nil && f.peerA != nil:
			f.peerB = cloneUDPAddr(src)
			dst = f.peerA
			dir = s.bToA
		}
		f.mu.Unlock()

		if dst != nil && dir != nil {
			dir.enqueue(f.conn, data, dst)
		}
	}
}

func (s *ShimLink) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	flows := append([]*ShimFlow(nil), s.flows...)
	s.mu.Unlock()

	for _, f := range flows {
		_ = f.conn.Close()
	}
	s.wg.Wait()
	s.aToB.close()
	s.bToA.close()
	return nil
}

func sameUDPAddr(a, b *net.UDPAddr) bool {
	return a != nil && b != nil && a.Port == b.Port && a.IP.Equal(b.IP)
}

func cloneUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	return &net.UDPAddr{
		IP:   append(net.IP(nil), a.IP...),
		Port: a.Port,
		Zone: a.Zone,
	}
}

func isIPv4(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}

func isPreferredLocalIPv4(s string) bool {
	ip := net.ParseIP(s)
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4[0] == 169 && v4[1] == 254 {
		return false
	}
	if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return false
	}
	return true
}

func parseIPv4UDPHostCandidate(line string) (string, int, bool) {
	fields := strings.Fields(line)
	if len(fields) < 8 {
		return "", 0, false
	}
	if !strings.HasPrefix(fields[0], "candidate:") && !strings.HasPrefix(fields[0], "a=candidate:") {
		return "", 0, false
	}
	if !strings.EqualFold(fields[2], "udp") || fields[7] != "host" || !isIPv4(fields[4]) {
		return "", 0, false
	}
	port, err := strconv.Atoi(fields[5])
	if err != nil || port <= 0 {
		return "", 0, false
	}
	return fields[4], port, true
}

// rewriteHostCandidate rewrites a gathered SDP so it contains ONLY one IPv4 UDP
// host candidate pointing at 127.0.0.1:<newPort>, preferring a 127.0.0.1 host
// candidate when present (pion with IncludeLoopback: true) and otherwise falling
// back to the best IPv4 UDP host candidate (Chrome answer).
func rewriteHostCandidate(sdp string, newPort int) (rewritten, origIP string, origPort int, err error) {
	lines := strings.Split(sdp, "\r\n")
	chosenIdx := -1
	chosenScore := -1
	for i, line := range lines {
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		ip, port, ok := parseIPv4UDPHostCandidate(line)
		if !ok {
			continue
		}
		score := 1
		if ip == "127.0.0.1" {
			score = 3
		} else if isPreferredLocalIPv4(ip) {
			score = 2
		}
		if score > chosenScore {
			chosenScore = score
			chosenIdx = i
			origIP = ip
			origPort = port
		}
	}
	if chosenIdx < 0 {
		return "", "", 0, errors.New("no IPv4 UDP host candidate found in SDP")
	}

	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if strings.HasPrefix(line, "a=candidate:") {
			if i == chosenIdx {
				fields := strings.Fields(line)
				fields[4] = "127.0.0.1"
				fields[5] = strconv.Itoa(newPort)
				out = append(out, strings.Join(fields, " "))
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\r\n"), origIP, origPort, nil
}
