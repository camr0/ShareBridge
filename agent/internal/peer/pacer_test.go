package peer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUDPPacerUnlimitedOnLANAndAdaptsOnWAN(t *testing.T) {
	p := NewUDPPacer(PacerConfig{})
	// LAN (<10ms RTT) stays unlimited.
	p.Activate(2 * time.Millisecond)
	require.Equal(t, 0.0, p.CurrentMbps())
	now := time.Now()
	p.OnAck(10*1024*1024, now.Add(100*time.Millisecond))
	require.Equal(t, 0.0, p.CurrentMbps())

	// WAN (70ms RTT) starts at MinMbps and tracks delivery rate smoothly.
	p.Activate(70 * time.Millisecond)
	require.InDelta(t, 12.0, p.CurrentMbps(), 0.01)

	// Simulate steady 200 Mbps delivery (25 MB/s = 2.5 MB per 100ms).
	base := time.Now()
	for i := 1; i <= 6; i++ {
		p.OnAck(int64(i)*2500000, base.Add(time.Duration(i)*100*time.Millisecond))
	}
	// In steady state, pacing rate should be near steadyGain (1.12x) * 200 Mbps (~224 Mbps, or probe ~254 Mbps).
	mbps := p.CurrentMbps()
	require.GreaterOrEqual(t, mbps, 210.0)
	require.LessOrEqual(t, mbps, 265.0)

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
