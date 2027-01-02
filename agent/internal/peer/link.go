package peer

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/pion/webrtc/v4"
	"sharebridge/agent/internal/multilane"
)

const (
	maxStripes        = 5
	lowRTTMaxStripes  = 4 // below highRTTThreshold
	pingCount         = 3
	laneBufferMaxPoll = 50 * time.Millisecond
)

// laneBuffers is how much each DataChannel holds before a Send waits. The
// connection sends in the order of arrival, so a deep buffer delays control.
var laneBuffers = map[multilane.Channel]uint64{
	multilane.Control: 1 << 20, multilane.Media: 2 << 20, multilane.Thumbs: 512 << 10,
}

// lanes are the DataChannels of the primary connection in the order the page
// expects them. Internal messages share the control DataChannel.
var lanes = []multilane.Channel{multilane.Control, multilane.Media, multilane.Thumbs, multilane.Bulk}

type lane struct {
	dc     *webrtc.DataChannel
	opened chan struct{}
	low    chan struct{}
}

// directLink carries the channels over WebRTC.
type directLink struct{ peer *Peer }

func (l directLink) Close() { l.peer.closeConnections() }

func (l directLink) WriteFrame(ctx context.Context, channel multilane.Channel, buf []byte) error {
	if channel == multilane.Bulk {
		return l.peer.bulk.write(ctx, buf)
	}
	internal := channel == multilane.Internal
	if internal {
		channel = multilane.Control
	}
	ln := l.peer.lanes[channel]
	if ln == nil {
		return multilane.ErrClosed
	}
	select {
	case <-ln.opened:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !internal {
		for ln.dc.BufferedAmount() > laneBuffers[channel] {
			timer := time.NewTimer(laneBufferMaxPoll)
			select {
			case <-ln.low:
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
			timer.Stop()
		}
	}
	return ln.dc.Send(buf[multilane.Headroom:])
}

// handleInternal serves the messages only direct connections have.
func (p *Peer) handleInternal(kind string, message []byte) {
	var msg struct {
		ID        int             `json:"id"`
		StripeID  int             `json:"stripe_id"`
		SDP       string          `json:"sdp"`
		Candidate json.RawMessage `json:"candidate"`
	}
	if err := json.Unmarshal(message, &msg); err != nil {
		log.Printf("peer: malformed %s message: %v", kind, err)
		return
	}
	switch kind {
	case "pong":
		p.handlePong(msg.ID)
	case "stripe_answer":
		if err := p.handleStripeAnswer(msg.StripeID, msg.SDP); err != nil {
			log.Printf("peer: stripe %d answer: %v", msg.StripeID, err)
		}
	case "stripe_ice":
		if err := p.handleStripeICE(msg.StripeID, msg.Candidate); err != nil {
			log.Printf("peer: stripe %d ICE: %v", msg.StripeID, err)
		}
	}
}

func (p *Peer) ping(id int) {
	p.mu.Lock()
	p.pingID, p.pingAt = id, time.Now()
	p.mu.Unlock()
	_ = p.SendInternal(map[string]any{"type": "ping", "id": id})
}

// handlePong measures the round trip. A busy page answers late, so the shortest
// of a few counts, but the extra stripes need not wait for that.
func (p *Peer) handlePong(id int) {
	p.mu.Lock()
	if id != p.pingID || p.pingAt.IsZero() {
		p.mu.Unlock()
		return
	}
	rtt := max(time.Since(p.pingAt), time.Millisecond)
	p.pingAt = time.Time{}
	first := p.rtt == 0
	shorter := first || rtt < p.rtt
	if shorter {
		p.rtt = rtt
	}
	p.mu.Unlock()
	if shorter {
		p.bulk.setRTT(rtt)
	}
	if first && !p.relayOnly {
		total := maxStripes
		if rtt < highRTTThreshold {
			total = lowRTTMaxStripes
		}
		for stripeID := 1; stripeID < total; stripeID++ {
			go p.openStripe(stripeID, rtt)
		}
	}
	if id < pingCount {
		go p.ping(id + 1)
	}
}
