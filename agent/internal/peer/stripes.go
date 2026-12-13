package peer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"sharebridge/agent/internal/directwt"
	"sharebridge/agent/internal/multilane"
)

var defaultWebTransportServer atomic.Pointer[directwt.Server]

// SetDefaultWebTransportServer configures the process-wide direct WebTransport
// server used automatically by Peer instances created via peer.New when
// !relayOnly and SB_DIRECT_WT != "0".
func SetDefaultWebTransportServer(srv *directwt.Server) {
	defaultWebTransportServer.Store(srv)
}

// ClearDefaultWebTransportServer clears the default server if it still matches srv.
func ClearDefaultWebTransportServer(srv *directwt.Server) {
	defaultWebTransportServer.CompareAndSwap(srv, nil)
}

// NewOptions allows tests and benchmarks to customize Peer creation (such as
// including loopback candidates or rewriting SDP for a loopback network shim)
// without affecting production Peer.New defaults.
type NewOptions struct {
	IncludeLoopback bool
	// DisablePacer turns off the adaptive UDP pacer for A/B benchmarks.
	DisablePacer bool
	// OnAuxOffer optionally rewrites an auxiliary stripe's SDP offer after ICE
	// gathering completes (used by hermetic shaped-loopback E2E tests).
	OnAuxOffer func(stripeID int, sdp string) (string, error)
	// OnAuxAnswer optionally rewrites an auxiliary stripe's SDP answer before
	// SetRemoteDescription (used by hermetic shaped-loopback E2E tests).
	OnAuxAnswer func(stripeID int, sdp string) (string, error)
	// WebTransportServer optionally overrides the process-wide default
	// direct WebTransport server for this peer.
	WebTransportServer *directwt.Server
}

type auxStripe struct {
	id         int
	pc         *webrtc.PeerConnection
	dc         *webrtc.DataChannel
	open       atomic.Bool
	closed     atomic.Bool
	mu         sync.Mutex
	onMessage  func([]byte)
	onClose    func()
	pendingICE []webrtc.ICECandidateInit
	remoteSet  bool
}

func (s *auxStripe) StripeID() int { return s.id }
func (s *auxStripe) SendBinary(data []byte) error {
	return s.dc.Send(data)
}
func (s *auxStripe) BufferedAmount() uint64 {
	return s.dc.BufferedAmount()
}
func (s *auxStripe) SetBufferedAmountLowThreshold(threshold uint64) {
	s.dc.SetBufferedAmountLowThreshold(threshold)
}
func (s *auxStripe) OnBufferedAmountLow(fn func()) {
	s.dc.OnBufferedAmountLow(fn)
}
func (s *auxStripe) SetOnMessage(fn func([]byte)) {
	s.mu.Lock()
	s.onMessage = fn
	s.mu.Unlock()
}
func (s *auxStripe) IsOpen() bool {
	return s.open.Load() && !s.closed.Load()
}
func (s *auxStripe) deliver(data []byte) {
	s.mu.Lock()
	fn := s.onMessage
	s.mu.Unlock()
	if fn != nil {
		fn(append([]byte(nil), data...))
	}
}
func (s *auxStripe) close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.open.Store(false)
	_ = s.pc.Close()
	s.mu.Lock()
	fn := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

type primaryBulkStripe struct {
	ep   *directEndpoint
	peer *Peer
}

func (s *primaryBulkStripe) StripeID() int             { return 0 }
func (s *primaryBulkStripe) SendBinary(b []byte) error { return s.ep.SendBinary(b) }
func (s *primaryBulkStripe) BufferedAmount() uint64    { return s.ep.BufferedAmount() }
func (s *primaryBulkStripe) SetBufferedAmountLowThreshold(threshold uint64) {
	if pdc, ok := s.ep.dc.(*pionDataChannel); ok {
		pdc.dc.SetBufferedAmountLowThreshold(threshold)
	}
}
func (s *primaryBulkStripe) OnBufferedAmountLow(fn func()) {
	if pdc, ok := s.ep.dc.(*pionDataChannel); ok {
		pdc.dc.OnBufferedAmountLow(fn)
	}
}
func (s *primaryBulkStripe) SetOnMessage(fn func([]byte)) {
	s.ep.SetOnMessage(fn)
}
func (s *primaryBulkStripe) IsOpen() bool {
	s.peer.mu.Lock()
	ok := !s.peer.closed && s.peer.ready
	s.peer.mu.Unlock()
	return ok
}

// adaptiveCAStep picks a safe RTT-gated SCTP congestion-avoidance step when
// SB_SCTP_CA_STEP is not explicitly overridden by the operator.
func adaptiveCAStep(rtt time.Duration, getenv func(string) string) uint32 {
	if v := sctpEnvUint(getenv, "SB_SCTP_CA_STEP"); v > 0 {
		return v
	}
	switch {
	case rtt >= 30*time.Millisecond:
		return 32768
	case rtt >= 10*time.Millisecond:
		return 4096
	default:
		return 0
	}
}

