// Package multilane gives both transports the same four channels: ordered,
// independent of each other and flow controlled. docs/channels.md is the contract.
package multilane

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// ProtocolVersion must match the page, which is deployed together with the agent.
const ProtocolVersion = 3

// Channel names one ordered stream of messages.
type Channel byte

const (
	Control Channel = iota
	Media
	Thumbs
	Bulk
	// Internal carries hello, credit, pings and stripe setup. Links send it before
	// anything else. The application never sees it.
	Internal

	Channels = int(Internal) + 1
)

func (c Channel) String() string {
	return [...]string{"control", "media", "thumbs", "bulk", "internal"}[c]
}

// Kind tells the page whether to read a message as text or bytes.
type Kind byte

const (
	Bytes Kind = 0
	Text  Kind = 0x40
)

const (
	moreFlag    = 0x80
	channelMask = 0x0f

	// MaxFrame fills one Noise record: 65535 bytes less the tag.
	MaxFrame = 65535 - 16
	// MaxFrameData is a frame without its header byte.
	MaxFrameData = MaxFrame - 1
	// MaxMessage is the largest message Send accepts.
	MaxMessage = 1 << 20

	// Headroom and Tailroom let a link add its own header and tag without copying.
	Headroom = 8
	Tailroom = 16

	frameOverhead = 256
	inboxSize     = 256
	// closeGrace is how long the page gets to close after it was told why.
	closeGrace = 2 * time.Second
)

// Windows limit what the page has not consumed yet, per channel. Zero is unlimited.
// A largest message plus the page's credit step (1/8) must fit in each.
var Windows = [Channels]int64{Media: 4 << 20, Thumbs: 2 << 20, Bulk: 32 << 20}

var ErrClosed = errors.New("channels closed")

// Link moves frames of one connection, each channel in order.
type Link interface {
	// WriteFrame takes ownership of buf, whose frame starts at Headroom and has
	// Tailroom spare capacity. It waits while the link's own buffer is full.
	WriteFrame(ctx context.Context, channel Channel, buf []byte) error
	// Close ends the connection. It may be called more than once.
	Close()
}

type outbound struct {
	turn     chan struct{} // held by the one sender; waiters are served in order
	mu       sync.Mutex
	sent     int64
	credited int64
	credit   chan struct{}
}

// Set is the channels of one connection. Links feed it with Receive.
type Set struct {
	link   Link
	ctx    context.Context
	cancel context.CancelFunc
	out    [Channels]outbound
	inbox  chan []byte

	controlOnce sync.Once
	helloOnce   sync.Once

	mu         sync.Mutex
	closed     bool
	onReady    func()
	onClose    []func()
	onInternal func(kind string, message []byte)
}

func NewSet(link Link) *Set {
	s := &Set{link: link, inbox: make(chan []byte, inboxSize)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	for i := range s.out {
		s.out[i].turn = make(chan struct{}, 1)
		s.out[i].credit = make(chan struct{}, 1)
	}
	return s
}

// Context ends when the set closes.
func (s *Set) Context() context.Context { return s.ctx }

// SetOnReady registers what runs once both sides agreed on the protocol.
func (s *Set) SetOnReady(handler func()) {
	s.mu.Lock()
	s.onReady = handler
	s.mu.Unlock()
}

// SetOnInternal gives the link the internal messages the set does not know.
func (s *Set) SetOnInternal(handler func(kind string, message []byte)) {
	s.mu.Lock()
	s.onInternal = handler
	s.mu.Unlock()
}

// AddOnClose runs handler once after the set closed, or now if it already has.
func (s *Set) AddOnClose(handler func()) {
	s.mu.Lock()
	closed := s.closed
	if !closed {
		s.onClose = append(s.onClose, handler)
	}
	s.mu.Unlock()
	if closed {
		go handler()
	}
}

// OnControl starts delivering control messages to handler, one at a time and
// including those that arrived earlier. Handler must not wait on a Send.
func (s *Set) OnControl(handler func([]byte)) {
	s.controlOnce.Do(func() {
		go func() {
			for {
				select {
				case <-s.ctx.Done():
					return
				case message := <-s.inbox:
					if s.ctx.Err() != nil {
						return
					}
					handler(message)
				}
			}
		}()
	})
}

// Close ends the connection and wakes every blocked Send.
func (s *Set) Close() error {
	s.shut()
	s.link.Close()
	return nil
}

// CloseWithMessage stops all sending, tells the page why and then closes.
func (s *Set) CloseWithMessage(message string) {
	if !s.shut() {
		return
	}
	time.AfterFunc(closeGrace, s.link.Close)
	// A stalled recipient must not hold up the caller.
	go func() {
		if err := s.SendInternal(map[string]any{"type": "error", "message": message}); err != nil {
			s.link.Close()
		}
	}()
}

func (s *Set) shut() bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.closed = true
	handlers := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	s.cancel()
	go func() {
		for _, handler := range handlers {
			handler()
		}
	}()
	return true
}

