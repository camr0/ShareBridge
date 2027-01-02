// signaling-server/internal/hub/hub_test.go
package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupTestServer creates a test WebSocket server that accepts connections
func setupTestServer(t *testing.T) (*httptest.Server, chan *websocket.Conn) {
	connChan := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		require.NoError(t, err)
		connChan <- conn
	}))
	return server, connChan
}

// dialTestClient connects to the test server and returns the client connection
func dialTestClient(t *testing.T, server *httptest.Server) *websocket.Conn {
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	require.NoError(t, err)
	return conn
}

func newTestWebSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()

	server, connChan := setupTestServer(t)
	t.Cleanup(server.Close)

	clientConn := dialTestClient(t, server)
	serverConn := <-connChan
	return clientConn, serverConn
}

func TestNewHub(t *testing.T) {
	h := New()
	assert.NotNil(t, h)
	assert.NotNil(t, h.agents)
	assert.NotNil(t, h.codes)
	assert.NotNil(t, h.pairs)
}

func TestRegisterAndUnregisterAgent(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-123"

	// Initially not connected
	assert.False(t, h.AgentConnected(apiKey))

	// Dial and get server-side conn
	_ = dialTestClient(t, server)
	agentConn := <-connChan

	// Register agent
	h.RegisterAgent(apiKey, agentConn)
	assert.True(t, h.AgentConnected(apiKey))

	// Unregister agent
	h.UnregisterAgent(apiKey, agentConn)
	assert.False(t, h.AgentConnected(apiKey))

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestRegisterCodeAndGetAgentConn(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-456"
	code := "ABC123"

	// Register code before agent is connected - should return nil
	h.RegisterCode(code, apiKey)

	// GetAgentConn should fail because agent not connected
	conn, ok := h.GetAgentConn(code)
	assert.False(t, ok)
	assert.Nil(t, conn)

	// Now connect the agent
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)

	// GetAgentConn should now succeed
	conn, ok = h.GetAgentConn(code)
	assert.True(t, ok)
	assert.Equal(t, agentConn, conn)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestGetAgentConn_UnknownCode(t *testing.T) {
	h := New()

	// Unknown code should return nil, false
	conn, ok := h.GetAgentConn("UNKNOWN-CODE")
	assert.False(t, ok)
	assert.Nil(t, conn)
}

func TestGetAgentConn_AgentDisconnected(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-789"
	code := "DEF456"

	// Connect and register agent
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)
	h.RegisterCode(code, apiKey)

	// Verify connection works
	conn, ok := h.GetAgentConn(code)
	assert.True(t, ok)
	assert.NotNil(t, conn)

	// Unregister agent (simulates disconnect)
	h.UnregisterAgent(apiKey, agentConn)

	// GetAgentConn should now fail even though code is still registered
	conn, ok = h.GetAgentConn(code)
	assert.False(t, ok)
	assert.Nil(t, conn)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestPairSession(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-pair"
	code := "PAIR123"

	// Connect agent
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)
	h.RegisterCode(code, apiKey)

	// Connect browser
	browserClient := dialTestClient(t, server)
	browserServerConn := <-connChan

	// Pair session
	err := h.PairSession(code, "browser-id", apiKey, browserServerConn)
	require.NoError(t, err)

	// Unpair
	h.UnpairSession(code, browserServerConn)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserClient.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserServerConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestPairSession_UnknownCode(t *testing.T) {
	h := New()

	// Try to pair with unregistered code
	err := h.PairSession("UNKNOWN-CODE", "browser-id", "unknown-key", nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "code not registered")
}

func TestPairSession_AgentNotConnected(t *testing.T) {
	h := New()
	apiKey := "test-api-key-no-agent"
	code := "NOAGENT123"

	// Register code but don't connect agent
	h.RegisterCode(code, apiKey)

	// Try to pair
	err := h.PairSession(code, "browser-id", apiKey, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "agent not connected")
}

func TestMultipleCodesPerApiKey(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-multi"
	code1 := "CODE1"
	code2 := "CODE2"
	code3 := "CODE3"

	// Connect agent
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)

	// Register multiple codes for same API key
	h.RegisterCode(code1, apiKey)
	h.RegisterCode(code2, apiKey)
	h.RegisterCode(code3, apiKey)

	// All codes should resolve to the same agent connection
	conn1, ok1 := h.GetAgentConn(code1)
	conn2, ok2 := h.GetAgentConn(code2)
	conn3, ok3 := h.GetAgentConn(code3)

	assert.True(t, ok1)
	assert.True(t, ok2)
	assert.True(t, ok3)
	assert.Equal(t, agentConn, conn1)
	assert.Equal(t, agentConn, conn2)
	assert.Equal(t, agentConn, conn3)
	assert.Equal(t, conn1, conn2)
	assert.Equal(t, conn2, conn3)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestUnpairSession(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-unpair"
	code := "UNPAIR123"

	// Setup: connect agent and pair
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)
	h.RegisterCode(code, apiKey)

	browserClient := dialTestClient(t, server)
	browserServerConn := <-connChan

	err := h.PairSession(code, "browser-id", apiKey, browserServerConn)
	require.NoError(t, err)

	// Unpair
	h.UnpairSession(code, browserServerConn)
	assert.Empty(t, h.pairs)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserClient.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserServerConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestUnpairSession_ReplacementPairSurvivesOldCleanup(t *testing.T) {
	h := New()
	apiKey := "test-api-key-replacement"
	code := "REPLACE123"

	agentConn := new(websocket.Conn)
	originalBrowserConn := new(websocket.Conn)
	replacementBrowserConn := new(websocket.Conn)

	h.RegisterAgent(apiKey, agentConn)
	h.RegisterCode(code, apiKey)

	require.NoError(t, h.PairSession(code, "original-id", apiKey, originalBrowserConn))
	require.NoError(t, h.PairSession(code, "replacement-id", apiKey, replacementBrowserConn))

	h.UnpairSession(code, originalBrowserConn)

	h.mu.RLock()
	sessionPair := h.pairs[code]
	h.mu.RUnlock()

	require.NotNil(t, sessionPair)
	assert.Equal(t, replacementBrowserConn, sessionPair.browserConn)
}

func TestHubUnregisterCodeClosesPairedBrowser(t *testing.T) {
	h := New()
	ctx := context.Background()
	agentConn, agentServer := newTestWebSocketPair(t)
	browserConn, browserServer := newTestWebSocketPair(t)
	defer agentConn.CloseNow()
	defer agentServer.CloseNow()
	defer browserConn.CloseNow()
	defer browserServer.CloseNow()

	h.RegisterAgent("api-key-1", agentConn)
	h.RegisterCode("IMMICHKEY1", "api-key-1")
	require.NoError(t, h.PairSession("IMMICHKEY1", "browser-id", "api-key-1", browserConn))

	start := time.Now()
	h.UnregisterCode(ctx, "IMMICHKEY1", "api-key-1", "share has been removed")
	require.Less(t, time.Since(start), 500*time.Millisecond)

	_, ok := h.GetAgentConn("IMMICHKEY1")
	require.False(t, ok)

	_, raw, err := browserServer.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), "share has been removed")
}

