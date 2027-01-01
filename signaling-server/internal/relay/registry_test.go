package relay_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"sharebridge/server/internal/relay"
)

func TestRegistry_BrowserWaitsForAgentWithinPendingWindow(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		AccountID:    "acct-1",
		SessionCode:  "SHARE123",
		RelayAllowed: true,
		JTI:          "jti-1",
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	browserStatePeer, browserState, err := reg.BindBrowserSocket("sid-1", "jti-1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if browserStatePeer != nil {
		t.Error("expected nil peer, browser is first")
	}
	if browserState != relay.StatePendingBrowser {
		t.Errorf("expected StatePendingBrowser, got %v", browserState)
	}

	// Wait goroutine
	waitDone := make(chan *websocket.Conn, 1)
	go func() {
		peer, waitErr := reg.WaitForAgent("sid-1", now)
		if waitErr != nil {
			t.Error(waitErr)
		}
		waitDone <- peer
	}()

	agentStatePeer, agentState, err := reg.BindAgentSocket("sid-1", "agent-1", nil, now.Add(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if agentStatePeer != nil {
		t.Error("expected nil peer for agent")
	}
	if agentState != relay.StateActive {
		t.Errorf("expected StateActive, got %v", agentState)
	}
	if peer := <-waitDone; peer != nil {
		t.Error("expected nil peer from wait")
	}
}

func TestRegistry_AgentWaitsForBrowserWithinPendingWindow(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-2",
		AccountID:    "acct-1",
		SessionCode:  "SHARE456",
		AgentID:      "agent-1",
		RelayAllowed: true,
		JTI:          "jti-2",
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	agentStatePeer, agentState, err := reg.BindAgentSocket("sid-2", "agent-1", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if agentStatePeer != nil {
		t.Error("expected nil peer for agent")
	}
	if agentState != relay.StatePendingAgent {
		t.Errorf("expected StatePendingAgent, got %v", agentState)
	}

	// Wait goroutine
	waitDone := make(chan *websocket.Conn, 1)
	go func() {
		peer, waitErr := reg.WaitForBrowser("sid-2", now)
		if waitErr != nil {
			t.Error(waitErr)
		}
		waitDone <- peer
	}()

	browserStatePeer, browserState, err := reg.BindBrowserSocket("sid-2", "jti-2", nil, now.Add(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if browserStatePeer != nil {
		t.Error("expected nil peer for browser")
	}
	if browserState != relay.StateActive {
		t.Errorf("expected StateActive, got %v", browserState)
	}
	if peer := <-waitDone; peer != nil {
		t.Error("expected nil peer from wait")
	}
}

func TestRegistry_RejectsSpentJTIReplay(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		JTI:          "jti-1",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	_, _, err := reg.BindBrowserSocket("sid-1", "jti-1", nil, now)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = reg.BindBrowserSocket("sid-1", "jti-1", nil, now.Add(100*time.Millisecond))
	if err == nil {
		t.Error("expected error for replayed JTI")
	}
	if err != relay.ErrReplay {
		t.Errorf("expected ErrReplay, got %v", err)
	}
}

func TestRegistry_CloseSessionReturnsValues(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		AccountID:    "acct-42",
		JTI:          "jti-1",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	// Add some forwarded bytes
	reg.AddForwardedBytes("sid-1", 100)
	reg.AddForwardedBytes("sid-1", 250)

	accountID, bytes, err := reg.CloseSession("sid-1")
	if err != nil {
		t.Fatal(err)
	}
	if accountID != "acct-42" {
		t.Errorf("expected accountID 'acct-42', got %q", accountID)
	}
	if bytes != 350 {
		t.Errorf("expected bytes 350, got %d", bytes)
	}

	// Session should be removed
	_, err = reg.Get("sid-1")
	if err != relay.ErrUnknownSID {
		t.Errorf("expected ErrUnknownSID after close, got %v", err)
	}
}

func TestRegistry_CloseSessionRetainsSpentJTIUntilExpiry(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	expiresAt := now.Add(2 * time.Minute)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		JTI:          "jti-1",
		RelayAllowed: true,
		ExpiresAt:    expiresAt,
	}, now); err != nil {
		t.Fatal(err)
	}

	// Bind browser socket to mark JTI as spent
	_, _, err := reg.BindBrowserSocket("sid-1", "jti-1", nil, now)
	if err != nil {
		t.Fatal(err)
	}

	// Second bind with same JTI should fail (JTI is spent)
	_, _, err = reg.BindBrowserSocket("sid-1", "jti-1", nil, now)
	if err != relay.ErrReplay {
		t.Errorf("expected ErrReplay for second bind, got %v", err)
	}

	// Close the session; spent JTI must stay recorded until JWT expiry
	_, _, err = reg.CloseSession("sid-1")
	if err != nil {
		t.Fatal(err)
	}

	// Create a new session with same JTI (simulating replay after session close)
	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-2",
		JTI:          "jti-1", // same JTI
		RelayAllowed: true,
		ExpiresAt:    expiresAt.Add(time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	// Before expiry, replay must still be rejected
	_, _, err = reg.BindBrowserSocket("sid-2", "jti-1", nil, now.Add(30*time.Second))
	if err != relay.ErrReplay {
		t.Fatalf("expected ErrReplay for spent JTI after CloseSession before expiry, got %v", err)
	}

	// After expiry, CleanupExpired prunes the spent JTI
	afterExpiry := expiresAt.Add(time.Second)
	reg.CleanupExpired(afterExpiry)

	_, _, err = reg.BindBrowserSocket("sid-2", "jti-1", nil, afterExpiry)
	if err != nil {
		t.Fatalf("expected JTI to be reusable after expiry cleanup, got %v", err)
	}
}

func TestRegistry_RejectsForeignAndEmptyJTI(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		JTI:          "jti-1",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	if _, _, err := reg.BindBrowserSocket("sid-1", "", nil, now); err != relay.ErrUnknownSID {
		t.Fatalf("empty JTI error = %v, want ErrUnknownSID", err)
	}
	if _, _, err := reg.BindBrowserSocket("sid-1", "foreign-jti", nil, now); err != relay.ErrUnknownSID {
		t.Fatalf("foreign JTI error = %v, want ErrUnknownSID", err)
	}

	// Valid JTI should still bind cleanly (not blocked by rejected attempts).
	if _, _, err := reg.BindBrowserSocket("sid-1", "jti-1", nil, now); err != nil {
		t.Fatalf("expected valid JTI to bind, got %v", err)
	}
}

func TestRegistry_WaitForPeerDoesNotTearDownActiveSessionOnTimeoutRace(t *testing.T) {
	now := time.Now()
	reg := relay.NewRegistry(0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-race",
		AgentID:      "agent-1",
		JTI:          "jti-race",
		RelayAllowed: true,
		ExpiresAt:    now.Add(time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	if _, state, err := reg.BindBrowserSocket("sid-race", "jti-race", nil, now); err != nil || state != relay.StatePendingBrowser {
		t.Fatalf("browser bind = state %q, err %v; want pending_browser", state, err)
	}
	if _, state, err := reg.BindAgentSocket("sid-race", "agent-1", nil, now); err != nil || state != relay.StateActive {
		t.Fatalf("agent bind = state %q, err %v; want active", state, err)
	}

	// Even with a 0-length pending window so the timer is immediately expired,
	// waitForPeer must see the session is active/ready and leave it intact.
	for range 50 {
		if _, err := reg.WaitForAgent("sid-race", now); err != nil {
			t.Fatalf("WaitForAgent returned error for active session: %v", err)
		}
		if _, err := reg.Get("sid-race"); err != nil {
			t.Fatalf("active session was torn down by WaitForAgent: %v", err)
		}
	}
}

func TestRegistry_CloseSessionUnknownSID(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)

	_, _, err := reg.CloseSession("nonexistent")
	if err != relay.ErrUnknownSID {
		t.Errorf("expected ErrUnknownSID, got %v", err)
	}
}

func TestRegistry_AddForwardedBytesAccumulates(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-1",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	// Multiple additions should accumulate
	reg.AddForwardedBytes("sid-1", 100)
	reg.AddForwardedBytes("sid-1", 200)
	reg.AddForwardedBytes("sid-1", 300)

	_, bytes, err := reg.CloseSession("sid-1")
	if err != nil {
		t.Fatal(err)
	}
	if bytes != 600 {
		t.Errorf("expected accumulated bytes 600, got %d", bytes)
	}
}

func TestRegistry_AddForwardedBytesUnknownSID(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)

	// Should not panic or error for unknown SID
	reg.AddForwardedBytes("nonexistent", 100)
}

func TestRegistry_CleanupExpiredRemovesSessionAndSpentJTI(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-expired",
		JTI:          "jti-expired",
		RelayAllowed: true,
		ExpiresAt:    now.Add(100 * time.Millisecond),
	}, now); err != nil {
		t.Fatal(err)
	}

	_, _, err := reg.BindBrowserSocket("sid-expired", "jti-expired", nil, now)
	if err != nil {
		t.Fatal(err)
	}

	reg.CleanupExpired(now.Add(time.Second))

	_, err = reg.Get("sid-expired")
	if err != relay.ErrUnknownSID {
		t.Fatalf("expected ErrUnknownSID after cleanup, got %v", err)
	}

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-new",
		JTI:          "jti-expired",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	_, _, err = reg.BindBrowserSocket("sid-new", "jti-expired", nil, now)
	if err != nil {
		t.Fatalf("expected cleaned JTI to be reusable, got %v", err)
	}
}

func TestRegistry_CleanupExpiredKeepsActiveRelaySession(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-active",
		JTI:          "jti-active",
		AgentID:      "agent-1",
		RelayAllowed: true,
		ExpiresAt:    now.Add(100 * time.Millisecond),
	}, now); err != nil {
		t.Fatal(err)
	}

	if _, state, err := reg.BindAgentSocket("sid-active", "agent-1", nil, now); err != nil || state != relay.StatePendingAgent {
		t.Fatalf("agent bind = state %q, err %v; want pending agent", state, err)
	}
	if _, state, err := reg.BindBrowserSocket("sid-active", "jti-active", nil, now); err != nil || state != relay.StateActive {
		t.Fatalf("browser bind = state %q, err %v; want active", state, err)
	}

	reg.CleanupExpired(now.Add(time.Second))

	if _, err := reg.Get("sid-active"); err != nil {
		t.Fatalf("active relay session was removed at JWT expiry: %v", err)
	}
}

