package peer

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"sharebridge/agent/internal/directwt"
	"sharebridge/agent/internal/multilane"
)

var requiredLanes = []struct {
	lane  multilane.Lane
	label string
}{
	{multilane.LaneControl, "control"},
	{multilane.LaneMedia, "media"},
	{multilane.LaneBulk, "bulk"},
}

// Peer manages one WebRTC PeerConnection containing the three required lanes,
// plus optional auxiliary bulk-only stripe PeerConnections sharing an adaptive
// UDP pacer.
type Peer struct {
	pc         *webrtc.PeerConnection
	endpoints  map[multilane.Lane]*directEndpoint
	iceServers []webrtc.ICEServer
	relayOnly  bool
	pacer      *UDPPacer
	opts       NewOptions

	mu                  sync.Mutex
	opened              map[multilane.Lane]bool
	handshakeArmed      bool
	ready               bool
	onMessage           func([]byte)
	closed              bool
	openCallbackRunning bool
	closePending        bool
	closeNotified       bool
	onOpen              func()
	onClosed            func()
	closeListeners      []func()
	onICECandidate      func(init webrtc.ICECandidateInit)
	auxOpened           bool
	auxStripes          map[int]*auxStripe
	wtServer            *directwt.Server
	wtSession           *directwt.Session
	wtUnregister        func()
}

var (
	_ multilane.DirectStripeHost       = (*Peer)(nil)
	_ multilane.DirectWebTransportHost = (*Peer)(nil)
)

// New creates a PeerConnection with the given ICE servers.
// If relayOnly is true, forces ICETransportPolicyRelay to hide the agent's IP.
func New(iceServers []webrtc.ICEServer, relayOnly bool) (*Peer, error) {
	return NewWithOptions(iceServers, relayOnly, NewOptions{})
}

// NewWithOptions creates a PeerConnection with optional test/benchmark hooks.
func NewWithOptions(iceServers []webrtc.ICEServer, relayOnly bool, opts NewOptions) (*Peer, error) {
	config := webrtc.Configuration{ICEServers: iceServers}
	if relayOnly {
		config.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}

	var pacer *UDPPacer
	if !opts.DisablePacer && os.Getenv("SB_PACER") != "0" {
		pacer = NewUDPPacer(PacerConfig{HighRTTMaxMbps: float64(sctpEnvUint(os.Getenv, "SB_PACER_HIGH_RTT_MBPS"))})
	}

	pc, err := newPeerConnectionWithOptions(config, pacer, opts)
	if err != nil {
		return nil, fmt.Errorf("new peer connection: %w", err)
	}
	wtSrv := opts.WebTransportServer
	if wtSrv == nil {
		wtSrv = defaultWebTransportServer.Load()
	}
	if relayOnly || os.Getenv("SB_DIRECT_WT") == "0" {
		wtSrv = nil
	}

	p := &Peer{
		pc:         pc,
		endpoints:  make(map[multilane.Lane]*directEndpoint, len(requiredLanes)),
		iceServers: append([]webrtc.ICEServer(nil), iceServers...),
		relayOnly:  relayOnly,
		pacer:      pacer,
		opts:       opts,
		opened:     make(map[multilane.Lane]bool, len(requiredLanes)),
		wtServer:   wtSrv,
	}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		p.mu.Lock()
		handler := p.onICECandidate
		p.mu.Unlock()
		if handler != nil {
			handler(c.ToJSON())
		}
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			p.notifyClosed()
		}
	})
	return p, nil
}

// --- SCTP congestion-control tuning (opt-in, env-driven) ---
//
// pion initialises ssthresh to the peer's receiver window and grows the
// congestion window by one MTU per RTT during congestion avoidance. At a 100 ms
// RTT that is roughly 12 KB/s, so climbing to an 800 KB bandwidth-delay product
// takes ~66 seconds; any transfer shorter than that is ramp-limited rather than
// link-limited. SB_SCTP_CA_STEP raises the per-RTT step.
//
// Measured in agent/cmd/benchdirect: at a 64 Mbps / 100 ms / 800 KB-queue link
// the CA step alone lifted a 300 MB transfer from 27.5 to 37.2 Mbps and lifted the
// 8 MiB case from 8.4 to 20.8 Mbps. See docs/superpowers/spikes/.

var (
	defaultAPIOnce sync.Once
	defaultAPI     *webrtc.API
)

