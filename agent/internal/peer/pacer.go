package peer

import (
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// PacerConfig configures the zero-fork adaptive UDP pacer attached via
// pion/webrtc's SettingEngine.SetNet.
type PacerConfig struct {
	BurstBytes     float64 // token-bucket burst allowance (default 16 KiB)
	StartupGain    float64 // multiplier while delivery rate is climbing (default 1.8)
	SteadyGain     float64 // cruise multiplier once delivery rate plateaus (default 1.00)
	HighRTTMaxMbps float64 // optional per-session ceiling at RTT >= 30ms (0 = adaptive only)
	MinMbps        float64 // initial startup floor when RTT >= 10ms (default 24 Mbps)
}

// wireOverheadFactor converts unique bulk payload bytes (from browser acks) into
// approximate UDP/IP/DTLS/SCTP wire bytes charged by Wait(). Measured at ~1.172x
// on real WAN Chrome DataChannel transfers (64 KiB messages over 1200 B SCTP MTU).
const wireOverheadFactor = 1.17

// UDPPacer smooths pion/sctp's unpaced slow-start and congestion-avoidance bursts
// across a session's direct PeerConnections using browser delivery-rate acks.
// Small packets (<200 B: STUN, DTLS handshake, SACK, control) are never paced.
type UDPPacer struct {
	cfg PacerConfig

	mu            sync.Mutex
	tokens        float64
	lastTokenTime time.Time
	rateBps       float64 // bytes/sec; 0 means unlimited
	active        atomic.Bool

	estMu          sync.Mutex
	lastAckBytes   int64
	lastAckTime    time.Time
	rttEst         time.Duration
	samples        []bwSample
	inSteady       bool
	flatCount      int
	prevMaxBps     float64
	probeCycle     int
	startupWindows int
}

type bwSample struct {
	at  time.Time
	bps float64
}

func NewUDPPacer(cfg PacerConfig) *UDPPacer {
	if cfg.BurstBytes <= 0 {
		cfg.BurstBytes = 16 * 1024
	}
	if cfg.StartupGain <= 0 {
		cfg.StartupGain = 1.8
	}
	if cfg.SteadyGain <= 0 {
		cfg.SteadyGain = 1.00
	}
	if cfg.MinMbps <= 0 {
		cfg.MinMbps = 24
	}
	return &UDPPacer{
		cfg:           cfg,
		tokens:        cfg.BurstBytes,
		lastTokenTime: time.Now(),
	}
}

// Activate engages adaptive pacing for a bulk transfer on a path with estimated rtt.
// On very low-RTT LAN paths (<10ms), rate starts unlimited so loopback/LAN is never capped.
// ackedBytes is the acknowledged total so far.
func (p *UDPPacer) Activate(rtt time.Duration, ackedBytes int64) {
	if p == nil {
		return
	}
	now := time.Now()
	p.mu.Lock()
	p.tokens = p.cfg.BurstBytes
	p.lastTokenTime = now
	if rtt < 10*time.Millisecond {
		p.rateBps = 0
	} else {
		p.rateBps = p.pacingRate(0, rtt, true)
	}
	p.mu.Unlock()

	p.estMu.Lock()
	p.lastAckBytes = ackedBytes
	p.lastAckTime = now
	p.rttEst = rtt
	p.samples = nil
	p.inSteady = false
	p.flatCount = 0
	p.prevMaxBps = 0
	p.probeCycle = 0
	p.startupWindows = 0
	p.estMu.Unlock()

	p.active.Store(true)
}

// Resume continues after a short pause with the rate found before it.
func (p *UDPPacer) Resume(ackedBytes int64, now time.Time) {
	if p == nil {
		return
	}
	p.estMu.Lock()
	p.lastAckBytes, p.lastAckTime = ackedBytes, now
	p.estMu.Unlock()
	p.active.Store(true)
}

// Deactivate disables pacing when no bulk transfer is active.
func (p *UDPPacer) Deactivate() {
	if p == nil {
		return
	}
	p.active.Store(false)
}

// OnAck updates the delivery-rate estimate from cumulative unique payload bytes
// acknowledged by the browser.
func (p *UDPPacer) OnAck(totalAckedBytes int64, now time.Time) {
	if p == nil || !p.active.Load() {
		return
	}
	p.estMu.Lock()
	defer p.estMu.Unlock()

	// On ultra-low-RTT LAN (<10ms), stay unlimited.
	if p.rttEst < 10*time.Millisecond {
		return
	}

	win := p.rttEst
	if win < 35*time.Millisecond {
		win = 35 * time.Millisecond
	}
	if win > 100*time.Millisecond {
		win = 100 * time.Millisecond
	}

	dt := now.Sub(p.lastAckTime)
	if dt < win {
		return
	}
	dBytes := totalAckedBytes - p.lastAckBytes
	if dBytes <= 0 {
		return
	}
	instBps := (float64(dBytes) / dt.Seconds()) * wireOverheadFactor
	p.lastAckBytes = totalAckedBytes
	p.lastAckTime = now

	keepDur := 16 * win
	if keepDur < 1200*time.Millisecond {
		keepDur = 1200 * time.Millisecond
	}
	if keepDur > 2000*time.Millisecond {
		keepDur = 2000 * time.Millisecond
	}
	p.samples = append(p.samples, bwSample{at: now, bps: instBps})
	cut := 0
	for cut < len(p.samples) && now.Sub(p.samples[cut].at) > keepDur {
		cut++
	}
	if cut > 0 {
		p.samples = p.samples[cut:]
	}

	// Use 2nd-highest sample once >=4 samples exist so single-interval ack compression
	// cannot spike the pacing rate above bottleneck capacity.
	top1, top2 := 0.0, 0.0
	for _, s := range p.samples {
		if s.bps > top1 {
			top2 = top1
			top1 = s.bps
		} else if s.bps > top2 {
			top2 = s.bps
		}
	}
	maxBps := top1
	if len(p.samples) >= 4 && top2 > 0 {
		maxBps = top2
	}

	if !p.inSteady {
		if maxBps > p.prevMaxBps*1.15 {
			p.prevMaxBps = maxBps
			p.flatCount = 0
		} else {
			p.flatCount++
			if p.flatCount >= 3 {
				p.inSteady = true
			}
		}
	} else if maxBps > p.prevMaxBps {
		p.prevMaxBps = maxBps
	} else if maxBps < p.prevMaxBps*0.6 {
		// Re-enter startup ramp if bottleneck genuinely dropped for >keepDur
		// so subsequent recovery doesn't crawl at SteadyGain^N.
		p.inSteady = false
		p.prevMaxBps = maxBps
		p.flatCount = 0
	}

	gain := p.cfg.StartupGain
	if p.inSteady {
		// BBR-style 8-window probe/drain/cruise cycle: probe +15% for one RTT,
		// drain -15% on the next RTT so router queues stay empty, then cruise
		// at SteadyGain (1.00x measured wire delivery rate).
		switch p.probeCycle {
		case 0:
			gain = p.cfg.SteadyGain + 0.15
		case 1:
			gain = p.cfg.SteadyGain - 0.15
			if gain < 0.75 {
				gain = 0.75
			}
		default:
			gain = p.cfg.SteadyGain
		}
		p.probeCycle = (p.probeCycle + 1) % 8
	}

	p.startupWindows++
	p.mu.Lock()
	p.rateBps = p.pacingRate(maxBps*gain, p.rttEst, p.startupWindows < 6)
	p.mu.Unlock()
}

// pacingRate converts the optional long-path ceiling to bytes/sec. Start at
// one third of that estimate for the first six windows, then allow the full
// adaptive range down to MinMbps, even after an ACK gap expires the samples.
func (p *UDPPacer) pacingRate(target float64, rtt time.Duration, startup bool) float64 {
	const bytesPerMbps = 1e6 / 8
	target = max(target, p.cfg.MinMbps*bytesPerMbps)
	if rtt < 30*time.Millisecond || p.cfg.HighRTTMaxMbps <= 0 {
		return target
	}
	ceiling := p.cfg.HighRTTMaxMbps * bytesPerMbps
	if startup {
		target = max(target, ceiling/3)
	}
	return min(target, ceiling)
}

// CurrentMbps returns the current pacing target in Mbps (0 = unlimited).
func (p *UDPPacer) CurrentMbps() float64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rateBps * 8.0 / 1e6
}