func TestRegistry_RejectsAgentTokenReplay(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-agent-replay",
		AgentID:      "agent-1",
		JTI:          "jti-agent-replay",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	firstConn := &websocket.Conn{}
	secondConn := &websocket.Conn{}

	if _, state, err := reg.BindAgentSocket("sid-agent-replay", "agent-1", firstConn, now); err != nil || state != relay.StatePendingAgent {
		t.Fatalf("first agent bind = state %q, err %v; want pending_agent", state, err)
	}
	if _, _, err := reg.BindAgentSocket("sid-agent-replay", "agent-1", secondConn, now.Add(time.Second)); err != relay.ErrReplay {
		t.Fatalf("replayed agent bind while pending = %v, want ErrReplay", err)
	}

	peer, state, err := reg.BindBrowserSocket("sid-agent-replay", "jti-agent-replay", nil, now.Add(2*time.Second))
	if err != nil || state != relay.StateActive {
		t.Fatalf("browser bind = state %q, err %v; want active", state, err)
	}
	if peer != firstConn {
		t.Fatalf("expected original agent socket to remain bound after replay attempt")
	}

	if _, _, err := reg.BindAgentSocket("sid-agent-replay", "agent-1", secondConn, now.Add(3*time.Second)); err != relay.ErrReplay {
		t.Fatalf("replayed agent bind while active = %v, want ErrReplay", err)
	}
}