func TestAuthFailureCountersAreSeparate(t *testing.T) {
	h := New()
	connID := "conn-mixed-auth"
	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share", "owner")
	require.NoError(t, h.PairSession("share", connID, "owner", new(websocket.Conn)))

	require.Equal(t, 1, h.IncrementImmichAuthFailure("owner", agentConn, connID))
	require.Equal(t, 2, h.IncrementImmichAuthFailure("owner", agentConn, connID))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, connID))
	require.Equal(t, 3, h.IncrementImmichAuthFailure("owner", agentConn, connID))
	require.Equal(t, 2, h.IncrementAuthFailure("owner", agentConn, connID))
}

func TestSendToAgent(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-send"

	// Connect agent
	_ = dialTestClient(t, server)
	agentConn := <-connChan
	h.RegisterAgent(apiKey, agentConn)

	// Send message to agent
	ctx := context.Background()
	msg := map[string]string{"type": "test", "data": "hello"}
	err := h.SendToAgent(ctx, apiKey, msg)
	require.NoError(t, err)

	// Cleanup
	_ = agentConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestSendToAgent_NotConnected(t *testing.T) {
	h := New()
	apiKey := "test-api-key-not-connected"

	// Try to send to unregistered agent
	ctx := context.Background()
	msg := map[string]string{"type": "test"}
	err := h.SendToAgent(ctx, apiKey, msg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "agent not connected")
}

func TestAgentAuthBudget(t *testing.T) {
	h := New()
	h.RegisterAgent("first", &websocket.Conn{})
	h.RegisterAgent("second", &websocket.Conn{})
	now := time.Now()
	for range 60 {
		require.True(t, h.AllowAuthMessage("first", now))
	}
	require.False(t, h.AllowAuthMessage("first", now))
	require.True(t, h.AllowAuthMessage("second", now))
	require.True(t, h.AllowAuthMessage("first", now.Add(500*time.Millisecond)))
	require.False(t, h.AllowAuthMessage("first", now.Add(500*time.Millisecond)))
}

func TestSend_StalledPeerTimesOutPromptly(t *testing.T) {
	h := New()
	h.writeTimeout = 50 * time.Millisecond

	stalledClient, stalledServer := newTestWebSocketPair(t)
	defer stalledClient.CloseNow()
	defer stalledServer.CloseNow()

	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share", "owner")
	require.NoError(t, h.PairSession("share", "stalled-browser", "owner", stalledServer))

	// Never read from stalledClient so TCP send/receive buffers fill up and
	// conn.Write blocks until the hub's per-write timeout fires.
	payload := map[string]string{"type": "offer", "sdp": strings.Repeat("x", 64*1024)}
	var writeErr error
	var elapsed time.Duration
	for range 512 {
		start := time.Now()
		err := h.ForwardToBrowserByConnID(context.Background(), "owner", agentConn, "stalled-browser", payload)
		if err != nil {
			writeErr = err
			elapsed = time.Since(start)
			break
		}
	}

	require.Error(t, writeErr, "expected stalled peer write to time out")
	assert.ErrorIs(t, writeErr, context.DeadlineExceeded)
	assert.Less(t, elapsed, 500*time.Millisecond)

	// Confirm the per-conn write mutex was released so subsequent sends fail fast
	// instead of deadlocking.
	start := time.Now()
	err := h.SendDirect(context.Background(), stalledServer, map[string]string{"type": "ping"})
	require.Error(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestShareAuthFailurePersistsAcrossReconnects(t *testing.T) {
	h := New()
	current := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return current }

	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share1", "owner")
	h.RegisterCode("share2", "owner")

	require.NoError(t, h.PairSession("share1", "conn-1", "owner", new(websocket.Conn)))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, "conn-1"))
	require.Equal(t, 2, h.IncrementAuthFailure("owner", agentConn, "conn-1"))
	h.UnregisterBrowserConn("conn-1")

	require.NoError(t, h.PairSession("share1", "conn-2", "owner", new(websocket.Conn)))
	require.Equal(t, 3, h.IncrementAuthFailure("owner", agentConn, "conn-2"))
	require.Equal(t, 1, h.IncrementImmichAuthFailure("owner", agentConn, "conn-2"))

	require.NoError(t, h.PairSession("share2", "conn-other", "owner", new(websocket.Conn)))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, "conn-other"))

	current = current.Add(shareFailWindow)
	require.NoError(t, h.PairSession("share1", "conn-3", "owner", new(websocket.Conn)))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, "conn-3"))
}

