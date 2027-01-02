// Package pagetest plays the web page's side of the channels in Go tests.
package pagetest

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
)

const patience = 10 * time.Second

// Filling the real bulk window takes long over WebRTC with the race detector.
func init() { multilane.Windows[multilane.Bulk] = 4 << 20 }

// Message is one whole message from the agent.
type Message struct {
	Kind multilane.Kind
	Data []byte
}

// Fields decodes a text message.
func (m Message) Fields() map[string]any {
	var fields map[string]any
	_ = json.Unmarshal(m.Data, &fields)
	return fields
}

// Page collects messages per channel. It consumes each at once unless held.
type Page struct {
	t testing.TB
	// Send takes one frame to the agent.
	Send func(frame []byte)
	// Closed is closed when the agent ends the connection.
	Closed chan struct{}

	once sync.Once
	mu   sync.Mutex
	// arrived wakes readers; it is closed and replaced for every message.
	arrived  chan struct{}
	partial  [multilane.Channels][]byte
	messages [multilane.Channels][]Message
	cost     [multilane.Channels]uint64
	held     [multilane.Channels]bool
}

func New(t testing.TB) *Page {
	return &Page{t: t, Closed: make(chan struct{}), arrived: make(chan struct{})}
}

// Connect returns a page and the agent's set, joined in memory and past the handshake.
func Connect(t testing.TB) (*Page, *multilane.Set) {
	page := New(t)
	set := multilane.NewSet(page)
	page.Send = set.Receive
	t.Cleanup(func() { _ = set.Close() })
	page.Hello()
	return page, set
}

// WriteFrame and Close make the page an in-memory multilane.Link.
func (p *Page) WriteFrame(_ context.Context, _ multilane.Channel, buf []byte) error {
	p.Receive(buf[multilane.Headroom:])
	return nil
}

func (p *Page) Close() { p.once.Do(func() { close(p.Closed) }) }

// Hello does the handshake.
func (p *Page) Hello() {
	p.Internal(map[string]any{"type": "hello", "version": multilane.ProtocolVersion})
	require.Equal(p.t, "ready", p.Next(multilane.Internal).Fields()["type"])
}

func (p *Page) sendJSON(channel multilane.Channel, v any) {
	data, err := json.Marshal(v)
	require.NoError(p.t, err)
	p.Send(append([]byte{byte(channel) | byte(multilane.Text)}, data...))
}

// Request sends a control message.
func (p *Page) Request(v any) { p.sendJSON(multilane.Control, v) }

// Internal sends a message of the channel layer.
func (p *Page) Internal(v any) { p.sendJSON(multilane.Internal, v) }

// Credit reports the total cost consumed on channel.
func (p *Page) Credit(channel multilane.Channel, total uint64) {
	p.Send(binary.BigEndian.AppendUint64([]byte{byte(multilane.Internal), byte(channel)}, total))
}

// Receive takes one frame from the agent.
func (p *Page) Receive(frame []byte) {
	channel := multilane.Channel(frame[0] & 0x0f)
	p.mu.Lock()
	p.cost[channel] += uint64(len(frame)-1) + 256
	p.partial[channel] = append(p.partial[channel], frame[1:]...)
	if frame[0]&0x80 == 0 {
		p.messages[channel] = append(p.messages[channel], Message{multilane.Kind(frame[0] & 0x40), p.partial[channel]})
		p.partial[channel] = nil
		close(p.arrived)
		p.arrived = make(chan struct{})
	}
	held, cost := p.held[channel], p.cost[channel]
	p.mu.Unlock()
	if !held && channel != multilane.Internal {
		p.Credit(channel, cost)
	}
}

// Hold stops consuming channel, like a handler that never returns.
func (p *Page) Hold(channel multilane.Channel) {
	p.mu.Lock()
	p.held[channel] = true
	p.mu.Unlock()
}

// Release consumes everything held back.
func (p *Page) Release(channel multilane.Channel) {
	p.mu.Lock()
	p.held[channel] = false
	cost := p.cost[channel]
	p.mu.Unlock()
	p.Credit(channel, cost)
}

// Next waits for the next message on channel.
func (p *Page) Next(channel multilane.Channel) Message {
	p.t.Helper()
	deadline := time.After(patience)
	for {
		p.mu.Lock()
		if queue := p.messages[channel]; len(queue) > 0 {
			p.messages[channel] = queue[1:]
			p.mu.Unlock()
			return queue[0]
		}
		arrived := p.arrived
		p.mu.Unlock()
		select {
		case <-arrived:
		case <-deadline:
			p.t.Fatalf("no message on %s", channel)
		}
	}
}

// Waiting is how many messages on channel were not read with Next.
func (p *Page) Waiting(channel multilane.Channel) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.messages[channel])
}