func TestRegistry_ConcurrentAgentBindAllowsSingleOwner(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)

	if err := reg.CreatePendingSession(relay.PendingSession{
		SID:          "sid-concurrent-agent",
		AgentID:      "agent-1",
		JTI:          "jti-concurrent-agent",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}

	const attempts = 16
	var (
		wg       sync.WaitGroup
		accepted atomic.Int64
		replayed atomic.Int64
	)
	wg.Add(attempts)
	for range attempts {
		go func() {
			defer wg.Done()
			_, _, err := reg.BindAgentSocket("sid-concurrent-agent", "agent-1", &websocket.Conn{}, now)
			switch err {
			case nil:
				accepted.Add(1)
			case relay.ErrReplay:
				replayed.Add(1)
			default:
				t.Errorf("unexpected bind error: %v", err)
			}
		}()
	}
	wg.Wait()

	if accepted.Load() != 1 || replayed.Load() != attempts-1 {
		t.Fatalf("accepted=%d replayed=%d, want 1 and %d", accepted.Load(), replayed.Load(), attempts-1)
	}
}

func TestRegistry_ConcurrentSessionsShareQuotaAllowance(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)

	const limit = int64(1000)
	for _, sid := range []string{"sid-q1", "sid-q2"} {
		if err := reg.TryCreatePendingSession(relay.PendingSession{
			SID:          sid,
			AccountID:    "acct-quota",
			AgentID:      "agent-1",
			JTI:          "jti-" + sid,
			RelayAllowed: true,
			ExpiresAt:    now.Add(2 * time.Minute),
		}, limit, 0, periodEnd, now); err != nil {
			t.Fatalf("TryCreatePendingSession(%s) failed: %v", sid, err)
		}
	}

	var (
		wg    sync.WaitGroup
		total atomic.Int64
	)
	for _, sid := range []string{"sid-q1", "sid-q2"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for range 200 {
				if err := reg.TryAddForwardedBytes(id, 10); err == nil {
					total.Add(10)
				} else if err != relay.ErrQuotaExceeded {
					t.Errorf("unexpected error: %v", err)
					return
				}
			}
		}(sid)
	}
	wg.Wait()

	if total.Load() != limit {
		t.Fatalf("total forwarded = %d, want exactly %d", total.Load(), limit)
	}

	// Admission must reject a new session while in-flight bytes exhaust the quota.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:          "sid-q3",
		AccountID:    "acct-quota",
		AgentID:      "agent-1",
		JTI:          "jti-q3",
		RelayAllowed: true,
		ExpiresAt:    now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded while in-flight exhausted quota, got %v", err)
	}
}