func (p *Peer) PrimaryBulkStripe() multilane.BulkStripe {
	ep := p.endpoints[multilane.LaneBulk]
	if ep == nil {
		return nil
	}
	return &primaryBulkStripe{ep: ep, peer: p}
}

func (p *Peer) ActivatePacer(rtt time.Duration) {
	if p.pacer != nil {
		p.pacer.Activate(rtt)
	}
}

func (p *Peer) OnPacerAck(uniqueBytes int64, now time.Time) {
	if p.pacer != nil {
		p.pacer.OnAck(uniqueBytes, now)
	}
}

func (p *Peer) DeactivatePacer() {
	if p.pacer != nil {
		p.pacer.Deactivate()
	}
}

func (p *Peer) OpenAuxStripes(
	count int,
	rtt time.Duration,
	onOffer func(stripeID int, sdp string),
	onICE func(stripeID int, candidateJSON []byte),
	onStripeOpen func(multilane.BulkStripe),
	onStripeClose func(stripeID int),
) {
	if count <= 0 || p.relayOnly {
		return
	}
	p.mu.Lock()
	if p.closed || p.auxOpened {
		p.mu.Unlock()
		return
	}
	p.auxOpened = true
	if p.auxStripes == nil {
		p.auxStripes = make(map[int]*auxStripe, count)
	}
	p.mu.Unlock()

	for i := 1; i <= count; i++ {
		stripeID := i
		go p.createAuxStripe(stripeID, rtt, onOffer, onICE, onStripeOpen, onStripeClose)
	}
}

func (p *Peer) createAuxStripe(
	stripeID int,
	rtt time.Duration,
	onOffer func(stripeID int, sdp string),
	onICE func(stripeID int, candidateJSON []byte),
	onStripeOpen func(multilane.BulkStripe),
	onStripeClose func(stripeID int),
) {
	se := webrtc.SettingEngine{}
	if os.Getenv("SB_SCTP_RTO_MIN_MS") != "0" {
		se.SetSCTPRTOMin(defaultSCTPRTOMin)
	}
	applySCTPTuning(&se, os.Getenv)
	if ca := adaptiveCAStep(rtt, os.Getenv); ca > 0 {
		se.SetSCTPCwndCAStep(ca)
	}
	if p.opts.IncludeLoopback || os.Getenv("SB_ICE_INCLUDE_LOOPBACK") == "1" {
		se.SetIncludeLoopbackCandidate(true)
	} else {
		se.SetInterfaceFilter(shouldKeepICEInterface)
	}
	if p.pacer != nil {
		if pnet, err := NewPacedNet(p.pacer); err == nil {
			se.SetNet(pnet)
		}
	}

	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: p.iceServers})
	if err != nil {
		log.Printf("peer: aux stripe %d new pc: %v", stripeID, err)
		return
	}

	dc, err := pc.CreateDataChannel(fmt.Sprintf("bulk-stripe-%d", stripeID), nil)
	if err != nil {
		_ = pc.Close()
		log.Printf("peer: aux stripe %d create dc: %v", stripeID, err)
		return
	}

	var st *auxStripe
	st = &auxStripe{
		id: stripeID,
		pc: pc,
		dc: dc,
		onClose: func() {
			p.mu.Lock()
			if p.auxStripes[stripeID] == st {
				delete(p.auxStripes, stripeID)
			}
			p.mu.Unlock()
			if onStripeClose != nil {
				onStripeClose(stripeID)
			}
		},
	}

	p.mu.Lock()
	if p.closed || p.auxStripes == nil {
		p.mu.Unlock()
		_ = pc.Close()
		return
	}
	p.auxStripes[stripeID] = st
	p.mu.Unlock()

	dc.OnOpen(func() {
		if st.closed.Load() {
			return
		}
		st.open.Store(true)
		if onStripeOpen != nil {
			onStripeOpen(st)
		}
	})
	dc.OnClose(func() { st.close() })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) { st.deliver(msg.Data) })
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			st.close()
		}
	})

	// SetLocalDescription can trigger candidates before the offer has
	// reached the ordered control channel. Hold them until onOffer returns.
	var iceMu sync.Mutex
	var earlyICE [][]byte
	offered := false
	if p.opts.OnAuxOffer == nil {
		pc.OnICECandidate(func(c *webrtc.ICECandidate) {
			if c == nil || st.closed.Load() || onICE == nil {
				return
			}
			if raw, err := json.Marshal(c.ToJSON()); err == nil {
				iceMu.Lock()
				if !offered {
					earlyICE = append(earlyICE, raw)
					iceMu.Unlock()
					return
				}
				iceMu.Unlock()
				onICE(stripeID, raw)
			}
		})
	}

	var gatherDone <-chan struct{}
	if p.opts.OnAuxOffer != nil {
		gatherDone = webrtc.GatheringCompletePromise(pc)
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		st.close()
		return
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		st.close()
		return
	}
	sdp := offer.SDP
	if p.opts.OnAuxOffer != nil {
		<-gatherDone
		sdp = pc.LocalDescription().SDP
		rewritten, err := p.opts.OnAuxOffer(stripeID, sdp)
		if err != nil {
			log.Printf("peer: aux stripe %d rewrite offer: %v", stripeID, err)
			st.close()
			return
		}
		sdp = rewritten
	}
	if !st.closed.Load() && onOffer != nil {
		onOffer(stripeID, sdp)
		iceMu.Lock()
		offered = true
		pending := earlyICE
		earlyICE = nil
		iceMu.Unlock()
		for _, raw := range pending {
			if !st.closed.Load() {
				onICE(stripeID, raw)
			}
		}
	}
}