// apiForPeers returns a pion API carrying the configured SCTP tuning, or nil
// when nothing is configured — retained for tests verifying default API parity.
func apiForPeers() *webrtc.API {
	defaultAPIOnce.Do(func() {
		se := webrtc.SettingEngine{}
		applied := applySCTPTuning(&se, os.Getenv)
		if len(applied) == 0 {
			return
		}
		log.Printf("peer: enabling custom SCTP tuning: %v", applied)
		defaultAPI = webrtc.NewAPI(webrtc.WithSettingEngine(se))
	})
	return defaultAPI
}

// sctpEnvUint reads an unsigned integer setting via the supplied lookup, so that
// tests can pass a hermetic environment instead of depending on the process's.
func sctpEnvUint(getenv func(string) string, name string) uint32 {
	v := getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		log.Printf("peer: ignoring %s=%q: %v", name, v, err)
		return 0
	}
	return uint32(n)
}

// applySCTPTuning overlays pion's SCTP parameters from the given environment
// lookup and returns a human-readable list of what it applied. Production passes
// os.Getenv; tests pass a stub so they are independent of the ambient environment
// and of test execution order.
func applySCTPTuning(se *webrtc.SettingEngine, getenv func(string) string) []string {
	var applied []string
	if v := sctpEnvUint(getenv, "SB_SCTP_CA_STEP"); v > 0 {
		se.SetSCTPCwndCAStep(v)
		applied = append(applied, fmt.Sprintf("cwndCAStep=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MIN_CWND"); v > 0 {
		se.SetSCTPMinCwnd(v)
		applied = append(applied, fmt.Sprintf("minCwnd=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_FAST_RTX_WND"); v > 0 {
		se.SetSCTPFastRtxWnd(v)
		applied = append(applied, fmt.Sprintf("fastRtxWnd=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MAX_RX_BUF"); v > 0 {
		se.SetSCTPMaxReceiveBufferSize(v)
		applied = append(applied, fmt.Sprintf("maxRxBuf=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MAX_MSG"); v > 0 {
		se.SetSCTPMaxMessageSize(v)
		applied = append(applied, fmt.Sprintf("maxMsg=%d", v))
	}
	if raw := getenv("SB_SCTP_RTO_MAX_MS"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n > 0 {
			se.SetSCTPRTOMax(time.Duration(n) * time.Millisecond)
			applied = append(applied, fmt.Sprintf("rtoMax=%dms", n))
		} else {
			log.Printf("peer: ignoring SB_SCTP_RTO_MAX_MS=%q", raw)
		}
	}
	if raw := getenv("SB_SCTP_RTO_MIN_MS"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n > 0 {
			se.SetSCTPRTOMin(time.Duration(n) * time.Millisecond)
			applied = append(applied, fmt.Sprintf("rtoMin=%dms", n))
		} else if raw != "0" {
			log.Printf("peer: ignoring SB_SCTP_RTO_MIN_MS=%q", raw)
		}
	}
	return applied
}

// defaultSCTPRTOMin matches Chrome's own ~300-400ms SCTP RTO floor instead of
// pion/sctp's conservative 1s default, cutting isolated WAN RTO stalls by ~3x
// without risking spurious timeouts.
const defaultSCTPRTOMin = 350 * time.Millisecond

// newPeerConnectionWithOptions builds a PeerConnection with configured SCTP
// tuning, ICE interface filtering, and optional adaptive UDP pacing.
func newPeerConnectionWithOptions(config webrtc.Configuration, pacer *UDPPacer, opts NewOptions) (*webrtc.PeerConnection, error) {
	se := webrtc.SettingEngine{}
	if os.Getenv("SB_SCTP_RTO_MIN_MS") != "0" {
		se.SetSCTPRTOMin(defaultSCTPRTOMin)
	}
	applied := applySCTPTuning(&se, os.Getenv)
	if len(applied) > 0 {
		defaultAPIOnce.Do(func() {
			log.Printf("peer: enabling custom SCTP tuning: %v", applied)
		})
	}
	if opts.IncludeLoopback || os.Getenv("SB_ICE_INCLUDE_LOOPBACK") == "1" {
		se.SetIncludeLoopbackCandidate(true)
	} else {
		se.SetInterfaceFilter(shouldKeepICEInterface)
	}
	if pacer != nil {
		if pnet, err := NewPacedNet(pacer); err == nil {
			se.SetNet(pnet)
		}
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	return api.NewPeerConnection(config)
}

// CreateOffer creates all required lane channels before generating the offer.
func (p *Peer) CreateOffer() (string, error) {
	if len(p.endpoints) != 0 {
		return "", fmt.Errorf("create offer: data channels already created")
	}
	for _, required := range requiredLanes {
		dc, err := p.pc.CreateDataChannel(required.label, nil)
		if err != nil {
			_ = p.Close()
			return "", fmt.Errorf("create %s data channel: %w", required.label, err)
		}
		adapter := &pionDataChannel{dc: dc}
		endpoint := &directEndpoint{lane: required.lane, dc: adapter}
		p.endpoints[required.lane] = endpoint
		dc.OnOpen(func() { p.laneOpened(required.lane) })
		dc.OnClose(func() { p.laneClosed(required.lane) })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { endpoint.deliver(msg.Data) })
	}

	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return "", fmt.Errorf("create offer: %w", err)
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return "", fmt.Errorf("set local description: %w", err)
	}
	return offer.SDP, nil
}

// CreateOfferGathered creates all required lane channels and waits for ICE
// gathering to complete before returning the full local SDP (used by hermetic
// shaped-loopback benchmarks).
func (p *Peer) CreateOfferGathered() (string, error) {
	gatherDone := webrtc.GatheringCompletePromise(p.pc)
	if _, err := p.CreateOffer(); err != nil {
		return "", err
	}
	<-gatherDone
	return p.pc.LocalDescription().SDP, nil
}

func (p *Peer) laneOpened(lane multilane.Lane) {
	p.mu.Lock()
	if p.closed || !lane.Valid() || p.opened[lane] {
		p.mu.Unlock()
		return
	}
	p.opened[lane] = true
	if len(p.opened) != len(requiredLanes) || p.handshakeArmed {
		p.mu.Unlock()
		return
	}
	p.handshakeArmed = true
	p.mu.Unlock()

	multilane.InstallHandshakeResponder(p, func() {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		p.ready = true
		p.control().setOnMessage(p.onMessage)
		onOpen := p.onOpen
		p.openCallbackRunning = true
		p.mu.Unlock()
		if onOpen != nil {
			onOpen()
		}

		p.mu.Lock()
		p.openCallbackRunning = false
		closed := p.closed
		var callbacks []func()
		if p.closePending && !p.closeNotified {
			p.closeNotified = true
			callbacks = p.closeCallbacksLocked()
		}
		p.mu.Unlock()
		if len(callbacks) > 0 || closed {
			p.CloseAuxStripes()
			p.CloseWebTransport()
		}
		for _, callback := range callbacks {
			callback()
		}
		if !closed {
			p.control().flush()
		}
	})
}

func (p *Peer) laneClosed(multilane.Lane) {
	p.notifyClosed()
	_ = p.pc.Close()
}

func (p *Peer) notifyClosed() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.openCallbackRunning {
		p.closePending = true
		p.mu.Unlock()
		return
	}
	p.closeNotified = true
	callbacks := p.closeCallbacksLocked()
	p.mu.Unlock()
	p.CloseAuxStripes()
	p.CloseWebTransport()
	for _, callback := range callbacks {
		callback()
	}
}

func (p *Peer) closeCallbacksLocked() []func() {
	callbacks := make([]func(), 0, 1+len(p.closeListeners))
	if p.onClosed != nil {
		callbacks = append(callbacks, p.onClosed)
	}
	callbacks = append(callbacks, p.closeListeners...)
	return callbacks
}

// Endpoint returns a required lane, or nil for an unknown lane.
func (p *Peer) Endpoint(lane multilane.Lane) multilane.Endpoint {
	return p.endpoints[lane]
}

func (p *Peer) SetOnOpen(handler func()) {
	p.mu.Lock()
	p.onOpen = handler
	p.mu.Unlock()
}

func (p *Peer) SetOnClose(handler func()) {
	p.mu.Lock()
	p.onClosed = handler
	p.mu.Unlock()
}

func (p *Peer) AddOnClose(handler func()) {
	if handler == nil {
		return
	}
	p.mu.Lock()
	if p.closeNotified {
		p.mu.Unlock()
		handler()
		return
	}
	p.closeListeners = append(p.closeListeners, handler)
	p.mu.Unlock()
}

func (p *Peer) SetOnICECandidate(handler func(webrtc.ICECandidateInit)) {
	p.mu.Lock()
	p.onICECandidate = handler
	p.mu.Unlock()
}

// Compatibility shims keep existing transfer callers on control until routing
// moves to explicit endpoints.
func (p *Peer) SendBinary(data []byte) error { return p.control().SendBinary(data) }
func (p *Peer) SendText(text string) error   { return p.control().SendText(text) }
func (p *Peer) BufferedAmount() uint64       { return p.control().BufferedAmount() }
func (p *Peer) SetOnMessage(handler func([]byte)) {
	p.mu.Lock()
	p.onMessage = handler
	ready := p.ready
	if ready {
		p.control().setOnMessage(handler)
	}
	p.mu.Unlock()
	if ready && handler != nil {
		p.control().flush()
	}
}

func (p *Peer) control() *directEndpoint { return p.endpoints[multilane.LaneControl] }

// SetAnswer applies the browser's SDP answer as the remote description.
func (p *Peer) SetAnswer(sdp string) error {
	return p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
}

func (p *Peer) AddICECandidate(init webrtc.ICECandidateInit) error {
	return p.pc.AddICECandidate(init)
}

func (p *Peer) Close() error {
	p.CloseAuxStripes()
	p.CloseWebTransport()
	err := p.pc.Close()
	p.notifyClosed()
	return err
}

// LaneLabelsForTest reports the stable offer creation order.
func (p *Peer) LaneLabelsForTest() []string {
	labels := make([]string, 0, len(requiredLanes))
	for _, required := range requiredLanes {
		if _, ok := p.endpoints[required.lane]; ok {
			labels = append(labels, required.label)
		}
	}
	return labels
}

type dataChannel interface {
	SendText(string) error
	Send([]byte) error
	BufferedAmount() uint64
	OnMessage(func([]byte))
}

type pionDataChannel struct{ dc *webrtc.DataChannel }

func (d *pionDataChannel) SendText(value string) error { return d.dc.SendText(value) }
func (d *pionDataChannel) Send(value []byte) error     { return d.dc.Send(value) }
func (d *pionDataChannel) BufferedAmount() uint64      { return d.dc.BufferedAmount() }
func (d *pionDataChannel) OnMessage(handler func([]byte)) {
	d.dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if handler != nil {
			handler(msg.Data)
		}
	})
}

const maxPendingDirectMessages = 64

type directEndpoint struct {
	lane      multilane.Lane
	dc        dataChannel
	mu        sync.Mutex
	onMessage func([]byte)
	pending   [][]byte
	flushing  bool
}

func (e *directEndpoint) SendText(text string) error   { return e.dc.SendText(text) }
func (e *directEndpoint) SendBinary(data []byte) error { return e.dc.Send(data) }
func (e *directEndpoint) SendBinaryClass(class multilane.TrafficClass, data []byte) error {
	lane, err := multilane.LaneForClass(class)
	if err != nil {
		return err
	}
	if lane != e.lane {
		return fmt.Errorf("traffic class %d maps to lane %d, not endpoint lane %d", class, lane, e.lane)
	}
	return e.dc.Send(data)
}
func (e *directEndpoint) BufferedAmount() uint64 { return e.dc.BufferedAmount() }
func (e *directEndpoint) SetOnMessage(handler func([]byte)) {
	e.setOnMessage(handler)
	if handler != nil {
		e.flush()
	}
}
func (e *directEndpoint) setOnMessage(handler func([]byte)) {
	e.mu.Lock()
	e.onMessage = handler
	e.mu.Unlock()
}
func (e *directEndpoint) flush() {
	e.mu.Lock()
	if e.flushing {
		e.mu.Unlock()
		return
	}
	e.flushing = true
	for e.onMessage != nil && len(e.pending) > 0 {
		msg := e.pending[0]
		e.pending[0] = nil
		e.pending = e.pending[1:]
		handler := e.onMessage
		e.mu.Unlock()
		handler(msg)
		e.mu.Lock()
	}
	if len(e.pending) == 0 {
		e.pending = nil
	}
	e.flushing = false
	e.mu.Unlock()
}
func (e *directEndpoint) deliver(data []byte) {
	msg := append([]byte(nil), data...)
	e.mu.Lock()
	if e.onMessage == nil || e.flushing || len(e.pending) > 0 {
		if len(e.pending) < maxPendingDirectMessages {
			e.pending = append(e.pending, msg)
		}
		e.mu.Unlock()
		return
	}
	handler := e.onMessage
	e.mu.Unlock()
	handler(msg)
}