func TestRegistry_FlushingBytesBlockAdmissionUntilFlushCompletes(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)

	const limit = int64(500)
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-flush-1",
		AccountID: "acct-flush",
		JTI:       "jti-flush-1",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.TryAddForwardedBytes("sid-flush-1", 500); err != nil {
		t.Fatal(err)
	}

	acctID, bytes, err := reg.CloseSessionForFlush("sid-flush-1")
	if err != nil || acctID != "acct-flush" || bytes != 500 {
		t.Fatalf("CloseSessionForFlush = (%q, %d, %v), want (acct-flush, 500, nil)", acctID, bytes, err)
	}

	// Even before FinishFlush runs and while DB still reports 0, quota stays exhausted.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-flush-2",
		AccountID: "acct-flush",
		JTI:       "jti-flush-2",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded during flush window, got %v", err)
	}

	// Applied flush persists bytes without double-counting them.
	reg.FinishFlush(acctID, bytes, 500, periodEnd, true)
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-flush-3",
		AccountID: "acct-flush",
		JTI:       "jti-flush-3",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded after applied flush with stale DB read, got %v", err)
	}

	// A new quota period resets tracked persisted usage.
	newPeriodEnd := periodEnd.Add(30 * 24 * time.Hour)
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-flush-4",
		AccountID: "acct-flush",
		JTI:       "jti-flush-4",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, newPeriodEnd, now); err != nil {
		t.Fatalf("expected admission after quota period rollover, got %v", err)
	}
}

func TestRegistry_FinishFlushAndConcurrentSyncSamePeriodDoNotDoubleCount(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)
	const limit = int64(1000)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-a",
		AccountID: "acct-dc",
		JTI:       "jti-a",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.TryAddForwardedBytes("sid-a", 500); err != nil {
		t.Fatal(err)
	}
	acctID, flushed, err := reg.CloseSessionForFlush("sid-a")
	if err != nil || flushed != 500 {
		t.Fatalf("CloseSessionForFlush = (%q, %d, %v), want (acct-dc, 500, nil)", acctID, flushed, err)
	}

	// Concurrent admission reads DB after A's commit (500) before FinishFlush runs.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-b",
		AccountID: "acct-dc",
		JTI:       "jti-b",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 500, periodEnd, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded while 500 persisted + 500 flushing, got %v", err)
	}

	// FinishFlush reports post-commit (500, periodEnd) and must not double-count to 1000.
	reg.FinishFlush(acctID, flushed, 500, periodEnd, true)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-c",
		AccountID: "acct-dc",
		JTI:       "jti-c",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 500, periodEnd, now); err != nil {
		t.Fatalf("expected admission with 500 remaining quota, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-c", 500); err != nil {
		t.Fatalf("expected to forward remaining 500 bytes, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-c", 1); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded at 1000, got %v", err)
	}
}

