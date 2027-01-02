package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	agentAuthStep              = 500 * time.Millisecond
	agentAuthWindow            = 30 * time.Second
	shareAuthStep              = 1 * time.Second
	shareAuthWindow            = 15 * time.Second
	sharePenaltyAuthStep       = 10 * time.Second
	shareAuthFailThreshold     = 3
	shareImmichFailThreshold   = 5
	maxPendingBrowsersPerShare = 32
	shareFailWindow            = 5 * time.Minute
	maxTrackedShareEntries     = 1024
)

type failWindow struct {
	count   int
	expires time.Time
}

type pair struct {
	browserConn *websocket.Conn
}

type browserOwner struct {
	apiKeyID      string
	sessionID     string
	agentConn     *websocket.Conn
	authenticated bool
}

const wsWriteTimeout = 10 * time.Second

type Hub struct {
	mu                 sync.RWMutex
	nowFn              func() time.Time
	authBudget         map[string]time.Time
	shareAuthBudget    map[string]time.Time
	sharePenaltyBudget map[string]time.Time
	agents             map[string]*websocket.Conn // apiKey → conn
	codes              map[string]string          // code → apiKey
	pairs              map[string]*pair           // sessionID → pair
	connBrowsers       map[string]*websocket.Conn // connID → browser conn
	browserOwners      map[string]browserOwner
	pendingByShare     map[string]int
	pendingOrder       map[string][]string
	connFails          map[string]int        // connID → HMAC auth failure count
	connImmichFails    map[string]int        // connID → Immich password failure count
	shareFails         map[string]failWindow // sessionID → HMAC auth failure window
	shareImmichFails   map[string]failWindow // sessionID → Immich password failure window
	connWrites         map[*websocket.Conn]*sync.Mutex
	writeTimeout       time.Duration
}

func New() *Hub {
	return &Hub{
		nowFn:              time.Now,
		authBudget:         make(map[string]time.Time),
		shareAuthBudget:    make(map[string]time.Time),
		sharePenaltyBudget: make(map[string]time.Time),
		agents:             make(map[string]*websocket.Conn),
		codes:              make(map[string]string),
		pairs:              make(map[string]*pair),
		connBrowsers:       make(map[string]*websocket.Conn),
		browserOwners:      make(map[string]browserOwner),
		pendingByShare:     make(map[string]int),
		pendingOrder:       make(map[string][]string),
		connFails:          make(map[string]int),
		connImmichFails:    make(map[string]int),
		shareFails:         make(map[string]failWindow),
		shareImmichFails:   make(map[string]failWindow),
		connWrites:         make(map[*websocket.Conn]*sync.Mutex),
		writeTimeout:       wsWriteTimeout,
	}
}

func (h *Hub) RegisterAgent(apiKey string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agents[apiKey] = conn
	// Rebind still-owned browsers.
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
	if prev, ok := h.codes[code]; ok && prev != apiKey {
		h.deleteShareStateLocked(code)
	}
	h.codes[code] = apiKey
}

func (h *Hub) UnregisterCode(ctx context.Context, code, apiKey, reason string) {
	h.mu.Lock()
	if h.codes[code] != apiKey {
		h.mu.Unlock()
		return
	}
	delete(h.codes, code)
	h.deleteShareStateLocked(code)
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
// When the share is already at maxPendingBrowsersPerShare, the oldest pending browser is evicted and closed.
func (h *Hub) PairSession(sessionID, connID, apiKeyID string, browserConn *websocket.Conn) error {
	var evictedConn *websocket.Conn

	h.mu.Lock()
	apiKey, ok := h.codes[sessionID]
	if !ok || apiKey != apiKeyID {
		h.mu.Unlock()
		return fmt.Errorf("code not registered")
	}
	agentConn, ok := h.agents[apiKey]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("agent not connected")
	}
	if connID == "" || browserConn == nil {
		h.mu.Unlock()
		return fmt.Errorf("browser identity required")
	}
	existing, hasExisting := h.browserOwners[connID]
	alreadyPendingHere := hasExisting && !existing.authenticated && existing.sessionID == sessionID
	if !alreadyPendingHere && h.pendingByShare[sessionID] >= maxPendingBrowsersPerShare {
		evictedConn = h.evictOldestPendingLocked(sessionID)
	}
	if hasExisting && !existing.authenticated {
		h.removePendingLocked(existing.sessionID, connID)
	}
	h.pairs[sessionID] = &pair{browserConn: browserConn}
	h.connBrowsers[connID] = browserConn
	h.browserOwners[connID] = browserOwner{apiKeyID: apiKey, sessionID: sessionID, agentConn: agentConn}
	h.pendingByShare[sessionID]++
	h.pendingOrder[sessionID] = append(h.pendingOrder[sessionID], connID)
	h.ensureWriteMuLocked(browserConn)
	h.mu.Unlock()

	if evictedConn != nil {
		_ = evictedConn.CloseNow()
	}
	return nil
}

