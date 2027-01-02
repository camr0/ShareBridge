package peer

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

// --- SCTP congestion-control tuning (opt-in, env-driven) ---
//
// pion initialises ssthresh to the peer's receiver window and grows the
// congestion window by one MTU per RTT during congestion avoidance. At a 100 ms
// RTT that is roughly 12 KB/s, so climbing to an 800 KB bandwidth-delay product
// takes ~66 seconds; any transfer shorter than that is ramp-limited rather than
// link-limited. SB_SCTP_CA_STEP raises the per-RTT step.
//
// Measured in agent/cmd/benchdirect: at a 64 Mbps / 100 ms / 800 KB-queue link
// the CA step alone lifted a 300 MB transfer from 27.5 to 37.2 Mbps and lifted the
// 8 MiB case from 8.4 to 20.8 Mbps. See docs/superpowers/spikes/.

var logSCTPTuningOnce sync.Once

// sctpEnvUint reads an unsigned integer setting via the supplied lookup, so that
// tests can pass a hermetic environment instead of depending on the process's.
func sctpEnvUint(getenv func(string) string, name string) uint32 {
	v := getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		log.Printf("peer: ignoring %s=%q: %v", name, v, err)
		return 0
	}
	return uint32(n)
}

// applySCTPTuning overlays pion's SCTP parameters from the given environment
// lookup and returns a human-readable list of what it applied. Production passes
// os.Getenv; tests pass a stub so they are independent of the ambient environment
// and of test execution order.
func applySCTPTuning(se *webrtc.SettingEngine, getenv func(string) string) []string {
	var applied []string
	if v := sctpEnvUint(getenv, "SB_SCTP_CA_STEP"); v > 0 {
		se.SetSCTPCwndCAStep(v)
		applied = append(applied, fmt.Sprintf("cwndCAStep=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MIN_CWND"); v > 0 {
		se.SetSCTPMinCwnd(v)
		applied = append(applied, fmt.Sprintf("minCwnd=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_FAST_RTX_WND"); v > 0 {
		se.SetSCTPFastRtxWnd(v)
		applied = append(applied, fmt.Sprintf("fastRtxWnd=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MAX_RX_BUF"); v > 0 {
		se.SetSCTPMaxReceiveBufferSize(v)
		applied = append(applied, fmt.Sprintf("maxRxBuf=%d", v))
	}
	if v := sctpEnvUint(getenv, "SB_SCTP_MAX_MSG"); v > 0 {
		se.SetSCTPMaxMessageSize(v)
		applied = append(applied, fmt.Sprintf("maxMsg=%d", v))
	}
	if raw := getenv("SB_SCTP_RTO_MAX_MS"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n > 0 {
			se.SetSCTPRTOMax(time.Duration(n) * time.Millisecond)
			applied = append(applied, fmt.Sprintf("rtoMax=%dms", n))
		} else {
			log.Printf("peer: ignoring SB_SCTP_RTO_MAX_MS=%q", raw)
		}
	}
	if raw := getenv("SB_SCTP_RTO_MIN_MS"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n > 0 {
			se.SetSCTPRTOMin(time.Duration(n) * time.Millisecond)
			applied = append(applied, fmt.Sprintf("rtoMin=%dms", n))
		} else if raw != "0" {
			log.Printf("peer: ignoring SB_SCTP_RTO_MIN_MS=%q", raw)
		}
	}
	return applied
}

// defaultSCTPRTOMin matches Chrome's own ~300-400ms SCTP RTO floor instead of
// pion/sctp's conservative 1s default, cutting isolated WAN RTO stalls by ~3x
// without risking spurious timeouts.
const defaultSCTPRTOMin = 350 * time.Millisecond

// newPeerConnectionWithOptions builds a PeerConnection with configured SCTP
// tuning, ICE interface filtering, and optional adaptive UDP pacing.
func newPeerConnectionWithOptions(config webrtc.Configuration, pacer *UDPPacer, opts NewOptions, caStep uint32) (*webrtc.PeerConnection, error) {
	se := webrtc.SettingEngine{}
	if os.Getenv("SB_SCTP_RTO_MIN_MS") != "0" {
		se.SetSCTPRTOMin(defaultSCTPRTOMin)
	}
	applied := applySCTPTuning(&se, os.Getenv)
	if caStep > 0 {
		se.SetSCTPCwndCAStep(caStep)
	}
	if len(applied) > 0 {
		logSCTPTuningOnce.Do(func() {
			log.Printf("peer: enabling custom SCTP tuning: %v", applied)
		})
	}
	if opts.IncludeLoopback || os.Getenv("SB_ICE_INCLUDE_LOOPBACK") == "1" {
		se.SetIncludeLoopbackCandidate(true)
	} else {
		se.SetInterfaceFilter(shouldKeepICEInterface)
	}
	if pacer != nil {
		if pnet, err := NewPacedNet(pacer); err == nil {
			se.SetNet(pnet)
		}
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	return api.NewPeerConnection(config)
}
