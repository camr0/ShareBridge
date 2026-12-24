package peer

import (
	"testing"

	"github.com/pion/webrtc/v4"
)

// stubEnv returns an environment lookup backed by the given map. Tests use this
// rather than the process environment so they are hermetic: an earlier version
// read the real environment, which meant running `go test` with SB_SCTP_CA_STEP
// set — a documented, supported setting — would fail the "no tuning by default"
// assertion, and the assertion also depended on test execution order.
func stubEnv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestApplySCTPTuningIsNoOpWithoutSettings(t *testing.T) {
	se := webrtc.SettingEngine{}
	if got := applySCTPTuning(&se, stubEnv(nil)); len(got) != 0 {
		t.Fatalf("expected no tuning with an empty environment, got %v", got)
	}
}

func TestApplySCTPTuningAppliesSettings(t *testing.T) {
	se := webrtc.SettingEngine{}
	got := applySCTPTuning(&se, stubEnv(map[string]string{
		"SB_SCTP_CA_STEP":      "32768",
		"SB_SCTP_MIN_CWND":     "262144",
		"SB_SCTP_RTO_MAX_MS":   "500",
		"SB_SCTP_FAST_RTX_WND": "65536",
	}))
	want := map[string]bool{
		"cwndCAStep=32768": true,
		"minCwnd=262144":   true,
		"rtoMax=500ms":     true,
		"fastRtxWnd=65536": true,
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d settings applied, got %d: %v", len(want), len(got), got)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected setting %q (applied: %v)", g, got)
		}
		delete(want, g)
	}
	for missing := range want {
		t.Errorf("setting %q was not applied", missing)
	}
}

func TestApplySCTPTuningIgnoresMalformedValues(t *testing.T) {
	se := webrtc.SettingEngine{}
	got := applySCTPTuning(&se, stubEnv(map[string]string{
		"SB_SCTP_CA_STEP":    "not-a-number",
		"SB_SCTP_RTO_MAX_MS": "-5",
		"SB_SCTP_MIN_CWND":   "",
	}))
	if len(got) != 0 {
		t.Fatalf("expected malformed and empty values to be ignored, got %v", got)
	}
}