func TestShareAuthFailureStateBounded(t *testing.T) {
	h := New()
	current := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return current }

	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	for i := range maxTrackedShareEntries + 5 {
		code := time.Duration(i).String()
		connID := "conn-" + code
		h.RegisterCode(code, "owner")
		require.NoError(t, h.PairSession(code, connID, "owner", new(websocket.Conn)))
		require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, connID))
		h.UnregisterBrowserConn(connID)
	}
	assert.LessOrEqual(t, len(h.shareFails), maxTrackedShareEntries)
}

func TestPairSessionBoundsPendingBrowsersPerShare(t *testing.T) {
	h := New()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share1", "owner")
	h.RegisterCode("share2", "owner")

	require.Equal(t, 32, maxPendingBrowsersPerShare)

	clients := make([]*websocket.Conn, 0, maxPendingBrowsersPerShare+2)
	servers := make([]*websocket.Conn, 0, maxPendingBrowsersPerShare+2)
	defer func() {
		for _, c := range clients {
			c.CloseNow()
		}
		for _, s := range servers {
			s.CloseNow()
		}
	}()

	for i := range maxPendingBrowsersPerShare {
		c, s := newTestWebSocketPair(t)
		clients = append(clients, c)
		servers = append(servers, s)
		connID := "p-" + time.Duration(i).String()
		require.NoError(t, h.PairSession("share1", connID, "owner", s))
	}
	assert.Equal(t, maxPendingBrowsersPerShare, h.pendingByShare["share1"])

	// Overflow evicts and closes the oldest pending socket immediately without locking out the new visitor.
	overflowClient, overflowServer := newTestWebSocketPair(t)
	clients = append(clients, overflowClient)
	servers = append(servers, overflowServer)
	evictStart := time.Now()
	require.NoError(t, h.PairSession("share1", "overflow", "owner", overflowServer))
	assert.Less(t, time.Since(evictStart), 500*time.Millisecond)
	assert.Equal(t, maxPendingBrowsersPerShare, h.pendingByShare["share1"])

	// Oldest client ("p-0s") should observe connection closure promptly.
	_, _, err := clients[0].Read(ctx)
	require.Error(t, err)

	// Evicted connID is gone from tracking maps.
	h.mu.RLock()
	_, stillOwned := h.browserOwners["p-0s"]
	_, stillConn := h.connBrowsers["p-0s"]
	h.mu.RUnlock()
	assert.False(t, stillOwned)
	assert.False(t, stillConn)

	// Other share on the same agent is unaffected.
	otherClient, otherServer := newTestWebSocketPair(t)
	clients = append(clients, otherClient)
	servers = append(servers, otherServer)
	require.NoError(t, h.PairSession("share2", "other-1", "owner", otherServer))

	// Authenticating releases one pending slot; disconnecting an authenticated browser does not double-decrement.
	require.True(t, h.MarkBrowserAuthenticated("owner", agentConn, "p-1ns"))
	assert.Equal(t, maxPendingBrowsersPerShare-1, h.pendingByShare["share1"])
	h.UnregisterBrowserConn("p-1ns")
	assert.Equal(t, maxPendingBrowsersPerShare-1, h.pendingByShare["share1"])

	// Disconnecting an unauthenticated browser releases its pending slot.
	h.UnregisterBrowserConn("p-2ns")
	assert.Equal(t, maxPendingBrowsersPerShare-2, h.pendingByShare["share1"])
}

