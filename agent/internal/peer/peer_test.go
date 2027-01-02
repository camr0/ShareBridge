package peer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/multilane/pagetest"
)

// browser plays the page over WebRTC: it puts striped bulk back in order and
// acknowledges it, as directLink.js does.
type browser struct {
	t       testing.TB
	page    *pagetest.Page
	peer    *Peer
	primary *webrtc.PeerConnection

	mu      sync.Mutex
	stripes map[string]*webrtc.PeerConnection
	dcs     map[string]*webrtc.DataChannel // that carry bulk
	frozen  map[string]bool                // receive nothing from now on
	waiting map[uint64][]byte
	next    uint64
	unique  uint64
	acks    int
}

func newConnection(t testing.TB) *webrtc.PeerConnection {
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}

func answer(pc *webrtc.PeerConnection, sdp string) (string, error) {
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	reply, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	if err := pc.SetLocalDescription(reply); err != nil {
		return "", err
	}
	<-gathered
	return pc.LocalDescription().SDP, nil
}

func dial(t testing.TB) *browser {
	p, err := NewWithOptions(nil, false, NewOptions{
		IncludeLoopback: true,
		OnAuxOffer:      func(_ int, sdp string) (string, error) { return sdp, nil }, // sent with its candidates
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	b := &browser{
		t: t, page: pagetest.New(t), peer: p, primary: newConnection(t),
		stripes: map[string]*webrtc.PeerConnection{}, dcs: map[string]*webrtc.DataChannel{},
		frozen: map[string]bool{}, waiting: map[uint64][]byte{},
	}
	p.SetOnReady(func() {})

	var opened sync.WaitGroup
	opened.Add(len(lanes))
	b.primary.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() == "control" {
			b.page.Send = func(frame []byte) { _ = dc.Send(frame) }
			dc.OnClose(b.page.Close)
		}
		if dc.Label() == "bulk" {
			b.carryBulk(dc, opened.Done)
			return
		}
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { b.receive(msg.Data) })
		dc.OnOpen(opened.Done)
	})
	offer, err := p.CreateOfferGathered()
	require.NoError(t, err)
	reply, err := answer(b.primary, offer)
	require.NoError(t, err)
	require.NoError(t, p.SetAnswer(reply))
	opened.Wait()
	b.page.Hello()
	return b
}

// receive serves pings and stripe offers and hands the page everything else.
func (b *browser) receive(frame []byte) {
	frame = bytes.Clone(frame)
	var msg struct {
		Type     string `json:"type"`
		ID       int    `json:"id"`
		StripeID int    `json:"stripe_id"`
		SDP      string `json:"sdp"`
	}
	if frame[0] == byte(multilane.Internal)|byte(multilane.Text) {
		_ = json.Unmarshal(frame[1:], &msg)
	}
	switch msg.Type {
	case "ping":
		b.page.Internal(map[string]any{"type": "pong", "id": msg.ID})
	case "stripe_offer":
		go func() {
			pc := newConnection(b.t)
			pc.OnDataChannel(func(dc *webrtc.DataChannel) {
				b.mu.Lock()
				b.stripes[dc.Label()] = pc
				b.mu.Unlock()
				b.carryBulk(dc, func() {})
			})
			if sdp, err := answer(pc, msg.SDP); err == nil {
				b.page.Internal(map[string]any{"type": "stripe_answer", "stripe_id": msg.StripeID, "sdp": sdp})
			}
		}()
	default:
		b.page.Receive(frame)
	}
}