// Send delivers payload, which it copies, in order on channel. It waits while the
// channel's window is full. If ctx ends first, nothing is sent.
func (s *Set) Send(ctx context.Context, channel Channel, kind Kind, payload []byte) error {
	if int(channel) >= Channels || channel == Internal {
		return fmt.Errorf("unknown channel %d", channel)
	}
	if len(payload) > MaxMessage {
		return fmt.Errorf("message of %d bytes is over the %d byte limit", len(payload), MaxMessage)
	}
	out := &s.out[channel]
	select {
	case out.turn <- struct{}{}:
		defer func() { <-out.turn }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return ErrClosed
	}
	if err := s.admit(ctx, out, Windows[channel], cost(len(payload))); err != nil {
		return err
	}
	// Admitted, so only the connection closing may stop it now.
	return s.write(s.ctx, channel, kind, payload)
}

// SendInternal sends a message of the channel layer itself.
func (s *Set) SendInternal(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	out := &s.out[Internal]
	out.turn <- struct{}{}
	defer func() { <-out.turn }()
	ctx, cancel := context.WithTimeout(context.Background(), closeGrace)
	defer cancel()
	return s.write(ctx, Internal, Text, data)
}

func cost(size int) int64 {
	frames := max((size+MaxFrameData-1)/MaxFrameData, 1)
	return int64(size + frames*frameOverhead)
}

func (s *Set) admit(ctx context.Context, out *outbound, window, cost int64) error {
	for {
		if s.ctx.Err() != nil {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		out.mu.Lock()
		if window == 0 || out.sent+cost-out.credited <= window {
			out.sent += cost
			out.mu.Unlock()
			return nil
		}
		out.mu.Unlock()
		select {
		case <-out.credit:
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
	}
}

func (s *Set) write(ctx context.Context, channel Channel, kind Kind, payload []byte) error {
	for {
		size := min(len(payload), MaxFrameData)
		buf := make([]byte, Headroom+1+size, Headroom+1+size+Tailroom)
		buf[Headroom] = byte(channel) | byte(kind)
		if size < len(payload) {
			buf[Headroom] |= moreFlag
		}
		copy(buf[Headroom+1:], payload[:size])
		if err := s.link.WriteFrame(ctx, channel, buf); err != nil {
			if s.ctx.Err() != nil {
				return ErrClosed
			}
			_ = s.Close() // a channel never fails alone
			return err
		}
		if payload = payload[size:]; len(payload) == 0 {
			return nil
		}
	}
}

// Receive takes a frame from the page, which fits each message in one. It never
// waits on application code. The set keeps frame.
func (s *Set) Receive(frame []byte) {
	if err := s.receive(frame); err != nil && s.ctx.Err() == nil {
		log.Printf("channels: closing connection: %v", err)
		_ = s.Close()
	}
}

func (s *Set) receive(frame []byte) error {
	if len(frame) == 0 || len(frame) > MaxFrame {
		return fmt.Errorf("frame of %d bytes", len(frame))
	}
	body := frame[1:]
	switch frame[0] {
	case byte(Control) | byte(Text):
		select {
		case s.inbox <- body:
			return nil
		default:
			return errors.New("page sends requests faster than they can be read")
		}
	case byte(Internal) | byte(Text):
		return s.receiveInternal(body)
	case byte(Internal) | byte(Bytes):
		return s.receiveCredit(body)
	default:
		return fmt.Errorf("unexpected frame header %#x", frame[0])
	}
}

func (s *Set) receiveCredit(body []byte) error {
	if len(body) != 9 || int(body[0]) >= Channels {
		return errors.New("malformed credit")
	}
	out := &s.out[body[0]]
	total := binary.BigEndian.Uint64(body[1:])
	out.mu.Lock()
	if total > uint64(out.sent) {
		out.mu.Unlock()
		return fmt.Errorf("credit for %s above what was sent", Channel(body[0]))
	}
	out.credited = max(out.credited, int64(total))
	out.mu.Unlock()
	select {
	case out.credit <- struct{}{}:
	default:
	}
	return nil
}

func (s *Set) receiveInternal(body []byte) error {
	var message struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return fmt.Errorf("malformed internal message: %w", err)
	}
	s.mu.Lock()
	onReady, onInternal := s.onReady, s.onInternal
	s.mu.Unlock()
	if message.Type != "hello" {
		if onInternal != nil {
			onInternal(message.Type, body)
		}
		return nil
	}
	if message.Version != ProtocolVersion {
		log.Printf("channels: page speaks protocol %d, want %d", message.Version, ProtocolVersion)
		s.CloseWithMessage("This page and the sender's agent have different versions. Reload the page, or ask the sender to update.")
		return nil
	}
	s.helloOnce.Do(func() {
		go func() {
			if err := s.SendInternal(map[string]any{"type": "ready", "version": ProtocolVersion}); err != nil {
				_ = s.Close()
				return
			}
			if onReady != nil {
				onReady()
			}
		}()
	})
	return nil
}