func TestAllowShareAuthMessagePenaltyBackoff(t *testing.T) {
	h := New()
	current := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return current }

	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share-hmac", "owner")
	h.RegisterCode("share-immich", "owner")

	// Trigger HMAC failure threshold (3) across reconnects.
	for i := range 3 {
		connID := "h-" + time.Duration(i).String()
		require.NoError(t, h.PairSession("share-hmac", connID, "owner", new(websocket.Conn)))
		require.Equal(t, i+1, h.IncrementAuthFailure("owner", agentConn, connID))
		h.UnregisterBrowserConn(connID)
	}

	// Reconnecting client: non-credential messages (knock/account) remain allowed during penalty
	// and do not consume the credential-submission penalty slot.
	require.True(t, h.AllowShareAuthAttempt("owner", "share-hmac", false, current))
	require.True(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current))
	require.False(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current))
	require.False(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current.Add(1*time.Second)))
	require.False(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current.Add(9*time.Second)))
	require.True(t, h.AllowShareAuthAttempt("owner", "share-hmac", false, current.Add(1*time.Second)))
	require.True(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current.Add(sharePenaltyAuthStep)))
	require.False(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, current.Add(sharePenaltyAuthStep)))

	// Trigger Immich failure threshold (5).
	for i := range 5 {
		connID := "im-" + time.Duration(i).String()
		require.NoError(t, h.PairSession("share-immich", connID, "owner", new(websocket.Conn)))
		require.Equal(t, i+1, h.IncrementImmichAuthFailure("owner", agentConn, connID))
		h.UnregisterBrowserConn(connID)
	}
	require.True(t, h.AllowShareAuthAttempt("owner", "share-immich", true, current))
	require.False(t, h.AllowShareAuthAttempt("owner", "share-immich", true, current.Add(5*time.Second)))
	require.True(t, h.AllowShareAuthAttempt("owner", "share-immich", true, current.Add(sharePenaltyAuthStep)))

	// After the 5-minute fail window expires, normal burst resumes.
	afterWindow := current.Add(shareFailWindow + sharePenaltyAuthStep)
	for range 15 {
		require.True(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, afterWindow))
	}
	require.False(t, h.AllowShareAuthAttempt("owner", "share-hmac", true, afterWindow))
}

