// agent/internal/relaychannel/channel.go
package relaychannel

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"sharebridge/agent/internal/multilane"
)

type SecureRelayConfig struct {
	RelayURL         string
	RelayJWT         string
	StaticPrivate    []byte        // raw X25519 private key
	HandshakeTimeout time.Duration // defaults to DefaultHandshakeTimeout when <= 0
}

type SecureRelayChannel struct {
	cfg              SecureRelayConfig
	static           noise.DHKey
	conn             *websocket.Conn
	send             *noise.CipherState
	recv             *noise.CipherState
	assembler        fragmentAssembler
	scheduler        *multilane.Scheduler
	endpoints        map[multilane.Lane]*relayEndpoint
	closeMu          sync.Mutex
	closed           bool
	activeDeliveries int
	closeNotified    bool
	closeTransport   func() error // optional test seam for transport shutdown

	onOpen         func()
	onClose        func()
	closeListeners []func()
}

const (
	maxNoiseRecordBytes     = 65535
	relayWebSocketReadLimit = 5 + maxNoiseRecordBytes
	// NK carries only an ephemeral key and the empty payload's tag.
	handshakeBytes         = 32 + noiseAEADOverheadBytes
	maxFragments           = (MaxRelayPayloadBytes + MaxRecordPayloadBytes - 1) / MaxRecordPayloadBytes
	noiseAEADOverheadBytes = 16
	// MaxRelayPayloadBytes caps one logical message; larger ones than a Noise
	// record are sent as several fragments.
	MaxRelayPayloadBytes = MaxFramePayload - 1 - noiseAEADOverheadBytes
	// MaxRecordPayloadBytes is what fits in one Noise message (65535 bytes
	// including the tag) after the one-byte lane header.
	MaxRecordPayloadBytes = maxNoiseRecordBytes - noiseAEADOverheadBytes - 1
	// moreFragments in the lane header marks a non-final fragment.
	moreFragments = byte(0x80)
	// DefaultHandshakeTimeout exceeds the server's 45s RELAY_PENDING_WAIT_WINDOW
	// and the browser's 10s direct-connect fallback timeout so the agent waits
	// for msg1 during direct-to-relay fallback.
	DefaultHandshakeTimeout      = 60 * time.Second
	defaultHandshakeWriteTimeout = 10 * time.Second
)

func NewSecureRelayChannel(cfg SecureRelayConfig) (*SecureRelayChannel, error) {
	if cfg.RelayURL == "" || cfg.RelayJWT == "" || cfg.StaticPrivate == nil {
		return nil, fmt.Errorf("relaychannel: missing required config")
	}
	static, err := staticKeypair(cfg.StaticPrivate)
	if err != nil {
		return nil, err
	}
	c := &SecureRelayChannel{cfg: cfg, static: static, endpoints: make(map[multilane.Lane]*relayEndpoint)}
	for _, lane := range []multilane.Lane{multilane.LaneControl, multilane.LaneMedia, multilane.LaneBulk} {
		c.endpoints[lane] = &relayEndpoint{owner: c, lane: lane}
	}
	c.scheduler = multilane.NewScheduler(c.writeScheduled)
	return c, nil
}

// SetOnMessage is retained during migration as an alias for the control lane.
func (c *SecureRelayChannel) SetOnMessage(handler func([]byte)) {
	c.endpoints[multilane.LaneControl].SetOnMessage(handler)
}
func (c *SecureRelayChannel) SetOnOpen(handler func()) { c.onOpen = handler }
func (c *SecureRelayChannel) SetOnClose(handler func()) {
	c.closeMu.Lock()
	c.onClose = handler
	c.closeMu.Unlock()
}

// AddOnClose registers a listener to run after close has been initiated and all
// already-admitted message deliveries have finished. If close callbacks have
// already been dispatched, handler runs immediately.
func (c *SecureRelayChannel) AddOnClose(handler func()) {
	if handler == nil {
		return
	}
	c.closeMu.Lock()
	if c.closeNotified {
		c.closeMu.Unlock()
		handler()
		return
	}
	c.closeListeners = append(c.closeListeners, handler)
	c.closeMu.Unlock()
}

func (c *SecureRelayChannel) Endpoint(lane multilane.Lane) multilane.Endpoint {
	endpoint, ok := c.endpoints[lane]
	if !ok {
		return nil
	}
	return endpoint
}

