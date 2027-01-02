package relaychannel

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
)

// TestBrowserJSOverRelay runs the page's JavaScript against the agent: the Noise
// handshake, messages of several frames, and credit past each channel's window.
func TestBrowserJSOverRelay(t *testing.T) {
	if exec.Command("node", "-e", "process.exit(typeof WebSocket === 'function' ? 0 : 1)").Run() != nil {
		t.Skip("needs node with WebSocket")
	}
	// The page has the real window, which pagetest shrinks.
	shrunk := multilane.Windows[multilane.Bulk]
	multilane.Windows[multilane.Bulk] = 32 << 20
	defer func() { multilane.Windows[multilane.Bulk] = shrunk }()

	pages := make(chan *websocket.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil { // the page's hello
			return
		}
		pages <- conn
		<-t.Context().Done()
	}))
	defer server.Close()
	channel := serve(t, func(ctx context.Context, agent *websocket.Conn, _ []byte) {
		page := <-pages
		go forward(ctx, agent, page)
		forward(ctx, page, agent)
	})
	keypair, err := staticKeypair(channel.cfg.StaticPrivate)
	require.NoError(t, err)

	message := make([]byte, 200_000)
	for i := range message {
		message[i] = byte(i % 251)
	}
	const messages = 200 // 40 MB, more than any window
	channel.SetOnReady(func() {
		channel.OnControl(func([]byte) {
			for _, data := range []multilane.Channel{multilane.Media, multilane.Thumbs, multilane.Bulk} {
				go func() {
					for range messages {
						_ = channel.Send(t.Context(), data, multilane.Bytes, message)
					}
					_ = channel.Send(t.Context(), data, multilane.Text, []byte("end"))
				}()
			}
		})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	go func() { _ = channel.Start(t.Context()) }()
	output, err := exec.CommandContext(ctx, "node", "testdata/browser_client.mjs",
		"ws"+strings.TrimPrefix(server.URL, "http"), hex.EncodeToString(keypair.Public), strconv.Itoa(messages*len(message))).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func forward(ctx context.Context, from, to *websocket.Conn) {
	for {
		kind, data, err := from.Read(ctx)
		if err != nil || to.Write(ctx, kind, data) != nil {
			_ = to.CloseNow()
			return
		}
	}
}
