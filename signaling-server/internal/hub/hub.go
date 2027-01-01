package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type pair struct {
	browserConn *websocket.Conn
}

type browserOwner struct {
	apiKeyID    string
	sessionID   string
	gatewayConn *websocket.Conn
}

type Hub struct {
	mu              sync.RWMutex
	authBudget      map[string]time.Time
	gateways        map[string]*websocket.Conn // apiKey → conn
	codes           map[string]string          // code → apiKey
	pairs           map[string]*pair           // sessionID → pair
	connBrowsers    map[string]*websocket.Conn // connID → browser conn
	browserOwners   map[string]browserOwner
	connFails       map[string]int // connID → HMAC auth failure count
	connImmichFails map[string]int // connID → Immich password failure count
	connWrites      map[*websocket.Conn]*sync.Mutex
}

func New() *Hub {
	return &Hub{
		authBudget:      make(map[string]time.Time),
		gateways:        make(map[string]*websocket.Conn),
		codes:           make(map[string]string),
		pairs:           make(map[string]*pair),
		connBrowsers:    make(map[string]*websocket.Conn),
		browserOwners:   make(map[string]browserOwner),
		connFails:       make(map[string]int),
		connImmichFails: make(map[string]int),
		connWrites:      make(map[*websocket.Conn]*sync.Mutex),
	}
}

func (h *Hub) RegisterGateway(apiKey string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gateways[apiKey] = conn
	// Rebind still-owned browsers.
	for connID, owner := range h.browserOwners {
		if owner.apiKeyID == apiKey && h.codes[owner.sessionID] == apiKey {
			owner.gatewayConn = conn
			h.browserOwners[connID] = owner
		}
	}
	h.ensureWriteMuLocked(conn)
}

func (h *Hub) UnregisterGateway(apiKey string, expected *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if expected == nil {
		return
	}
	delete(h.connWrites, expected)
	if h.gateways[apiKey] == expected {
		delete(h.gateways, apiKey)
		delete(h.authBudget, apiKey)
	}
}

func (h *Hub) GatewayConnected(apiKey string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.gateways[apiKey]
	return ok
}

func (h *Hub) RegisterCode(code, apiKey string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.codes[code] = apiKey
}

func (h *Hub) UnregisterCode(ctx context.Context, code, apiKey, reason string) {
	h.mu.Lock()
	if h.codes[code] != apiKey {
		h.mu.Unlock()
		return
	}
	delete(h.codes, code)
	sessionPair := h.pairs[code]
	delete(h.pairs, code)
	h.mu.Unlock()

	if sessionPair != nil && sessionPair.browserConn != nil {
		h.send(ctx, sessionPair.browserConn, map[string]string{"type": "error", "message": reason})
		sessionPair.browserConn.CloseNow()
	}
}

func (h *Hub) GetGatewayConn(code string) (*websocket.Conn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	apiKey, ok := h.codes[code]
	if !ok {
		return nil, false
	}
	conn, ok := h.gateways[apiKey]
	return conn, ok
}

// PairSession atomically pairs and registers a browser with its persisted share owner.
func (h *Hub) PairSession(sessionID, connID, apiKeyID string, browserConn *websocket.Conn) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	apiKey, ok := h.codes[sessionID]
	if !ok || apiKey != apiKeyID {
		return fmt.Errorf("code not registered")
	}
	gatewayConn, ok := h.gateways[apiKey]
	if !ok {
		return fmt.Errorf("gateway not connected")
	}
	if connID == "" || browserConn == nil {
		return fmt.Errorf("browser identity required")
	}
	h.pairs[sessionID] = &pair{browserConn: browserConn}
	h.connBrowsers[connID] = browserConn
	h.browserOwners[connID] = browserOwner{apiKeyID: apiKey, sessionID: sessionID, gatewayConn: gatewayConn}
	h.ensureWriteMuLocked(browserConn)
	return nil
}

// UnpairSession removes the active browser pair if browserConn is still current.
func (h *Hub) UnpairSession(sessionID string, browserConn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sessionPair, ok := h.pairs[sessionID]
	if ok && (browserConn == nil || sessionPair.browserConn == browserConn) {
		delete(h.pairs, sessionID)
	}
}

func (h *Hub) SendToGateway(ctx context.Context, apiKey string, msg any) error {
	h.mu.RLock()
	conn, ok := h.gateways[apiKey]
	h.mu.RUnlock()
	if !ok {
		return fmt.Errorf("gateway not connected: %s", apiKey)
	}
	return h.send(ctx, conn, msg)
}