func (c *SecureRelayChannel) Start(ctx context.Context) error {
	started := false
	defer func() {
		if started {
			return
		}
		_ = c.scheduler.Close()
		if c.conn != nil {
			c.conn.CloseNow()
		}
		c.notifyClose()
	}()
	conn, _, err := websocket.Dial(ctx, c.cfg.RelayURL, nil)
	if err != nil {
		return fmt.Errorf("dial relay websocket: %w", err)
	}
	c.conn = conn
	c.conn.SetReadLimit(relayWebSocketReadLimit)
	log.Printf("relaychannel: connected to relay at %s", c.cfg.RelayURL)

	hello, _ := json.Marshal(map[string]string{"token": c.cfg.RelayJWT})
	if err := c.conn.Write(ctx, websocket.MessageText, hello); err != nil {
		c.conn.CloseNow()
		return fmt.Errorf("write relay hello: %w", err)
	}
	log.Printf("relaychannel: sent hello with JWT")

	if err := c.runHandshake(ctx); err != nil {
		c.conn.CloseNow()
		return err
	}
	log.Printf("relaychannel: handshake complete")

	go c.readLoop(context.Background())

	if c.onOpen != nil {
		c.onOpen()
	}
	started = true
	return nil
}

func (c *SecureRelayChannel) handshakeTimeout() time.Duration {
	if c.cfg.HandshakeTimeout > 0 {
		return c.cfg.HandshakeTimeout
	}
	return DefaultHandshakeTimeout
}

func (c *SecureRelayChannel) runHandshake(ctx context.Context) error {
	hsCtx, cancel := context.WithTimeout(ctx, c.handshakeTimeout())
	defer cancel()

	hs, err := newResponderHandshake(c.static, NoisePrologue, nil)
	if err != nil {
		return fmt.Errorf("new responder: %w", err)
	}

	typ, msg1Frame, err := c.conn.Read(hsCtx)
	if err != nil {
		return fmt.Errorf("read msg1: %w", err)
	}
	msg1, err := decodeNoiseFrame(typ, msg1Frame, true)
	if err != nil {
		return err
	}
	if _, _, _, err := hs.ReadMessage(nil, msg1.Payload); err != nil {
		return fmt.Errorf("read Noise msg1: %w", err)
	}

	msg2, recv, send, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return fmt.Errorf("write Noise msg2: %w", err)
	}
	msg2Frame, err := WriteFrame(FrameHandshake, msg2)
	if err != nil {
		return err
	}
	writeCtx, writeCancel := context.WithTimeout(hsCtx, defaultHandshakeWriteTimeout)
	defer writeCancel()
	if err := c.conn.Write(writeCtx, websocket.MessageBinary, msg2Frame); err != nil {
		return fmt.Errorf("write msg2 frame: %w", err)
	}

	c.send, c.recv = send, recv
	return nil
}

func (c *SecureRelayChannel) readLoop(ctx context.Context) {
	defer func() {
		c.assembler = fragmentAssembler{} // drop partial data after a terminal error
		_ = c.scheduler.Close()
		c.notifyClose()
	}()

	for {
		if c.isClosed() {
			return
		}
		typ, data, err := c.conn.Read(ctx)
		if err != nil {
			log.Printf("relaychannel: read loop ended: %v", err)
			return
		}
		if c.isClosed() {
			return
		}
		frame, err := decodeNoiseFrame(typ, data, false)
		if err != nil {
			log.Printf("relaychannel: invalid relay frame bytes=%d: %v", len(data), err)
			c.conn.Close(websocket.StatusPolicyViolation, "invalid relay frame")
			return
		}
		plain, err := c.recv.Decrypt(nil, nil, frame.Payload)
		if err != nil {
			log.Printf("relaychannel: decrypt failed frame_kind=0x%02x ciphertext_bytes=%d: %v", frame.Kind, len(frame.Payload), err)
			c.conn.Close(websocket.StatusPolicyViolation, "relay decrypt failed")
			return
		}
		lane, payload, complete, err := c.assembler.add(frame.Kind, plain)
		if err != nil {
			log.Printf("relaychannel: invalid encrypted lane envelope: %v", err)
			c.conn.Close(websocket.StatusPolicyViolation, "invalid encrypted lane")
			return
		}
		if !complete {
			continue
		}
		endpoint := c.endpoints[lane]
		if endpoint == nil {
			c.conn.Close(websocket.StatusPolicyViolation, "unknown encrypted lane")
			return
		}
		endpoint.deliver(payload)
	}
}