func TestRegistry_FinishFlushAcrossPeriodRolloverDoesNotDoubleCount(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	period1 := now.Add(time.Minute)
	period2 := period1.Add(30 * 24 * time.Hour)
	const limit = int64(1000)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-roll-a",
		AccountID: "acct-roll",
		JTI:       "jti-roll-a",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 400, period1, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.TryAddForwardedBytes("sid-roll-a", 500); err != nil {
		t.Fatal(err)
	}
	acctID, flushed, err := reg.CloseSessionForFlush("sid-roll-a")
	if err != nil || flushed != 500 {
		t.Fatalf("CloseSessionForFlush = (%q, %d, %v), want (acct-roll, 500, nil)", acctID, flushed, err)
	}

	// Concurrent admission observes the rolled-over period2 with 500 persisted bytes.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-roll-b",
		AccountID: "acct-roll",
		JTI:       "jti-roll-b",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 500, period2, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded while 500 persisted + 500 flushing, got %v", err)
	}

	// A's flush committed into period2 with 500 bytes; must not double-count to 1000.
	reg.FinishFlush(acctID, flushed, 500, period2, true)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-roll-c",
		AccountID: "acct-roll",
		JTI:       "jti-roll-c",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 500, period2, now); err != nil {
		t.Fatalf("expected admission with 500 remaining in period2, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-roll-c", 500); err != nil {
		t.Fatalf("expected to forward remaining 500 bytes in period2, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-roll-c", 1); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded at 1000 in period2, got %v", err)
	}

	// A stale flush completing with period1 must not overwrite period2.
	reg.FinishFlush(acctID, 100, 100, period1, true)
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-roll-d",
		AccountID: "acct-roll",
		JTI:       "jti-roll-d",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, period2, now); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected stale period1 flush to be ignored, got %v", err)
	}
}

func TestRegistry_FinishFlushOutOfOrderTakesMaxPersistedAndZeroesFlushing(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)
	const limit = int64(1000)

	for _, s := range []struct {
		sid   string
		bytes int64
	}{
		{"sid-ooo-a", 300},
		{"sid-ooo-b", 200},
	} {
		if err := reg.TryCreatePendingSession(relay.PendingSession{
			SID:       s.sid,
			AccountID: "acct-ooo",
			JTI:       "jti-" + s.sid,
			ExpiresAt: now.Add(2 * time.Minute),
		}, limit, 0, periodEnd, now); err != nil {
			t.Fatal(err)
		}
		if err := reg.TryAddForwardedBytes(s.sid, s.bytes); err != nil {
			t.Fatal(err)
		}
		if _, _, err := reg.CloseSessionForFlush(s.sid); err != nil {
			t.Fatal(err)
		}
	}

	// Flush B commits second (persisted=500) but finishes before Flush A (persisted=300).
	reg.FinishFlush("acct-ooo", 200, 500, periodEnd, true)
	reg.FinishFlush("acct-ooo", 300, 300, periodEnd, true)

	// persistedBytes must stay 500 and flushingBytes must be 0, leaving exactly 500 bytes.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-ooo-c",
		AccountID: "acct-ooo",
		JTI:       "jti-ooo-c",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != nil {
		t.Fatalf("expected admission with 500 remaining quota, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-ooo-c", 500); err != nil {
		t.Fatalf("expected to forward remaining 500 bytes, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-ooo-c", 1); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded at 1000, got %v", err)
	}
}

func TestRegistry_FinishFlushFailedDBWriteDecrementsFlushingOnly(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	periodEnd := now.Add(30 * 24 * time.Hour)
	const limit = int64(500)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-fail-1",
		AccountID: "acct-fail",
		JTI:       "jti-fail-1",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 200, periodEnd, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.TryAddForwardedBytes("sid-fail-1", 300); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.CloseSessionForFlush("sid-fail-1"); err != nil {
		t.Fatal(err)
	}

	// Failed DB write clears flushingBytes (300 -> 0) and keeps persistedBytes at 200.
	reg.FinishFlush("acct-fail", 300, 999, periodEnd, false)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-fail-2",
		AccountID: "acct-fail",
		JTI:       "jti-fail-2",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, 0, periodEnd, now); err != nil {
		t.Fatalf("expected admission with 300 remaining quota after failed flush, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-fail-2", 300); err != nil {
		t.Fatalf("expected to forward remaining 300 bytes, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-fail-2", 1); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded at 500, got %v", err)
	}
}