// Wait paces an outbound UDP datagram. Small packets (<200 B) bypass pacing so
// STUN, DTLS handshakes, SACKs, and control messages are never delayed.
func (p *UDPPacer) Wait(packetBytes int) {
	if p == nil || !p.active.Load() || packetBytes < 200 {
		return
	}
	wire := float64(packetBytes + 28) // IP + UDP headers
	var sleep time.Duration
	p.mu.Lock()
	rate := p.rateBps
	if rate > 0 {
		now := time.Now()
		dt := now.Sub(p.lastTokenTime).Seconds()
		p.lastTokenTime = now
		p.tokens += dt * rate
		if p.tokens > p.cfg.BurstBytes {
			p.tokens = p.cfg.BurstBytes
		}
		p.tokens -= wire
		if p.tokens < 0 {
			need := time.Duration((-p.tokens / rate) * float64(time.Second))
			// Coalesce sub-500us sleeps to avoid OS timer oversleep jitter.
			if need > 500*time.Microsecond {
				sleep = need
			}
		}
	}
	p.mu.Unlock()
	if sleep > 0 {
		time.Sleep(sleep)
	}
}

type pacedNet struct {
	*stdnet.Net
	pacer *UDPPacer
}

// NewPacedNet returns a pion transport.Net that paces outbound UDP datagrams
// through pacer.
func NewPacedNet(pacer *UDPPacer) (transport.Net, error) {
	base, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &pacedNet{Net: base, pacer: pacer}, nil
}

func (n *pacedNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.Net.ListenUDP(network, locAddr)
	if err != nil {
		return nil, err
	}
	if locAddr != nil && locAddr.IP.IsMulticast() {
		return c, nil
	}
	return &pacedUDPConn{UDPConn: c, pacer: n.pacer}, nil
}

func (n *pacedNet) ListenPacket(network, address string) (net.PacketConn, error) {
	c, err := n.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	return &pacedPacketConn{PacketConn: c, pacer: n.pacer}, nil
}

type pacedUDPConn struct {
	transport.UDPConn
	pacer *UDPPacer
}

func (c *pacedUDPConn) Write(b []byte) (int, error) {
	c.pacer.Wait(len(b))
	return c.UDPConn.Write(b)
}

func (c *pacedUDPConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.pacer.Wait(len(b))
	return c.UDPConn.WriteTo(b, addr)
}

func (c *pacedUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	c.pacer.Wait(len(b))
	return c.UDPConn.WriteToUDP(b, addr)
}

type pacedPacketConn struct {
	net.PacketConn
	pacer *UDPPacer
}

func (c *pacedPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.pacer.Wait(len(b))
	return c.PacketConn.WriteTo(b, addr)
}