// SendText and SendBinary are control-lane compatibility shims for callers
// that have not yet been migrated to ChannelSet.
func (c *SecureRelayChannel) SendText(text string) error {
	return c.endpoints[multilane.LaneControl].SendText(text)
}

func (c *SecureRelayChannel) SendBinary(data []byte) error {
	return c.endpoints[multilane.LaneControl].SendBinary(data)
}

func (c *SecureRelayChannel) BufferedAmount() uint64 { return 0 }

// Close initiates channel shutdown and stops admitting new message deliveries
// before closing the underlying transport. Close does not block waiting for
// already-admitted deliveries to finish so re-entrant Close calls from inside
// a delivery handler cannot deadlock; callers that need to wait until all
// admitted deliveries have drained should synchronize on SetOnClose/AddOnClose.
func (c *SecureRelayChannel) Close() error {
	c.markClosed()
	_ = c.scheduler.Close()
	var err error
	if c.closeTransport != nil {
		err = c.closeTransport()
	} else if c.conn != nil {
		err = c.conn.Close(websocket.StatusNormalClosure, "relay closed")
	}
	c.notifyClose()
	return err
}

func (c *SecureRelayChannel) writeScheduled(class multilane.TrafficClass, kind multilane.Kind, payload []byte) error {
	lane, err := multilane.LaneForClass(class)
	if err != nil {
		return err
	}
	if c.send == nil || c.conn == nil {
		return fmt.Errorf("relaychannel: channel is not open")
	}
	for {
		size := min(len(payload), MaxRecordPayloadBytes)
		header := byte(lane)
		if size < len(payload) {
			header |= moreFragments
		}
		plaintext := make([]byte, 1+size)
		plaintext[0] = header
		copy(plaintext[1:], payload[:size])
		ciphertext, err := c.send.Encrypt(nil, nil, plaintext)
		if err != nil {
			log.Printf("relaychannel: encrypt failed kind=0x%02x plaintext_bytes=%d: %v", kind, len(plaintext), err)
			c.abortTransport()
			return err
		}
		frame, err := WriteFrame(byte(kind), ciphertext)
		if err != nil {
			log.Printf("relaychannel: frame encode failed kind=0x%02x ciphertext_bytes=%d: %v", kind, len(ciphertext), err)
			c.abortTransport()
			return err
		}
		if err := c.conn.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
			log.Printf("relaychannel: write failed kind=0x%02x plaintext_bytes=%d ciphertext_bytes=%d frame_bytes=%d: %v", kind, len(plaintext), len(ciphertext), len(frame), err)
			c.abortTransport()
			return err
		}
		payload = payload[size:]
		if header&moreFragments == 0 {
			return nil
		}
	}
}

func (c *SecureRelayChannel) abortTransport() {
	c.markClosed()
	if c.conn != nil {
		c.conn.CloseNow()
	}
	c.notifyClose()
}

func (c *SecureRelayChannel) markClosed() {
	c.closeMu.Lock()
	c.closed = true
	c.closeMu.Unlock()
}

func (c *SecureRelayChannel) isClosed() bool {
	c.closeMu.Lock()
	closed := c.closed
	c.closeMu.Unlock()
	return closed
}

// beginDelivery admits an inbound message delivery only if close has not been
// initiated. Delivery admission and close initiation serialize on closeMu so
// once closed is true no new delivery is admitted, and close callbacks are
// deferred until all already-admitted deliveries finish in endDelivery.
func (c *SecureRelayChannel) beginDelivery() bool {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return false
	}
	c.activeDeliveries++
	c.closeMu.Unlock()
	return true
}

func (c *SecureRelayChannel) endDelivery() {
	var callbacks []func()
	c.closeMu.Lock()
	c.activeDeliveries--
	if c.activeDeliveries == 0 && c.closed && !c.closeNotified {
		callbacks = c.takeCloseCallbacksLocked()
	}
	c.closeMu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}