func (b *browser) carryBulk(dc *webrtc.DataChannel, opened func()) {
	dc.OnOpen(func() {
		b.mu.Lock()
		b.dcs[dc.Label()] = dc
		b.mu.Unlock()
		opened()
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		b.mu.Lock()
		if b.frozen[dc.Label()] {
			b.mu.Unlock()
			<-b.t.Context().Done() // its receive window fills up, and then the sender's buffer
			return
		}
		defer b.mu.Unlock()
		sequence := binary.BigEndian.Uint64(msg.Data)
		if _, have := b.waiting[sequence]; !have && sequence >= b.next {
			b.waiting[sequence] = bytes.Clone(msg.Data[sequenceBytes:])
			b.unique += uint64(len(msg.Data) - sequenceBytes)
		}
		for frame, ok := b.waiting[b.next]; ok; frame, ok = b.waiting[b.next] {
			delete(b.waiting, b.next)
			b.next++
			b.page.Receive(frame)
		}
		ack := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, b.next), b.unique)
		// A different stripe each time. An acknowledgement sent over a dead one is lost.
		var open []*webrtc.DataChannel
		for label, other := range b.dcs {
			if !b.frozen[label] && other.ReadyState() == webrtc.DataChannelStateOpen {
				open = append(open, other)
			}
		}
		if len(open) > 0 {
			b.acks++
			_ = open[b.acks%len(open)].Send(ack)
		}
	})
}

func (b *browser) openStripes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var labels []string
	for label := range b.stripes {
		if b.dcs[label] != nil {
			labels = append(labels, label)
		}
	}
	return labels
}

func TestContractOverWebRTC(t *testing.T) {
	pagetest.Contract(t, func(t testing.TB) (*pagetest.Page, *multilane.Set) {
		b := dial(t)
		return b.page, b.peer.Set
	})
}

// Bulk must survive whatever happens to the extra connections.
func TestBulkSurvivesLostStripes(t *testing.T) {
	for name, lose := range map[string]func(b *browser, label string){
		"closed": func(b *browser, label string) { go b.stripes[label].Close() },
		"frozen": func(b *browser, label string) { b.frozen[label] = true },
	} {
		for _, rtt := range []time.Duration{time.Millisecond, 70 * time.Millisecond} {
			t.Run(name+" "+rtt.String(), func(t *testing.T) {
				b := dial(t)
				require.Eventually(t, func() bool { return len(b.openStripes()) >= lowRTTMaxStripes-1 }, 10*time.Second, 10*time.Millisecond)
				b.peer.bulk.setRTT(rtt) // the long path leaves new bulk to the extra stripes
				const messages = 40
				go func() {
					for i := range messages {
						_ = b.peer.Send(context.Background(), multilane.Bulk, multilane.Bytes, bytes.Repeat([]byte{byte(i)}, multilane.MaxMessage/2))
					}
				}()
				for i := range messages {
					got := b.page.Next(multilane.Bulk).Data
					require.Equal(t, len(got), bytes.Count(got, []byte{byte(i)}))
					if i%10 == 5 { // one after the other until only the primary is left
						if labels := b.openStripes(); len(labels) > 0 {
							b.mu.Lock()
							lose(b, labels[0])
							delete(b.stripes, labels[0])
							b.mu.Unlock()
						}
					}
				}
				// The sender learns in the end that everything arrived.
				require.Eventually(t, b.peer.bulk.idle, 10*time.Second, 10*time.Millisecond)
			})
		}
	}
}

func TestLosingThePrimaryClosesTheSet(t *testing.T) {
	b := dial(t)
	require.NoError(t, b.primary.Close())
	select {
	case <-b.peer.Context().Done():
	case <-time.After(20 * time.Second):
		t.Fatal("still open")
	}
}

func TestBadAcknowledgementIsRefused(t *testing.T) {
	sender := newBulkSender(t.Context(), nil)
	ack := func(next, received uint64) []byte {
		return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, next), received)
	}
	require.NoError(t, sender.acknowledge(ack(0, 0)))
	require.Error(t, sender.acknowledge(ack(1, 0)))
	require.Error(t, sender.acknowledge(ack(0, 1)))
	require.Error(t, sender.acknowledge([]byte("short")))
}

// A share can be paused while its next recipient is still connecting.
func TestClosingWhileTheOfferIsMade(t *testing.T) {
	p, err := New(nil, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	go p.CloseWithMessage("share has been paused")
	_, _ = p.CreateOffer()
	<-p.Context().Done()
	// The reason finds no page, and then the connection has to close anyway.
	require.Eventually(t, func() bool { return p.pc.ConnectionState() == webrtc.PeerConnectionStateClosed }, 10*time.Second, 10*time.Millisecond)
}