// MarkBrowserAuthenticated releases a browser's pending slot on its share after auth succeeds.
func (h *Hub) MarkBrowserAuthenticated(apiKeyID string, agentConn *websocket.Conn, connID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _, ok := h.browserForAgentLocked(apiKeyID, agentConn, connID)
	if !ok {
		return false
	}
	owner := h.browserOwners[connID]
	if !owner.authenticated {
		owner.authenticated = true
		h.browserOwners[connID] = owner
		h.removePendingLocked(owner.sessionID, connID)
	}
	return true
}

// IsBrowserAuthenticated reports whether connID is currently registered and authenticated.
func (h *Hub) IsBrowserAuthenticated(connID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	owner, ok := h.browserOwners[connID]
	return ok && owner.authenticated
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

func (h *Hub) SendDirect(ctx context.Context, conn *websocket.Conn, msg any) error {
	return h.send(ctx, conn, msg)
}

func (h *Hub) send(ctx context.Context, conn *websocket.Conn, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	mu, timeout := h.writeState(conn)
	writeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	mu.Lock()
	defer mu.Unlock()
	return conn.Write(writeCtx, websocket.MessageText, data)
}

func (h *Hub) ensureWriteMuLocked(conn *websocket.Conn) {
	if conn != nil && h.connWrites[conn] == nil {
		h.connWrites[conn] = &sync.Mutex{}
	}
}

func (h *Hub) writeState(conn *websocket.Conn) (*sync.Mutex, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	timeout := h.writeTimeout
	if timeout <= 0 {
		timeout = wsWriteTimeout
	}
	if conn == nil {
		return &sync.Mutex{}, timeout
	}
	h.ensureWriteMuLocked(conn)
	return h.connWrites[conn], timeout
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
		h.deleteShareStateLocked(code)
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
	h.ReleaseBrowserConn(connID, nil)
}

// ReleaseBrowserConn unregisters connID and drops browserConn's write mutex even if evicted earlier.
func (h *Hub) ReleaseBrowserConn(connID string, browserConn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if owner, ok := h.browserOwners[connID]; ok && !owner.authenticated {
		h.removePendingLocked(owner.sessionID, connID)
	}
	if conn, ok := h.connBrowsers[connID]; ok {
		delete(h.connWrites, conn)
	}
	if browserConn != nil {
		delete(h.connWrites, browserConn)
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
	return h.incrementFail(h.connFails, h.shareFails, apiKeyID, agentConn, connID)
}

func (h *Hub) IncrementImmichAuthFailure(apiKeyID string, agentConn *websocket.Conn, connID string) int {
	return h.incrementFail(h.connImmichFails, h.shareImmichFails, apiKeyID, agentConn, connID)
}

func (h *Hub) incrementFail(connCounts map[string]int, shareCounts map[string]failWindow, apiKeyID string, agentConn *websocket.Conn, connID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, sessionID, ok := h.browserForAgentLocked(apiKeyID, agentConn, connID)
	if !ok {
		return 0
	}
	connCounts[connID]++
	now := h.now()
	entry := shareCounts[sessionID]
	if !now.Before(entry.expires) {
		entry = failWindow{expires: now.Add(shareFailWindow)}
	}
	if entry.count == 0 {
		h.pruneFailWindowsLocked(shareCounts, sessionID, now)
	}
	entry.count++
	shareCounts[sessionID] = entry
	return max(connCounts[connID], entry.count)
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
	next, ok := nextBudget(h.authBudget[apiKey], now, agentAuthStep, agentAuthWindow)
	if !ok {
		return false
	}
	h.authBudget[apiKey] = next
	return true
}

// AllowShareAuthMessage enforces a per-share budget ahead of the agent-wide budget
// so one share cannot exhaust authentication capacity for other shares on the same agent.
func (h *Hub) AllowShareAuthMessage(apiKey, shareCode string, now time.Time) bool {
	return h.AllowShareAuthAttempt(apiKey, shareCode, false, now)
}

// AllowShareAuthAttempt enforces the per-share and agent-wide auth budgets, and applies
// the share penalty cooldown only to credential submissions (join/password_submit).
func (h *Hub) AllowShareAuthAttempt(apiKey, shareCode string, isCredentialSubmit bool, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agents[apiKey] == nil {
		return false
	}
	if shareCode != "" && h.codes[shareCode] != apiKey {
		return false
	}
	inPenalty := shareCode != "" && isCredentialSubmit && h.isShareInPenaltyLocked(shareCode, now)
	if inPenalty && now.Before(h.sharePenaltyBudget[shareCode]) {
		return false
	}
	agentNext, ok := nextBudget(h.authBudget[apiKey], now, agentAuthStep, agentAuthWindow)
	if !ok {
		return false
	}
	if shareCode == "" {
		h.authBudget[apiKey] = agentNext
		return true
	}
	shareNext, ok := nextBudget(h.shareAuthBudget[shareCode], now, shareAuthStep, shareAuthWindow)
	if !ok {
		return false
	}
	h.pruneBudgetMapLocked(h.shareAuthBudget, shareCode, now)
	h.shareAuthBudget[shareCode] = shareNext
	h.authBudget[apiKey] = agentNext
	if inPenalty {
		h.pruneBudgetMapLocked(h.sharePenaltyBudget, shareCode, now)
		h.sharePenaltyBudget[shareCode] = now.Add(sharePenaltyAuthStep)
	}
	return true
}

func (h *Hub) isShareInPenaltyLocked(shareCode string, now time.Time) bool {
	if fw, ok := h.shareFails[shareCode]; ok && now.Before(fw.expires) && fw.count >= shareAuthFailThreshold {
		return true
	}
	if fw, ok := h.shareImmichFails[shareCode]; ok && now.Before(fw.expires) && fw.count >= shareImmichFailThreshold {
		return true
	}
	return false
}

func nextBudget(current, now time.Time, step, window time.Duration) (time.Time, bool) {
	next := current
	if next.Before(now) {
		next = now
	}
	if !next.Before(now.Add(window)) {
		return current, false
	}
	return next.Add(step), true
}

func (h *Hub) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *Hub) removePendingLocked(sessionID, connID string) {
	if n := h.pendingByShare[sessionID]; n <= 1 {
		delete(h.pendingByShare, sessionID)
	} else {
		h.pendingByShare[sessionID] = n - 1
	}
	order := h.pendingOrder[sessionID]
	for i, id := range order {
		if id == connID {
			copy(order[i:], order[i+1:])
			order = order[:len(order)-1]
			break
		}
	}
	if len(order) == 0 {
		delete(h.pendingOrder, sessionID)
	} else {
		h.pendingOrder[sessionID] = order
	}
}

func (h *Hub) evictOldestPendingLocked(sessionID string) *websocket.Conn {
	order := h.pendingOrder[sessionID]
	for len(order) > 0 {
		oldestID := order[0]
		order = order[1:]
		owner, ok := h.browserOwners[oldestID]
		if !ok || owner.authenticated || owner.sessionID != sessionID {
			continue
		}
		if len(order) == 0 {
			delete(h.pendingOrder, sessionID)
		} else {
			h.pendingOrder[sessionID] = order
		}
		if n := h.pendingByShare[sessionID]; n <= 1 {
			delete(h.pendingByShare, sessionID)
		} else {
			h.pendingByShare[sessionID] = n - 1
		}
		conn := h.connBrowsers[oldestID]
		delete(h.connBrowsers, oldestID)
		delete(h.browserOwners, oldestID)
		delete(h.connFails, oldestID)
		delete(h.connImmichFails, oldestID)
		if conn != nil {
			delete(h.connWrites, conn)
		}
		if p := h.pairs[sessionID]; p != nil && p.browserConn == conn {
			delete(h.pairs, sessionID)
		}
		return conn
	}
	delete(h.pendingOrder, sessionID)
	return nil
}

func (h *Hub) deleteShareStateLocked(code string) {
	delete(h.pendingByShare, code)
	delete(h.pendingOrder, code)
	delete(h.shareFails, code)
	delete(h.shareImmichFails, code)
	delete(h.shareAuthBudget, code)
	delete(h.sharePenaltyBudget, code)
	for connID, owner := range h.browserOwners {
		if owner.sessionID != code {
			continue
		}
		delete(h.browserOwners, connID)
		delete(h.connFails, connID)
		delete(h.connImmichFails, connID)
	}
}

func (h *Hub) pruneFailWindowsLocked(m map[string]failWindow, keepKey string, now time.Time) {
	if _, exists := m[keepKey]; exists || len(m) < maxTrackedShareEntries {
		return
	}
	for k, v := range m {
		if !now.Before(v.expires) {
			delete(m, k)
		}
	}
	if len(m) < maxTrackedShareEntries {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, v := range m {
		if first || v.expires.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expires
			first = false
		}
	}
	if !first {
		delete(m, oldestKey)
	}
}

func (h *Hub) pruneBudgetMapLocked(m map[string]time.Time, keepKey string, now time.Time) {
	if _, exists := m[keepKey]; exists || len(m) < maxTrackedShareEntries {
		return
	}
	for k, v := range m {
		if !v.After(now) {
			delete(m, k)
		}
	}
	if len(m) < maxTrackedShareEntries {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, v := range m {
		if first || v.Before(oldestExp) {
			oldestKey = k
			oldestExp = v
			first = false
		}
	}
	if !first {
		delete(m, oldestKey)
	}
}
