// signaling-server/internal/hub/hub_test.go
package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	assert.NotNil(t, h.gateways)
	assert.NotNil(t, h.codes)
	assert.NotNil(t, h.pairs)
}

func TestRegisterAndUnregisterGateway(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-123"

	// Initially not connected
	assert.False(t, h.GatewayConnected(apiKey))

	// Dial and get server-side conn
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan

	// Register gateway
	h.RegisterGateway(apiKey, gatewayConn)
	assert.True(t, h.GatewayConnected(apiKey))

	// Unregister gateway
	h.UnregisterGateway(apiKey, gatewayConn)
	assert.False(t, h.GatewayConnected(apiKey))

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestRegisterCodeAndGetGatewayConn(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-456"
	code := "ABC123"

	// Register code before gateway is connected - should return nil
	h.RegisterCode(code, apiKey)

	// GetGatewayConn should fail because gateway not connected
	conn, ok := h.GetGatewayConn(code)
	assert.False(t, ok)
	assert.Nil(t, conn)

	// Now connect the gateway
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)

	// GetGatewayConn should now succeed
	conn, ok = h.GetGatewayConn(code)
	assert.True(t, ok)
	assert.Equal(t, gatewayConn, conn)

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestGetGatewayConn_UnknownCode(t *testing.T) {
	h := New()

	// Unknown code should return nil, false
	conn, ok := h.GetGatewayConn("UNKNOWN-CODE")
	assert.False(t, ok)
	assert.Nil(t, conn)
}

func TestGetGatewayConn_GatewayDisconnected(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-789"
	code := "DEF456"

	// Connect and register gateway
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)
	h.RegisterCode(code, apiKey)

	// Verify connection works
	conn, ok := h.GetGatewayConn(code)
	assert.True(t, ok)
	assert.NotNil(t, conn)

	// Unregister gateway (simulates disconnect)
	h.UnregisterGateway(apiKey, gatewayConn)

	// GetGatewayConn should now fail even though code is still registered
	conn, ok = h.GetGatewayConn(code)
	assert.False(t, ok)
	assert.Nil(t, conn)

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestPairSession(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-pair"
	code := "PAIR123"

	// Connect gateway
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)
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
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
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

func TestPairSession_GatewayNotConnected(t *testing.T) {
	h := New()
	apiKey := "test-api-key-no-gateway"
	code := "NOGATEWAY123"

	// Register code but don't connect gateway
	h.RegisterCode(code, apiKey)

	// Try to pair
	err := h.PairSession(code, "browser-id", apiKey, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "gateway not connected")
}

func TestMultipleCodesPerApiKey(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-multi"
	code1 := "CODE1"
	code2 := "CODE2"
	code3 := "CODE3"

	// Connect gateway
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)

	// Register multiple codes for same API key
	h.RegisterCode(code1, apiKey)
	h.RegisterCode(code2, apiKey)
	h.RegisterCode(code3, apiKey)

	// All codes should resolve to the same gateway connection
	conn1, ok1 := h.GetGatewayConn(code1)
	conn2, ok2 := h.GetGatewayConn(code2)
	conn3, ok3 := h.GetGatewayConn(code3)

	assert.True(t, ok1)
	assert.True(t, ok2)
	assert.True(t, ok3)
	assert.Equal(t, gatewayConn, conn1)
	assert.Equal(t, gatewayConn, conn2)
	assert.Equal(t, gatewayConn, conn3)
	assert.Equal(t, conn1, conn2)
	assert.Equal(t, conn2, conn3)

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestUnpairSession(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-unpair"
	code := "UNPAIR123"

	// Setup: connect gateway and pair
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)
	h.RegisterCode(code, apiKey)

	browserClient := dialTestClient(t, server)
	browserServerConn := <-connChan

	err := h.PairSession(code, "browser-id", apiKey, browserServerConn)
	require.NoError(t, err)

	// Unpair
	h.UnpairSession(code, browserServerConn)
	assert.Empty(t, h.pairs)

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserClient.Close(websocket.StatusNormalClosure, "test complete")
	_ = browserServerConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestUnpairSession_ReplacementPairSurvivesOldCleanup(t *testing.T) {
	h := New()
	apiKey := "test-api-key-replacement"
	code := "REPLACE123"

	gatewayConn := new(websocket.Conn)
	originalBrowserConn := new(websocket.Conn)
	replacementBrowserConn := new(websocket.Conn)

	h.RegisterGateway(apiKey, gatewayConn)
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
	gatewayConn, gatewayServer := newTestWebSocketPair(t)
	browserConn, browserServer := newTestWebSocketPair(t)
	defer gatewayConn.CloseNow()
	defer gatewayServer.CloseNow()
	defer browserConn.CloseNow()
	defer browserServer.CloseNow()

	h.RegisterGateway("api-key-1", gatewayConn)
	h.RegisterCode("IMMICHKEY1", "api-key-1")
	require.NoError(t, h.PairSession("IMMICHKEY1", "browser-id", "api-key-1", browserConn))

	start := time.Now()
	h.UnregisterCode(ctx, "IMMICHKEY1", "api-key-1", "share has been removed")
	require.Less(t, time.Since(start), 500*time.Millisecond)

	_, ok := h.GetGatewayConn("IMMICHKEY1")
	require.False(t, ok)

	_, raw, err := browserServer.Read(ctx)
	require.NoError(t, err)
	require.Contains(t, string(raw), "share has been removed")
}

func TestAuthFailureCountersAreSeparate(t *testing.T) {
	h := New()
	connID := "conn-mixed-auth"
	gatewayConn := new(websocket.Conn)
	h.RegisterGateway("owner", gatewayConn)
	h.RegisterCode("share", "owner")
	require.NoError(t, h.PairSession("share", connID, "owner", new(websocket.Conn)))

	require.Equal(t, 1, h.IncrementImmichAuthFailure("owner", gatewayConn, connID))
	require.Equal(t, 2, h.IncrementImmichAuthFailure("owner", gatewayConn, connID))
	require.Equal(t, 1, h.IncrementAuthFailure("owner", gatewayConn, connID))
	require.Equal(t, 3, h.IncrementImmichAuthFailure("owner", gatewayConn, connID))
	require.Equal(t, 2, h.IncrementAuthFailure("owner", gatewayConn, connID))
}

func TestSendToGateway(t *testing.T) {
	server, connChan := setupTestServer(t)
	defer server.Close()

	h := New()
	apiKey := "test-api-key-send"

	// Connect gateway
	_ = dialTestClient(t, server)
	gatewayConn := <-connChan
	h.RegisterGateway(apiKey, gatewayConn)

	// Send message to gateway
	ctx := context.Background()
	msg := map[string]string{"type": "test", "data": "hello"}
	err := h.SendToGateway(ctx, apiKey, msg)
	require.NoError(t, err)

	// Cleanup
	_ = gatewayConn.Close(websocket.StatusNormalClosure, "test complete")
}

func TestSendToGateway_NotConnected(t *testing.T) {
	h := New()
	apiKey := "test-api-key-not-connected"

	// Try to send to unregistered gateway
	ctx := context.Background()
	msg := map[string]string{"type": "test"}
	err := h.SendToGateway(ctx, apiKey, msg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "gateway not connected")
}

func TestGatewayAuthBudget(t *testing.T) {
	h := New()
	h.RegisterGateway("first", &websocket.Conn{})
	h.RegisterGateway("second", &websocket.Conn{})
	now := time.Now()
	for range 60 {
		require.True(t, h.AllowAuthMessage("first", now))
	}
	require.False(t, h.AllowAuthMessage("first", now))
	require.True(t, h.AllowAuthMessage("second", now))
	require.True(t, h.AllowAuthMessage("first", now.Add(500*time.Millisecond)))
	require.False(t, h.AllowAuthMessage("first", now.Add(500*time.Millisecond)))
}
