package peer

import (
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"sharebridge/agent/internal/multilane"
)

// Peer carries the channels of one recipient over WebRTC: a primary connection
// for everything and extra connections that share the bulk.
type Peer struct {
	*multilane.Set
	pc         *webrtc.PeerConnection
	lanes      map[multilane.Channel]*lane // fixed; each gets its DataChannel with the offer
	bulk       *bulkSender
	iceServers []webrtc.ICEServer
	relayOnly  bool
	pacer      *UDPPacer
	opts       NewOptions

	mu             sync.Mutex
	onICECandidate func(init webrtc.ICECandidateInit)
	closed         bool
	stripes        map[int]*auxStripe
	rtt            time.Duration
	pingID         int
	pingAt         time.Time
}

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

	pc, err := newPeerConnectionWithOptions(config, pacer, opts, 0)
	if err != nil {
		return nil, fmt.Errorf("new peer connection: %w", err)
	}

	p := &Peer{
		pc:         pc,
		lanes:      make(map[multilane.Channel]*lane, len(lanes)),
		iceServers: append([]webrtc.ICEServer(nil), iceServers...),
		relayOnly:  relayOnly,
		pacer:      pacer,
		opts:       opts,
		stripes:    make(map[int]*auxStripe),
	}
	for _, channel := range lanes {
		p.lanes[channel] = &lane{opened: make(chan struct{}), low: make(chan struct{}, 1)}
	}
	p.Set = multilane.NewSet(directLink{p})
	p.bulk = newBulkSender(p.Context(), pacer)
	p.SetOnInternal(p.handleInternal)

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
			_ = p.Close()
		}
	})
	return p, nil
}

// SetOnReady registers what runs once both sides agreed on the protocol.
func (p *Peer) SetOnReady(handler func()) {
	p.Set.SetOnReady(func() {
		p.ping(1) // before the application fills the control channel
		handler()
	})
}

// CreateOffer creates the channels and generates the offer.
func (p *Peer) CreateOffer() (string, error) {
	if p.lanes[multilane.Control].dc != nil {
		return "", fmt.Errorf("create offer: data channels already created")
	}
	for _, channel := range lanes {
		dc, err := p.pc.CreateDataChannel(channel.String(), nil)
		if err != nil {
			_ = p.Close()
			return "", fmt.Errorf("create %s data channel: %w", channel, err)
		}
		ln := p.lanes[channel]
		ln.dc = dc
		dc.OnOpen(func() {
			close(ln.opened)
			if channel == multilane.Bulk {
				p.bulk.run(0, dc, p.Context().Done())
				if p.Context().Err() == nil {
					_ = p.Close() // without the primary nothing may be left to carry bulk
				}
			}
		})
		dc.OnClose(func() { _ = p.Close() })
		if channel == multilane.Bulk {
			dc.OnMessage(func(msg webrtc.DataChannelMessage) { p.receiveAck(msg.Data) })
			continue
		}
		dc.SetBufferedAmountLowThreshold(laneBuffers[channel] / 2)
		dc.OnBufferedAmountLow(func() { notify(ln.low) })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { p.Receive(append([]byte(nil), msg.Data...)) })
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

// CreateOfferGathered waits for ICE gathering to complete before returning the
// full local SDP (used by hermetic shaped-loopback benchmarks).
func (p *Peer) CreateOfferGathered() (string, error) {
	gatherDone := webrtc.GatheringCompletePromise(p.pc)
	if _, err := p.CreateOffer(); err != nil {
		return "", err
	}
	<-gatherDone
	return p.pc.LocalDescription().SDP, nil
}

func (p *Peer) receiveAck(data []byte) {
	if err := p.bulk.acknowledge(data); err != nil && p.Context().Err() == nil {
		log.Printf("peer: closing connection: %v", err)
		_ = p.Close()
	}
}

func (p *Peer) SetOnICECandidate(handler func(webrtc.ICECandidateInit)) {
	p.mu.Lock()
	p.onICECandidate = handler
	p.mu.Unlock()
}

// SetAnswer applies the browser's SDP answer as the remote description.
func (p *Peer) SetAnswer(sdp string) error {
	return p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
}

func (p *Peer) AddICECandidate(init webrtc.ICECandidateInit) error {
	return p.pc.AddICECandidate(init)
}

// closeConnections does not wait: pion may call it from a callback of its own.
func (p *Peer) closeConnections() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	stripes := p.stripes
	p.stripes = nil
	p.mu.Unlock()
	p.pacer.Deactivate()
	for _, st := range stripes {
		go st.close()
	}
	go func() { _ = p.pc.Close() }()
}