func (h *Hub) SendDirect(ctx context.Context, conn *websocket.Conn, msg any) error {
	return h.send(ctx, conn, msg)
}

func (h *Hub) send(ctx context.Context, conn *websocket.Conn, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	mu := h.writeMu(conn)
	mu.Lock()
	defer mu.Unlock()
	return conn.Write(ctx, websocket.MessageText, data)
}

func (h *Hub) ensureWriteMuLocked(conn *websocket.Conn) {
	if conn != nil && h.connWrites[conn] == nil {
		h.connWrites[conn] = &sync.Mutex{}
	}
}

func (h *Hub) writeMu(conn *websocket.Conn) *sync.Mutex {
	if conn == nil {
		return &sync.Mutex{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureWriteMuLocked(conn)
	return h.connWrites[conn]
}

// CloseGateway disconnects the gateway for apiKeyID and purges its codes and pairs.
func (h *Hub) CloseGateway(apiKeyID string) {
	h.mu.Lock()
	conn := h.gateways[apiKeyID]
	delete(h.gateways, apiKeyID)
	delete(h.authBudget, apiKeyID)
	delete(h.connWrites, conn)

	var browserConns []*websocket.Conn
	for code, keyID := range h.codes {
		if keyID != apiKeyID {
			continue
		}
		delete(h.codes, code)
		if p, exists := h.pairs[code]; exists {
			if p.browserConn != nil {
				browserConns = append(browserConns, p.browserConn)
				delete(h.connWrites, p.browserConn)
			}
			delete(h.pairs, code)
		}
	}
	h.mu.Unlock()

	if conn != nil {
		conn.Close(websocket.StatusPolicyViolation, "API key revoked")
	}
	for _, browserConn := range browserConns {
		browserConn.Close(websocket.StatusNormalClosure, "gateway disconnected")
	}
}

func (h *Hub) UnregisterBrowserConn(connID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if conn, ok := h.connBrowsers[connID]; ok {
		delete(h.connWrites, conn)
	}
	delete(h.connBrowsers, connID)
	delete(h.browserOwners, connID)
	delete(h.connFails, connID)
	delete(h.connImmichFails, connID)
}

func (h *Hub) ForwardToBrowserByConnID(ctx context.Context, apiKeyID string, gatewayConn *websocket.Conn, connID string, msg any) error {
	h.mu.RLock()
	conn, _, ok := h.browserForGatewayLocked(apiKeyID, gatewayConn, connID)
	h.mu.RUnlock()
	if !ok {
		return nil
	}
	return h.send(ctx, conn, msg)
}

func (h *Hub) IncrementAuthFailure(apiKeyID string, gatewayConn *websocket.Conn, connID string) int {
	return h.incrementFail(h.connFails, apiKeyID, gatewayConn, connID)
}

func (h *Hub) IncrementImmichAuthFailure(apiKeyID string, gatewayConn *websocket.Conn, connID string) int {
	return h.incrementFail(h.connImmichFails, apiKeyID, gatewayConn, connID)
}

func (h *Hub) incrementFail(counts map[string]int, apiKeyID string, gatewayConn *websocket.Conn, connID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, _, ok := h.browserForGatewayLocked(apiKeyID, gatewayConn, connID); !ok {
		return 0
	}
	counts[connID]++
	return counts[connID]
}

func (h *Hub) CloseBrowserConnWithError(ctx context.Context, apiKeyID string, gatewayConn *websocket.Conn, connID, message string) {
	h.mu.RLock()
	conn, _, ok := h.browserForGatewayLocked(apiKeyID, gatewayConn, connID)
	h.mu.RUnlock()
	if !ok {
		return
	}
	h.send(ctx, conn, map[string]string{"type": "error", "message": message})
	conn.Close(websocket.StatusNormalClosure, message)
}

// AllowAuthMessage limits challenges and submissions across all connections to a gateway.
// Each message reserves half a second, with room for 60 messages at once.
func (h *Hub) AllowAuthMessage(apiKey string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gateways[apiKey] == nil {
		return false
	}
	next := h.authBudget[apiKey]
	if next.Before(now) {
		next = now
	}
	if !next.Before(now.Add(30 * time.Second)) {
		return false
	}
	h.authBudget[apiKey] = next.Add(500 * time.Millisecond)
	return true
}
