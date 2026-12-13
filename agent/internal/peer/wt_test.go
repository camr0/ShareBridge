package peer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/directwt"
)

func TestPeerWebTransportHostLifecycleAndGuards(t *testing.T) {
	srv, err := directwt.NewServer(directwt.ServerOptions{
		ListenAddr:      "127.0.0.1:0",
		IncludeLoopback: true,
	})
	if err != nil {
		t.Skipf("udp listen unavailable: %v", err)
	}
	defer srv.Close()

	SetDefaultWebTransportServer(srv)
	defer ClearDefaultWebTransportServer(srv)

	// Normal direct peer inherits the default WT server and advertises an offer.
	p, err := New(nil, false)
	require.NoError(t, err)
	offer := p.RegisterWebTransport(func() {})
	require.NotNil(t, offer)
	require.NotEmpty(t, offer.URLs)
	require.Len(t, offer.Token, 64)
	require.Equal(t, srv.CertSHA256Base64(), offer.CertSHA256)
	require.False(t, p.HasWebTransport())
	require.NoError(t, p.Close())

	// Relay-only peer must never expose direct WebTransport.
	relayPeer, err := New(nil, true)
	require.NoError(t, err)
	require.Nil(t, relayPeer.RegisterWebTransport(func() {}))
	require.NoError(t, relayPeer.Close())

	// SB_DIRECT_WT=0 disables direct WebTransport even when default server is set.
	t.Setenv("SB_DIRECT_WT", "0")
	disabledPeer, err := New(nil, false)
	require.NoError(t, err)
	require.Nil(t, disabledPeer.RegisterWebTransport(func() {}))
	require.NoError(t, disabledPeer.Close())
}
