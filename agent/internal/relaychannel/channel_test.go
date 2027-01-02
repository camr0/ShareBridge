package relaychannel

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/multilane/pagetest"
)

// serve runs a relay that hands the agent's socket to browser, and returns a
// channel that is not started yet.
func serve(t testing.TB, browser func(ctx context.Context, conn *websocket.Conn, agentKey []byte)) *SecureRelayChannel {
	t.Helper()
	key := mustGenerateKey()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(frameHeaderBytes + maxNoiseRecordBytes)
		if _, _, err := conn.Read(r.Context()); err != nil { // the agent's hello
			return
		}
		browser(r.Context(), conn, key)
	}))
	t.Cleanup(server.Close)
	channel, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), RelayJWT: "jwt", StaticPrivate: key,
		HandshakeTimeout: 2 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = channel.Close() })
	return channel
}

// connect joins a page and a channel through a real WebSocket and Noise session.
func connect(t testing.TB) (*pagetest.Page, *multilane.Set) {
	page := pagetest.New(t)
	ready := make(chan struct{})
	channel := serve(t, func(ctx context.Context, conn *websocket.Conn, agentKey []byte) {
		send, recv := mustInitiate(t, ctx, conn, agentKey)
		outgoing := make(chan []byte, 4096)
		page.Send = func(frame []byte) { outgoing <- frame }
		close(ready)
		go func() {
			for frame := range outgoing {
				sealed, _ := send.Encrypt(nil, nil, frame)
				if conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameRecord, sealed)) != nil {
					return
				}
			}
		}()
		defer page.Close()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			sealed, err := mustDecodeFramePayload(data, FrameRecord)
			if err != nil {
				return
			}
			plain, err := recv.Decrypt(nil, nil, sealed)
			if err != nil {
				return
			}
			page.Receive(plain)
		}
	})
	require.NoError(t, channel.Start(t.Context()))
	<-ready
	page.Hello()
	return page, channel.Set
}

func TestContractOverRelay(t *testing.T) { pagetest.Contract(t, connect) }

func TestBrokenPeerClosesTheChannel(t *testing.T) {
	record := func(send *noise.CipherState, frame ...byte) []byte {
		sealed, _ := send.Encrypt(nil, nil, frame)
		return mustFrame(FrameRecord, sealed)
	}
	for name, message := range map[string]func(send *noise.CipherState) []byte{
		"not encrypted": func(*noise.CipherState) []byte { return mustFrame(FrameRecord, make([]byte, 64)) },
		"replayed": func(send *noise.CipherState) []byte {
			record(send, 0x40, '1')
			return record(send, 0x40, '2')
		},
		"two records in one message": func(send *noise.CipherState) []byte {
			return append(record(send, 0x40, '1'), record(send, 0x40, '2')...)
		},
		"unknown channel": func(send *noise.CipherState) []byte { return record(send, 0x47, '1') },
	} {
		t.Run(name, func(t *testing.T) {
			channel := serve(t, func(ctx context.Context, conn *websocket.Conn, agentKey []byte) {
				send, _ := mustInitiate(t, ctx, conn, agentKey)
				_ = conn.Write(ctx, websocket.MessageBinary, message(send))
				_, _, _ = conn.Read(ctx)
			})
			require.NoError(t, channel.Start(t.Context()))
			select {
			case <-channel.Context().Done():
			case <-time.After(5 * time.Second):
				t.Fatal("still open")
			}
		})
	}
}

func TestFailedHandshakeClosesTheChannel(t *testing.T) {
	for name, tc := range map[string]struct {
		browser func(ctx context.Context, conn *websocket.Conn, agentKey []byte)
		want    string
	}{
		"malformed": {func(ctx context.Context, conn *websocket.Conn, _ []byte) {
			_ = conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameHandshake, []byte("bad")))
		}, "48-byte Noise handshake"},
		"silent": {func(ctx context.Context, conn *websocket.Conn, _ []byte) { <-ctx.Done() }, "read msg1"},
	} {
		t.Run(name, func(t *testing.T) {
			channel := serve(t, tc.browser)
			channel.cfg.HandshakeTimeout = 100 * time.Millisecond
			require.ErrorContains(t, channel.Start(t.Context()), tc.want)
			require.Error(t, channel.Context().Err())
		})
	}
}

