package peer

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/ipv4"
)

func TestPacedNetMulticastTTL(t *testing.T) {
	n, err := NewPacedNet(NewUDPPacer(PacerConfig{}))
	require.NoError(t, err)
	conn, err := n.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251)})
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, ipv4.NewPacketConn(conn).SetMulticastTTL(255))
}

func TestUDPPacerUnlimitedOnLANAndAdaptsOnWAN(t *testing.T) {
	p := NewUDPPacer(PacerConfig{})
	// LAN (<10ms RTT) stays unlimited.
	p.Activate(2*time.Millisecond, 0)
	require.Equal(t, 0.0, p.CurrentMbps())
	now := time.Now()
	p.OnAck(10*1024*1024, now.Add(100*time.Millisecond))
	require.Equal(t, 0.0, p.CurrentMbps())

	// WAN (70ms RTT) starts at MinMbps and tracks delivery rate smoothly.
	p.Activate(70*time.Millisecond, 0)
	require.InDelta(t, 24.0, p.CurrentMbps(), 0.01)

	// Simulate steady 200 Mbps payload delivery (25 MB/s = 2.5 MB per 100ms),
	// which corresponds to ~234 Mbps wire (200 * 1.17).
	base := time.Now()
	for i := 1; i <= 7; i++ {
		p.OnAck(int64(i)*2500000, base.Add(time.Duration(i)*100*time.Millisecond))
	}
	// In steady state, wire pacing rate stays within the BBR 0.85x..1.15x cycle around 234 Mbps (~199..269 Mbps).
	mbps := p.CurrentMbps()
	require.GreaterOrEqual(t, mbps, 195.0)
	require.LessOrEqual(t, mbps, 275.0)

	// A transient 700ms ack pause (e.g. single stripe drop or browser GC) must NOT
	// erase the bottleneck bandwidth filter and collapse all stripes.
	p.OnAck(7*2500000+200000, base.Add(1400*time.Millisecond))
	require.GreaterOrEqual(t, p.CurrentMbps(), 195.0)

	// Small packets (<200B) never block even when active.
	start := time.Now()
	p.Wait(64)
	require.Less(t, time.Since(start), 5*time.Millisecond)

	p.Deactivate()
}

func TestAdaptiveCAStepByRTTAndOverride(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	require.Equal(t, uint32(0), adaptiveCAStep(2*time.Millisecond, emptyEnv))
	require.Equal(t, uint32(4096), adaptiveCAStep(12*time.Millisecond, emptyEnv))
	require.Equal(t, uint32(32768), adaptiveCAStep(70*time.Millisecond, emptyEnv))

	overrideEnv := func(k string) string {
		if k == "SB_SCTP_CA_STEP" {
			return "16384"
		}
		return ""
	}
	require.Equal(t, uint32(16384), adaptiveCAStep(2*time.Millisecond, overrideEnv))
}

func TestICEInterfaceFilter(t *testing.T) {
	t.Setenv("SB_ICE_FILTER", "")
	require.True(t, shouldKeepICEInterface("en0"))
	require.True(t, shouldKeepICEInterface("eth0"))
	require.False(t, shouldKeepICEInterface("docker0"))
	require.False(t, shouldKeepICEInterface("br-a1b2c3d4"))
	require.False(t, shouldKeepICEInterface("veth1234"))

	t.Setenv("SB_ICE_FILTER", "0")
	require.True(t, shouldKeepICEInterface("docker0"))
}

func TestUDPPacerWANCeiling(t *testing.T) {
	for _, ceiling := range []float64{12, 252} {
		p := NewUDPPacer(PacerConfig{HighRTTMaxMbps: ceiling})
		p.Activate(70*time.Millisecond, 0)
		require.Positive(t, p.CurrentMbps())
		require.LessOrEqual(t, p.CurrentMbps(), ceiling)
		base := time.Now()
		for i := 1; i <= 16; i++ {
			p.OnAck(int64(i)*8000000, base.Add(time.Duration(i)*100*time.Millisecond))
			require.Equal(t, ceiling, p.CurrentMbps())
		}
		p.Deactivate()
		p.Activate(2*time.Millisecond, 0)
		require.Zero(t, p.CurrentMbps())
	}
}

func TestHighRTTPacingHintAppliesOnlyDuringStartup(t *testing.T) {
	p := NewUDPPacer(PacerConfig{HighRTTMaxMbps: 252})
	p.Activate(12*time.Millisecond, 0)
	require.Equal(t, 24.0, p.CurrentMbps())
	p.OnAck(8_000_000, time.Now().Add(100*time.Millisecond))
	require.Greater(t, p.CurrentMbps(), 252.0)

	p.Activate(30*time.Millisecond, 0)
	require.Equal(t, 84.0, p.CurrentMbps())
	base := time.Now()
	for i := 1; i <= 6; i++ {
		p.OnAck(int64(i)*1000, base.Add(time.Duration(i)*100*time.Millisecond))
	}
	require.Equal(t, 24.0, p.CurrentMbps())
	p.OnAck(7000, base.Add(4*time.Second))
	require.Equal(t, 24.0, p.CurrentMbps())
}
