package relaychannel

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"sharebridge/gateway/internal/multilane"
)

// bridge pairs the gateway and browser sockets like the relay does, after each one's hello.
type bridge struct {
	mu    sync.Mutex
	conns []*websocket.Conn
	ready chan struct{}
}

func (b *bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx := r.Context()
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	b.mu.Lock()
	index := len(b.conns)
	b.conns = append(b.conns, conn)
	if index == 1 {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-b.ready:
	case <-ctx.Done():
		return
	}
	peer := b.conns[1-index]
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			peer.CloseNow()
			return
		}
		if peer.Write(ctx, kind, data) != nil {
			return
		}
	}
}

func pattern(length, seed int) []byte {
	out := make([]byte, length)
	for i := range out {
		out[i] = byte(i * seed % 251)
	}
	return out
}

// TestInteropWithBrowserJS runs the real browser SecureRelayChannel (under Node
// WebCrypto) against the Go gateway: handshake, text and fragmented binary both ways.
func TestInteropWithBrowserJS(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "process.exit(typeof WebSocket === 'function' ? 0 : 1)").Run(); err != nil {
		t.Skip("node has no global WebSocket")
	}

	server := httptest.NewServer(&bridge{ready: make(chan struct{})})
	defer server.Close()
	relayURL := "ws" + strings.TrimPrefix(server.URL, "http")
	static := mustGenerateKey()
	keypair, err := staticKeypair(static)
	if err != nil {
		t.Fatal(err)
	}
	channel, err := NewSecureRelayChannel(SecureRelayConfig{RelayURL: relayURL, RelayJWT: "gateway-jwt", StaticPrivate: static})
	if err != nil {
		t.Fatal(err)
	}
	defer channel.Close()

	multilane.InstallHandshakeResponder(channel, func() {
		channel.Endpoint(multilane.LaneControl).SetOnMessage(func(data []byte) {
			if string(data) == "ping" {
				_ = channel.SendText("pong")
				go func() { _ = channel.Endpoint(multilane.LaneBulk).SendBinary(pattern(150_000, 5)) }()
			}
		})
		channel.Endpoint(multilane.LaneBulk).SetOnMessage(func(data []byte) {
			go func() { _ = channel.Endpoint(multilane.LaneBulk).SendBinary(bytes.Clone(data)) }()
		})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- channel.Start(ctx) }()

	output, err := exec.CommandContext(ctx, "node", "testdata/browser_client.mjs", relayURL, "browser-jwt", hex.EncodeToString(keypair.Public)).CombinedOutput()
	if err != nil || !strings.Contains(string(output), "OK") {
		t.Fatalf("browser client failed: %v\n%s", err, output)
	}
	if err := <-started; err != nil {
		t.Fatalf("gateway Start: %v", err)
	}
}
