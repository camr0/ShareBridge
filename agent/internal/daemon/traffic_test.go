package daemon

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/signaling"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/traffic"
	"sharebridge/agent/internal/transfer"
)

type fakeGallery struct {
	fakeImmichAuth
	transfer.GalleryBackend
	file []byte
}

func (g *fakeGallery) ListGallery(context.Context) (transfer.Gallery, error) {
	return transfer.Gallery{}, nil
}

func (g *fakeGallery) GetAssetInfo(context.Context, string) (string, int64, string, error) {
	return "a.jpg", int64(len(g.file)), "image/jpeg", nil
}

func (g *fakeGallery) GetAsset(_ context.Context, _, _ string, w io.Writer) (int64, error) {
	return io.Copy(w, bytes.NewReader(g.file))
}

func TestTrafficIsCountedByRouteAndSavedOnStop(t *testing.T) {
	const size = 1000
	for _, tc := range []struct {
		name string
		open func(*Daemon, *Session, *mockRelayChannel)
		want traffic.Totals
	}{
		{"direct", func(d *Daemon, session *Session, channel *mockRelayChannel) {
			d.wireDirectTransferSession(session, "peer-1", channel, nil)
			channel.onOpen()
		}, traffic.Totals{Direct: size}},
		{"relay", func(d *Daemon, session *Session, channel *mockRelayChannel) {
			d.newRelayChannel = func(relayChannelConfig) (relayTransferChannel, error) { return channel, nil }
			d.handleRelayPrepare(signaling.Message{Type: "relay_prepare", SID: "sid", Code: session.Code})
			channel.endpoint(multilane.LaneControl).deliver(`{"type":"transport_hello","version":2}`)
		}, traffic.Totals{Relay: size}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("SHAREBRIDGE_DATA_DIR", dir)
			st, err := store.New()
			require.NoError(t, err)
			d, err := New(&mockConfigManager{cfg: &config.Config{SignalingURL: "ws://localhost:0"}}, st)
			require.NoError(t, err)
			session := &Session{
				Code: "SHARE123", ShareType: "immich",
				immichClient: &fakeGallery{file: make([]byte, size)},
				peers:        make(map[string]*peer.Peer),
			}
			d.sessions[session.Code] = session
			channel := &mockRelayChannel{}

			tc.open(d, session, channel)
			channel.endpoint(multilane.LaneControl).deliver(`{"type":"asset_preview_request","id":"a","quality":"preview","request_id":"r"}`)
			require.Eventually(t, func() bool { return d.Traffic().Last30Days == tc.want }, time.Second, time.Millisecond)

			require.NoError(t, d.Stop())
			require.Equal(t, tc.want, traffic.Open(filepath.Join(dir, "usage.json")).Snapshot().Last30Days)
		})
	}
}
