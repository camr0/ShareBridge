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
	apiKeyID    string
	agentConn   *websocket.Conn
	browserConn *websocket.Conn
}

type browserOwner struct {
	apiKeyID  string
	sessionID string
	agentConn *websocket.Conn
}

type Hub struct {
	mu              sync.RWMutex
	authBudget      map[string]time.Time
	agents          map[string]*websocket.Conn // apiKey → conn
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
		agents:          make(map[string]*websocket.Conn),
		codes:           make(map[string]string),
		pairs:           make(map[string]*pair),
		connBrowsers:    make(map[string]*websocket.Conn),
		browserOwners:   make(map[string]browserOwner),
		connFails:       make(map[string]int),
		connImmichFails: make(map[string]int),
		connWrites:      make(map[*websocket.Conn]*sync.Mutex),
	}
}

func (h *Hub) RegisterAgent(apiKey string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agents[apiKey] = conn
	// Rebind still-owned browsers atomically by replacing pair snapshots.
	for code, p := range h.pairs {
		if p.apiKeyID == apiKey && h.codes[code] == apiKey {
			h.pairs[code] = &pair{apiKeyID: apiKey, agentConn: conn, browserConn: p.browserConn}
		}
	}
	for connID, owner := range h.browserOwners {
		if owner.apiKeyID == apiKey && h.codes[owner.sessionID] == apiKey {
			owner.agentConn = conn
			h.browserOwners[connID] = owner
		}
	}
	h.ensureWriteMuLocked(conn)
}

func (h *Hub) UnregisterAgent(apiKey string, expected *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if expected == nil {
		return
	}
	delete(h.connWrites, expected)
	if h.agents[apiKey] == expected {
		delete(h.agents, apiKey)
		delete(h.authBudget, apiKey)
	}
}

func (h *Hub) AgentConnected(apiKey string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.agents[apiKey]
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

func (h *Hub) GetAgentConn(code string) (*websocket.Conn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	apiKey, ok := h.codes[code]
	if !ok {
		return nil, false
	}
	conn, ok := h.agents[apiKey]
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
	agentConn, ok := h.agents[apiKey]
	if !ok {
		return fmt.Errorf("agent not connected")
	}
	if connID == "" || browserConn == nil {
		return fmt.Errorf("browser identity required")
	}
	h.pairs[sessionID] = &pair{apiKeyID: apiKey, agentConn: agentConn, browserConn: browserConn}
	h.connBrowsers[connID] = browserConn
	h.browserOwners[connID] = browserOwner{apiKeyID: apiKey, sessionID: sessionID, agentConn: agentConn}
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

func (h *Hub) SendToAgent(ctx context.Context, apiKey string, msg any) error {
	h.mu.RLock()
	conn, ok := h.agents[apiKey]
	h.mu.RUnlock()
	if !ok {
		return fmt.Errorf("agent not connected: %s", apiKey)
	}
	return h.send(ctx, conn, msg)
}

func (h *Hub) ForwardToAgent(ctx context.Context, sessionID string, msg any) error {
	h.mu.RLock()
	sessionPair, ok := h.pairs[sessionID]
	h.mu.RUnlock()
	if !ok {
		return nil
	}
	return h.send(ctx, sessionPair.agentConn, msg)
}

func (h *Hub) ForwardToBrowser(ctx context.Context, apiKeyID string, agentConn *websocket.Conn, sessionID string, msg any) error {
	h.mu.RLock()
	sessionPair, ok := h.pairs[sessionID]
	authorized := ok && h.agentOwnsSessionLocked(apiKeyID, agentConn, sessionID) && sessionPair.agentConn == agentConn
	h.mu.RUnlock()
	if !authorized {
		return nil
	}
	return h.send(ctx, sessionPair.browserConn, msg)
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

// CloseAgent disconnects the agent for apiKeyID and purges its codes and pairs.
func (h *Hub) CloseAgent(apiKeyID string) {
	h.mu.Lock()
	conn := h.agents[apiKeyID]
	delete(h.agents, apiKeyID)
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
		browserConn.Close(websocket.StatusNormalClosure, "agent disconnected")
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

func (h *Hub) ForwardToBrowserByConnID(ctx context.Context, apiKeyID string, agentConn *websocket.Conn, connID string, msg any) error {
	h.mu.RLock()
	conn, _, ok := h.browserForAgentLocked(apiKeyID, agentConn, connID)
	h.mu.RUnlock()
	if !ok {
		return nil
	}
	return h.send(ctx, conn, msg)
}

func (h *Hub) IncrementAuthFailure(apiKeyID string, agentConn *websocket.Conn, connID string) int {
	return h.incrementFail(h.connFails, apiKeyID, agentConn, connID)
}

func (h *Hub) IncrementImmichAuthFailure(apiKeyID string, agentConn *websocket.Conn, connID string) int {
	return h.incrementFail(h.connImmichFails, apiKeyID, agentConn, connID)
}

func (h *Hub) incrementFail(counts map[string]int, apiKeyID string, agentConn *websocket.Conn, connID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, _, ok := h.browserForAgentLocked(apiKeyID, agentConn, connID); !ok {
		return 0
	}
	counts[connID]++
	return counts[connID]
}

func (h *Hub) CloseBrowserConnWithError(ctx context.Context, apiKeyID string, agentConn *websocket.Conn, connID, message string) {
	h.mu.RLock()
	conn, _, ok := h.browserForAgentLocked(apiKeyID, agentConn, connID)
	h.mu.RUnlock()
	if !ok {
		return
	}
	h.send(ctx, conn, map[string]string{"type": "error", "message": message})
	conn.Close(websocket.StatusNormalClosure, message)
}

// AllowAuthMessage limits challenges and submissions across all connections to an agent.
// Each message reserves half a second, with room for 60 messages at once.
func (h *Hub) AllowAuthMessage(apiKey string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agents[apiKey] == nil {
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