func TestReleaseBrowserConnCleansConnWritesAfterEviction(t *testing.T) {
	h := New()
	agentConn := new(websocket.Conn)
	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share1", "owner")

	evictedConn := new(websocket.Conn)
	require.NoError(t, h.PairSession("share1", "evicted-conn", "owner", evictedConn))
	// Simulate eviction deleting connBrowsers/connWrites before the evicted handler calls writeMu.
	h.mu.Lock()
	h.evictOldestPendingLocked("share1")
	h.mu.Unlock()

	_, _ = h.writeState(evictedConn)
	h.mu.RLock()
	_, recreated := h.connWrites[evictedConn]
	h.mu.RUnlock()
	require.True(t, recreated)

	h.ReleaseBrowserConn("evicted-conn", evictedConn)
	h.mu.RLock()
	_, leaked := h.connWrites[evictedConn]
	h.mu.RUnlock()
	assert.False(t, leaked)
}

func TestUnregisterReregisterOldBrowserDisconnectDoesNotDecrementNewPending(t *testing.T) {
	h := New()
	ctx := context.Background()
	agentConn, agentServer := newTestWebSocketPair(t)
	defer agentConn.CloseNow()
	defer agentServer.CloseNow()
	oldBrowser, oldBrowserServer := newTestWebSocketPair(t)
	defer oldBrowser.CloseNow()
	defer oldBrowserServer.CloseNow()
	newBrowser, newBrowserServer := newTestWebSocketPair(t)
	defer newBrowser.CloseNow()
	defer newBrowserServer.CloseNow()

	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share1", "owner")
	require.NoError(t, h.PairSession("share1", "old-conn", "owner", oldBrowser))
	assert.Equal(t, 1, h.pendingByShare["share1"])

	h.UnregisterCode(ctx, "share1", "owner", "removed")
	assert.NotContains(t, h.pendingByShare, "share1")
	assert.NotContains(t, h.browserOwners, "old-conn")

	// Re-register the same share code and pair a new pending browser.
	h.RegisterCode("share1", "owner")
	require.NoError(t, h.PairSession("share1", "new-conn", "owner", newBrowser))
	assert.Equal(t, 1, h.pendingByShare["share1"])

	// Late disconnect from the pre-unregister browser must NOT decrement the new registration's pending count.
	h.UnregisterBrowserConn("old-conn")
	assert.Equal(t, 1, h.pendingByShare["share1"])

	// Disconnecting the new browser releases its own slot cleanly.
	h.UnregisterBrowserConn("new-conn")
	assert.NotContains(t, h.pendingByShare, "share1")
}