func (p *Peer) HandleStripeAnswer(stripeID int, sdp string) error {
	p.mu.Lock()
	st := p.auxStripes[stripeID]
	p.mu.Unlock()
	if st == nil || st.closed.Load() {
		return nil
	}
	if p.opts.OnAuxAnswer != nil {
		rewritten, err := p.opts.OnAuxAnswer(stripeID, sdp)
		if err != nil {
			st.close()
			return err
		}
		sdp = rewritten
	}
	if err := st.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		st.close()
		return err
	}
	st.mu.Lock()
	st.remoteSet = true
	pending := st.pendingICE
	st.pendingICE = nil
	st.mu.Unlock()
	for _, init := range pending {
		_ = st.pc.AddICECandidate(init)
	}
	return nil
}

func (p *Peer) HandleStripeICE(stripeID int, candidateJSON []byte) error {
	p.mu.Lock()
	st := p.auxStripes[stripeID]
	p.mu.Unlock()
	if st == nil || st.closed.Load() {
		return nil
	}
	var init webrtc.ICECandidateInit
	if err := json.Unmarshal(candidateJSON, &init); err != nil {
		return err
	}
	st.mu.Lock()
	if !st.remoteSet {
		st.pendingICE = append(st.pendingICE, init)
		st.mu.Unlock()
		return nil
	}
	st.mu.Unlock()
	return st.pc.AddICECandidate(init)
}

func (p *Peer) CloseAuxStripes() {
	p.mu.Lock()
	stripes := make([]*auxStripe, 0, len(p.auxStripes))
	for _, st := range p.auxStripes {
		stripes = append(stripes, st)
	}
	p.auxStripes = nil
	p.mu.Unlock()
	for _, st := range stripes {
		st.close()
	}
}

// RegisterWebTransport registers a single-use token on the direct WebTransport
// server for this peer and returns the offer advertised in direct_caps_ack.
func (p *Peer) RegisterWebTransport(onReady func()) *multilane.DirectWebTransportOffer {
	if p.wtServer == nil || p.relayOnly {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	prevUnreg := p.wtUnregister
	p.wtUnregister = nil
	p.mu.Unlock()
	if prevUnreg != nil {
		prevUnreg()
	}

	info, unreg := p.wtServer.Register(func(sess *directwt.Session) {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = sess.Close()
			return
		}
		old := p.wtSession
		p.wtSession = sess
		p.wtUnregister = nil
		p.mu.Unlock()
		if old != nil && old != sess {
			_ = old.Close()
		}
		if onReady != nil {
			onReady()
		}
	})

	if len(info.URLs) == 0 || info.Token == "" {
		unreg()
		return nil
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		unreg()
		return nil
	}
	if p.wtSession == nil {
		p.wtUnregister = unreg
	}
	p.mu.Unlock()

	return &multilane.DirectWebTransportOffer{
		URLs:       append([]string(nil), info.URLs...),
		CertSHA256: info.CertSHA256,
		Token:      info.Token,
	}
}

// HasWebTransport reports whether an authenticated direct WebTransport session
// is currently open for this peer.
func (p *Peer) HasWebTransport() bool {
	p.mu.Lock()
	sess := p.wtSession
	closed := p.closed
	p.mu.Unlock()
	return !closed && sess != nil && sess.IsOpen()
}

// OpenWebTransportBulkStream opens a server-initiated WebTransport bulk stream
// with ShareBridge's 10-byte bulk stream header for operationID.
func (p *Peer) OpenWebTransportBulkStream(ctx context.Context, operationID uint64) (io.WriteCloser, error) {
	p.mu.Lock()
	sess := p.wtSession
	closed := p.closed
	p.mu.Unlock()
	if closed || sess == nil || !sess.IsOpen() {
		return nil, fmt.Errorf("webtransport session not available")
	}
	return sess.OpenBulkStream(ctx, operationID)
}

// CloseWebTransport cancels any pending token registration and closes any
// active direct WebTransport session for this peer.
func (p *Peer) CloseWebTransport() {
	p.mu.Lock()
	unreg := p.wtUnregister
	p.wtUnregister = nil
	sess := p.wtSession
	p.wtSession = nil
	p.mu.Unlock()
	if unreg != nil {
		unreg()
	}
	if sess != nil {
		_ = sess.Close()
	}
}