// notifyClose marks the channel closed and fires close callbacks once no
// admitted deliveries remain in flight. Because closeMu is never held across
// callbacks and notifyClose does not block on activeDeliveries, re-entrant
// Close() calls from inside a delivery handler or close callback cannot
// deadlock; the last finishing delivery fires the deferred close callbacks.
func (c *SecureRelayChannel) notifyClose() {
	var callbacks []func()
	c.closeMu.Lock()
	c.closed = true
	if c.activeDeliveries == 0 && !c.closeNotified {
		callbacks = c.takeCloseCallbacksLocked()
	}
	c.closeMu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}

func (c *SecureRelayChannel) takeCloseCallbacksLocked() []func() {
	c.closeNotified = true
	callbacks := make([]func(), 0, 1+len(c.closeListeners))
	if c.onClose != nil {
		callbacks = append(callbacks, c.onClose)
		c.onClose = nil
	}
	if len(c.closeListeners) > 0 {
		callbacks = append(callbacks, c.closeListeners...)
		c.closeListeners = nil
	}
	return callbacks
}

type relayEndpoint struct {
	owner     *SecureRelayChannel
	lane      multilane.Lane
	mu        sync.RWMutex
	onMessage func([]byte)
}

func (e *relayEndpoint) SendText(text string) error {
	return e.send(classForLane(e.lane), multilane.KindText, []byte(text))
}

func (e *relayEndpoint) SendBinary(data []byte) error {
	return e.send(classForLane(e.lane), multilane.KindBinary, data)
}

func (e *relayEndpoint) SendBinaryClass(class multilane.TrafficClass, data []byte) error {
	lane, err := multilane.LaneForClass(class)
	if err != nil {
		return err
	}
	if lane != e.lane {
		return fmt.Errorf("relaychannel: traffic class %d maps to lane %d, not endpoint lane %d", class, lane, e.lane)
	}
	return e.send(class, multilane.KindBinary, data)
}

func (e *relayEndpoint) send(class multilane.TrafficClass, kind multilane.Kind, payload []byte) error {
	if len(payload) > MaxRelayPayloadBytes {
		return fmt.Errorf("relaychannel: payload is %d bytes, maximum is %d", len(payload), MaxRelayPayloadBytes)
	}
	return e.owner.scheduler.Send(context.Background(), class, kind, payload)
}

func (e *relayEndpoint) BufferedAmount() uint64 { return 0 }

func (e *relayEndpoint) SetOnMessage(handler func([]byte)) {
	e.mu.Lock()
	e.onMessage = handler
	e.mu.Unlock()
}

// deliver admits and invokes the lane's message handler if close has not been
// initiated. Admission (beginDelivery) defines the delivery boundary: once
// Close begins and marks the channel closed, no new delivery is admitted.
// Already-admitted deliveries finish before close callbacks run.
func (e *relayEndpoint) deliver(payload []byte) {
	e.mu.RLock()
	handler := e.onMessage
	e.mu.RUnlock()
	if handler == nil {
		return
	}
	msg := append([]byte(nil), payload...)
	if e.owner != nil {
		if !e.owner.beginDelivery() {
			return
		}
		defer e.owner.endDelivery()
	}
	handler(msg)
}

func classForLane(lane multilane.Lane) multilane.TrafficClass {
	switch lane {
	case multilane.LaneMedia:
		return multilane.ClassInteractiveMedia
	case multilane.LaneBulk:
		return multilane.ClassBulk
	default:
		return multilane.ClassControl
	}
}

func decodeNoiseFrame(typ websocket.MessageType, raw []byte, handshake bool) (Frame, error) {
	if typ != websocket.MessageBinary {
		return Frame{}, fmt.Errorf("expected binary websocket message")
	}
	frame, rest, err := DecodeOneFrame(raw)
	if err != nil {
		return Frame{}, err
	}
	if len(rest) != 0 {
		return Frame{}, fmt.Errorf("unexpected trailing frame bytes")
	}
	if handshake {
		if frame.Kind != FrameHandshake || len(frame.Payload) != handshakeBytes {
			return Frame{}, fmt.Errorf("expected %d-byte Noise handshake", handshakeBytes)
		}
	} else if frame.Kind == FrameHandshake || len(frame.Payload) < 1+noiseAEADOverheadBytes || len(frame.Payload) > maxNoiseRecordBytes {
		return Frame{}, fmt.Errorf("invalid Noise transport record")
	}
	return frame, nil
}