func TestAllowShareAuthMessageFairness(t *testing.T) {
	h := New()
	h.RegisterAgent("owner", new(websocket.Conn))
	h.RegisterCode("share1", "owner")
	h.RegisterCode("share2", "owner")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	for range 15 {
		require.True(t, h.AllowShareAuthMessage("owner", "share1", now))
	}
	require.False(t, h.AllowShareAuthMessage("owner", "share1", now))
	require.False(t, h.AllowShareAuthMessage("owner", "unknown", now))

	// Other share on the same agent still has full burst headroom.
	for range 15 {
		require.True(t, h.AllowShareAuthMessage("owner", "share2", now))
	}
	require.False(t, h.AllowShareAuthMessage("owner", "share2", now))

	// Refills after shareAuthStep.
	require.True(t, h.AllowShareAuthMessage("owner", "share1", now.Add(shareAuthStep)))
	require.False(t, h.AllowShareAuthMessage("owner", "share1", now.Add(shareAuthStep)))

	// Budget map stays bounded across many distinct shares.
	for i := range maxTrackedShareEntries + 5 {
		code := "b-" + time.Duration(i).String()
		h.RegisterCode(code, "owner")
		h.AllowShareAuthMessage("owner", code, now.Add(time.Duration(i)*time.Second))
	}
	assert.LessOrEqual(t, len(h.shareAuthBudget), maxTrackedShareEntries)
}

func TestShareStateClearedOnUnregisterAndClose(t *testing.T) {
	h := New()
	ctx := context.Background()
	agentConn, agentServer := newTestWebSocketPair(t)
	defer agentConn.CloseNow()
	defer agentServer.CloseNow()
	browser1, browser1Server := newTestWebSocketPair(t)
	defer browser1.CloseNow()
	defer browser1Server.CloseNow()
	browser2, browser2Server := newTestWebSocketPair(t)
	defer browser2.CloseNow()
	defer browser2Server.CloseNow()

	h.RegisterAgent("owner", agentConn)
	h.RegisterCode("share1", "owner")
	h.RegisterCode("share2", "owner")

	require.NoError(t, h.PairSession("share1", "c1", "owner", browser1))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", agentConn, "c1"))
	require.Equal(t, 2, h.IncrementAuthFailure("owner", agentConn, "c1"))
	require.Equal(t, 3, h.IncrementAuthFailure("owner", agentConn, "c1"))
	require.True(t, h.AllowShareAuthAttempt("owner", "share1", true, time.Now()))
	h.UnregisterCode(ctx, "share1", "owner", "removed")
	assert.NotContains(t, h.pendingByShare, "share1")
	assert.NotContains(t, h.shareFails, "share1")
	assert.NotContains(t, h.shareAuthBudget, "share1")
	assert.NotContains(t, h.sharePenaltyBudget, "share1")

	require.NoError(t, h.PairSession("share2", "c2", "owner", browser2))
	require.Equal(t, 1, h.IncrementImmichAuthFailure("owner", agentConn, "c2"))
	require.True(t, h.AllowShareAuthMessage("owner", "share2", time.Now()))
	go func() {
		_, _, _ = agentServer.Read(ctx)
	}()
	go func() {
		_, _, _ = browser2Server.Read(ctx)
	}()
	h.CloseAgent("owner")
	assert.Empty(t, h.pendingByShare)
	assert.Empty(t, h.shareFails)
	assert.Empty(t, h.shareImmichFails)
	assert.Empty(t, h.shareAuthBudget)
	assert.Empty(t, h.sharePenaltyBudget)
}
