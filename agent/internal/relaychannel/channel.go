// agent/internal/relaychannel/channel.go
package relaychannel

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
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

// SecureRelayChannel carries the channels of one recipient over the relay server,
// encrypted end to end.
type SecureRelayChannel struct {
	*multilane.Set
	link   *relayLink
	cfg    SecureRelayConfig
	static noise.DHKey
}

const (
	maxNoiseRecordBytes    = 65535
	noiseAEADOverheadBytes = 16
	// NK carries only an ephemeral key and the empty payload's tag.
	handshakeBytes = 32 + noiseAEADOverheadBytes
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
	link := newRelayLink()
	return &SecureRelayChannel{Set: multilane.NewSet(link), link: link, cfg: cfg, static: static}, nil
}

// Start connects and runs until the handshake is done. Any failure closes the set.
func (c *SecureRelayChannel) Start(ctx context.Context) error {
	if err := c.start(ctx); err != nil {
		_ = c.Close()
		return err
	}
	return nil
}

func (c *SecureRelayChannel) start(ctx context.Context) error {
	conn, _, err := websocket.Dial(ctx, c.cfg.RelayURL, nil)
	if err != nil {
		return fmt.Errorf("dial relay websocket: %w", err)
	}
	if !c.link.attach(conn) {
		conn.CloseNow()
		return multilane.ErrClosed
	}
	conn.SetReadLimit(frameHeaderBytes + maxNoiseRecordBytes)
	log.Printf("relaychannel: connected to relay at %s", c.cfg.RelayURL)

	hello, _ := json.Marshal(map[string]string{"token": c.cfg.RelayJWT})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		return fmt.Errorf("write relay hello: %w", err)
	}
	send, recv, err := c.runHandshake(ctx, conn)
	if err != nil {
		return err
	}
	log.Printf("relaychannel: handshake complete")
	go func() {
		if err := c.link.writeLoop(send); err != nil {
			log.Printf("relaychannel: write loop ended: %v", err)
		}
		_ = c.Close()
	}()
	go func() {
		log.Printf("relaychannel: read loop ended: %v", c.readLoop(conn, recv))
		_ = c.Close()
	}()
	return nil
}

func (c *SecureRelayChannel) handshakeTimeout() time.Duration {
	if c.cfg.HandshakeTimeout > 0 {
		return c.cfg.HandshakeTimeout
	}
	return DefaultHandshakeTimeout
}

func (c *SecureRelayChannel) runHandshake(ctx context.Context, conn *websocket.Conn) (send, recv *noise.CipherState, err error) {
	hsCtx, cancel := context.WithTimeout(ctx, c.handshakeTimeout())
	defer cancel()

	hs, err := newResponderHandshake(c.static, NoisePrologue, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("new responder: %w", err)
	}

	typ, msg1Frame, err := conn.Read(hsCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("read msg1: %w", err)
	}
	msg1, err := decodeNoiseFrame(typ, msg1Frame, true)
	if err != nil {
		return nil, nil, err
	}
	if _, _, _, err := hs.ReadMessage(nil, msg1.Payload); err != nil {
		return nil, nil, fmt.Errorf("read Noise msg1: %w", err)
	}

	msg2, recv, send, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("write Noise msg2: %w", err)
	}
	msg2Frame, err := WriteFrame(FrameHandshake, msg2)
	if err != nil {
		return nil, nil, err
	}
	writeCtx, writeCancel := context.WithTimeout(hsCtx, defaultHandshakeWriteTimeout)
	defer writeCancel()
	if err := conn.Write(writeCtx, websocket.MessageBinary, msg2Frame); err != nil {
		return nil, nil, fmt.Errorf("write msg2 frame: %w", err)
	}

	return send, recv, nil
}

func (c *SecureRelayChannel) readLoop(conn *websocket.Conn, recv *noise.CipherState) error {
	for {
		typ, data, err := conn.Read(context.Background())
		if err != nil {
			return err
		}
		frame, err := decodeNoiseFrame(typ, data, false)
		if err != nil {
			return fmt.Errorf("invalid relay frame of %d bytes: %w", len(data), err)
		}
		plain, err := recv.Decrypt(nil, nil, frame.Payload)
		if err != nil {
			return fmt.Errorf("decrypt: %w", err)
		}
		c.Receive(plain)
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