// Without a socket the link only orders frames, which makes the shares exact.
func TestLinkSharesTheSocket(t *testing.T) {
	link := newRelayLink()
	frame := func() []byte { return make([]byte, 32*1024) }
	for channel, count := range map[multilane.Channel]int{multilane.Control: 12, multilane.Media: 8, multilane.Thumbs: 8, multilane.Bulk: 8} {
		for range count {
			buf := frame()
			buf[0] = byte(channel)
			if channel == multilane.Control {
				buf = buf[:64]
				buf[0] = byte(channel)
			}
			require.NoError(t, link.WriteFrame(t.Context(), channel, buf))
		}
	}
	var order []multilane.Channel
	for buf := link.next(); buf != nil; buf = link.next() {
		order = append(order, multilane.Channel(buf[0]))
	}
	counts := map[multilane.Channel]int{}
	for i, channel := range order {
		if i < controlBurst {
			require.Equal(t, multilane.Control, channel, "control goes first")
		}
		if i == controlBurst {
			require.NotEqual(t, multilane.Control, channel, "but must let data through")
		}
		// While all three have data, media gets twice the thumbs and three times the bulk.
		if channel != multilane.Control && counts[multilane.Media] < 8 {
			counts[channel]++
		}
	}
	require.InDelta(t, 4, counts[multilane.Thumbs], 1)
	require.InDelta(t, 3, counts[multilane.Bulk], 1)
}

func mustFrame(kind byte, payload []byte) []byte {
	frame, err := WriteFrame(kind, payload)
	if err != nil {
		panic(fmt.Sprintf("mustFrame: %v", err))
	}
	return frame
}

func mustDecodeFramePayload(raw []byte, wantKind byte) ([]byte, error) {
	if len(raw) < 5 {
		return nil, fmt.Errorf("frame too short")
	}
	kind := raw[0]
	length := int(binary.BigEndian.Uint32(raw[1:5]))
	if kind != wantKind {
		return nil, fmt.Errorf("unexpected frame kind: got 0x%02x want 0x%02x", kind, wantKind)
	}
	if len(raw) < 5+length {
		return nil, fmt.Errorf("incomplete frame payload")
	}
	return raw[5 : 5+length], nil
}

func mustGenerateKey() []byte {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return key.Bytes()
}

// mustInitiate plays the browser: sends msg1, reads msg2 and returns (send, recv) ciphers.
func mustInitiate(t testing.TB, ctx context.Context, conn *websocket.Conn, agentPrivate []byte) (*noise.CipherState, *noise.CipherState) {
	t.Helper()
	agent, err := staticKeypair(agentPrivate)
	if err != nil {
		t.Fatalf("staticKeypair: %v", err)
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noiseSuite, Pattern: noise.HandshakeNK, Initiator: true,
		Prologue: NoisePrologue, PeerStatic: agent.Public,
	})
	if err != nil {
		t.Fatalf("NewHandshakeState: %v", err)
	}
	msg1, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		t.Fatalf("WriteMessage msg1: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameHandshake, msg1)); err != nil {
		t.Fatalf("Write msg1: %v", err)
	}
	_, msg2Frame, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("Read msg2: %v", err)
	}
	msg2, err := mustDecodeFramePayload(msg2Frame, FrameHandshake)
	if err != nil {
		t.Fatalf("Decode msg2: %v", err)
	}
	_, send, recv, err := hs.ReadMessage(nil, msg2)
	if err != nil {
		t.Fatalf("ReadMessage msg2: %v", err)
	}
	return send, recv
}

func TestSecureRelayDefaultHandshakeTimeoutCoversFallbackWindow(t *testing.T) {
	const (
		serverPendingWaitWindow = 45 * time.Second
		browserDirectTimeout    = 10 * time.Second
	)
	ch, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws://relay.test",
		RelayJWT:      "token",
		StaticPrivate: mustGenerateKey(),
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}
	got := ch.handshakeTimeout()
	if got != DefaultHandshakeTimeout {
		t.Fatalf("handshakeTimeout() = %s, want %s", got, DefaultHandshakeTimeout)
	}
	if got <= serverPendingWaitWindow {
		t.Fatalf("default handshake timeout %s must exceed server pending wait window %s", got, serverPendingWaitWindow)
	}
	if got <= browserDirectTimeout {
		t.Fatalf("default handshake timeout %s must exceed browser direct timeout %s", got, browserDirectTimeout)
	}
	if defaultHandshakeWriteTimeout <= 0 || defaultHandshakeWriteTimeout >= got {
		t.Fatalf("defaultHandshakeWriteTimeout %s must be positive and shorter than %s", defaultHandshakeWriteTimeout, got)
	}
}
