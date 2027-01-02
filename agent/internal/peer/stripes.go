package peer

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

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
}

const (
	maxPendingStripeICE      = 64
	maxPendingStripeICEBytes = 64 * 1024
)

// auxStripe is an extra connection that only carries bulk. Losing it costs speed.
type auxStripe struct {
	pc   *webrtc.PeerConnection
	dc   *webrtc.DataChannel
	gone chan struct{}
	once sync.Once

	mu              sync.Mutex
	pendingICE      []webrtc.ICECandidateInit
	pendingICEBytes int
	remoteSet       bool
}

func (s *auxStripe) close() {
	s.once.Do(func() {
		close(s.gone)
		_ = s.pc.Close()
	})
}

func (s *auxStripe) isClosed() bool {
	select {
	case <-s.gone:
		return true
	default:
		return false
	}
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

// openStripe offers one extra connection to the page.
func (p *Peer) openStripe(stripeID int, rtt time.Duration) {
	config := webrtc.Configuration{ICEServers: p.iceServers}
	pc, err := newPeerConnectionWithOptions(config, p.pacer, p.opts, adaptiveCAStep(rtt, os.Getenv))
	if err != nil {
		log.Printf("peer: stripe %d connection: %v", stripeID, err)
		return
	}
	dc, err := pc.CreateDataChannel(fmt.Sprintf("bulk-stripe-%d", stripeID), nil)
	if err != nil {
		_ = pc.Close()
		log.Printf("peer: stripe %d data channel: %v", stripeID, err)
		return
	}
	st := &auxStripe{pc: pc, dc: dc, gone: make(chan struct{})}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = pc.Close()
		return
	}
	p.stripes[stripeID] = st
	p.mu.Unlock()

	dc.OnOpen(func() { p.bulk.run(stripeID, dc, st.gone) })
	dc.OnClose(st.close)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) { p.receiveAck(msg.Data) })
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			st.close()
		}
	})
	if err := p.offerStripe(stripeID, st); err != nil {
		log.Printf("peer: stripe %d offer: %v", stripeID, err)
		st.close()
	}
}

func (p *Peer) offerStripe(stripeID int, st *auxStripe) error {
	gathered := webrtc.GatheringCompletePromise(st.pc)
	// Candidates may come before the offer is sent, and must follow it.
	offered := make(chan struct{})
	if p.opts.OnAuxOffer == nil {
		candidates := make(chan webrtc.ICECandidateInit, maxPendingStripeICE)
		st.pc.OnICECandidate(func(c *webrtc.ICECandidate) {
			if c != nil {
				select {
				case candidates <- c.ToJSON():
				default:
				}
			}
		})
		go func() {
			select {
			case <-offered:
			case <-st.gone:
				return
			}
			for {
				select {
				case candidate := <-candidates:
					_ = p.SendInternal(map[string]any{"type": "stripe_ice", "stripe_id": stripeID, "candidate": candidate})
				case <-st.gone:
					return
				}
			}
		}()
	}
	offer, err := st.pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	if err := st.pc.SetLocalDescription(offer); err != nil {
		return err
	}
	sdp := offer.SDP
	if p.opts.OnAuxOffer != nil {
		<-gathered
		if sdp, err = p.opts.OnAuxOffer(stripeID, st.pc.LocalDescription().SDP); err != nil {
			return err
		}
	}
	err = p.SendInternal(map[string]any{"type": "stripe_offer", "stripe_id": stripeID, "sdp": sdp})
	close(offered)
	return err
}

func (p *Peer) handleStripeAnswer(stripeID int, sdp string) error {
	p.mu.Lock()
	st := p.stripes[stripeID]
	p.mu.Unlock()
	if st == nil || st.isClosed() {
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
	st.pendingICEBytes = 0
	st.mu.Unlock()
	for _, init := range pending {
		_ = st.pc.AddICECandidate(init)
	}
	return nil
}

func (p *Peer) handleStripeICE(stripeID int, candidateJSON []byte) error {
	p.mu.Lock()
	st := p.stripes[stripeID]
	p.mu.Unlock()
	if st == nil || st.isClosed() {
		return nil
	}
	var init webrtc.ICECandidateInit
	if err := json.Unmarshal(candidateJSON, &init); err != nil {
		return err
	}
	st.mu.Lock()
	if !st.remoteSet {
		if len(st.pendingICE) >= maxPendingStripeICE || st.pendingICEBytes+len(candidateJSON) > maxPendingStripeICEBytes {
			st.mu.Unlock()
			return fmt.Errorf("aux stripe %d pending ICE queue full", stripeID)
		}
		st.pendingICE = append(st.pendingICE, init)
		st.pendingICEBytes += len(candidateJSON)
		st.mu.Unlock()
		return nil
	}
	st.mu.Unlock()
	return st.pc.AddICECandidate(init)
}