func TestRegistry_ExpiredPeriodAllowsAdmissionWhenPersistedEqualsLimit(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	reg.SetClock(func() time.Time { return now })
	expiredEnd := now.Add(-time.Hour)
	const limit = int64(1000)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-exp-admit",
		AccountID: "acct-exp-admit",
		JTI:       "jti-exp-admit",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, limit, expiredEnd, now); err != nil {
		t.Fatalf("expected admission when periodEnd is in the past, got %v", err)
	}

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-exp-exact",
		AccountID: "acct-exp-exact",
		JTI:       "jti-exp-exact",
		ExpiresAt: now.Add(2 * time.Minute),
	}, limit, limit, now, now); err != nil {
		t.Fatalf("expected admission when now equals periodEnd, got %v", err)
	}
}

func TestRegistry_TryAddForwardedBytesRollsOverExpiredPeriod(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	reg.SetClock(func() time.Time { return now })
	period1 := now.Add(time.Minute)
	const limit = int64(1000)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-exp-fwd",
		AccountID: "acct-exp-fwd",
		JTI:       "jti-exp-fwd",
		ExpiresAt: now.Add(5 * time.Minute),
	}, limit, 900, period1, now); err != nil {
		t.Fatal(err)
	}

	// Before expiry, 200 bytes exceeds 900/1000.
	if err := reg.TryAddForwardedBytes("sid-exp-fwd", 200); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded before periodEnd, got %v", err)
	}

	// Advance clock to period1: expired persistedBytes (900) must not block 200 bytes.
	now = period1
	if err := reg.TryAddForwardedBytes("sid-exp-fwd", 200); err != nil {
		t.Fatalf("expected TryAddForwardedBytes to succeed after period rollover, got %v", err)
	}

	// In-flight bytes (200) must still be enforced against the limit (1000).
	if err := reg.TryAddForwardedBytes("sid-exp-fwd", 801); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded when in-flight exceeds limit, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-exp-fwd", 800); err != nil {
		t.Fatalf("expected remaining 800 in-flight bytes to succeed, got %v", err)
	}
}

func TestRegistry_LateFinishFlushWithExpiredPeriodDoesNotResurrectPersistedBytes(t *testing.T) {
	reg := relay.NewRegistry(2 * time.Second)
	now := time.Unix(1_800_000_000, 0)
	reg.SetClock(func() time.Time { return now })
	period1 := now.Add(time.Minute)
	const limit = int64(1000)

	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-late-1",
		AccountID: "acct-late",
		JTI:       "jti-late-1",
		ExpiresAt: now.Add(5 * time.Minute),
	}, limit, 800, period1, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.TryAddForwardedBytes("sid-late-1", 100); err != nil {
		t.Fatal(err)
	}
	acctID, flushed, err := reg.CloseSessionForFlush("sid-late-1")
	if err != nil || flushed != 100 {
		t.Fatalf("CloseSessionForFlush = (%q, %d, %v), want (acct-late, 100, nil)", acctID, flushed, err)
	}

	// Period expires before the flush finishes.
	now = period1.Add(time.Second)

	// Late flush finishes carrying expired period1 with persistedBytes=900.
	reg.FinishFlush(acctID, flushed, 900, period1, true)

	// Must not resurrect 900 bytes from expired period1: a full 1000 bytes must be available.
	if err := reg.TryCreatePendingSession(relay.PendingSession{
		SID:       "sid-late-2",
		AccountID: "acct-late",
		JTI:       "jti-late-2",
		ExpiresAt: now.Add(5 * time.Minute),
	}, limit, 900, period1, now); err != nil {
		t.Fatalf("expected admission after late expired flush, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-late-2", 1000); err != nil {
		t.Fatalf("expected full 1000 bytes in fresh period, got %v", err)
	}
	if err := reg.TryAddForwardedBytes("sid-late-2", 1); err != relay.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded at 1000, got %v", err)
	}
}
