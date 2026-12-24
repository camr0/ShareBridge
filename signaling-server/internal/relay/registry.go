package relay

import (
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"
)

var (
	ErrUnknownSID = errors.New("relay: unknown sid")
	ErrReplay     = errors.New("relay: replayed jti")
)

type SessionState string

const (
	StatePendingBrowser SessionState = "pending_browser"
	StatePendingAgent   SessionState = "pending_agent"
	StateActive         SessionState = "active"
)

type PendingSession struct {
	SID               string
	AccountID         string
	SessionCode       string
	AgentID           string
	RelayAllowed      bool
	RelayOnly         bool
	ExpectedStaticPub string
	JTI               string
	ExpiresAt         time.Time
}

type Registry struct {
	mu            sync.Mutex
	pendingWindow time.Duration
	sessions      map[string]*sessionEntry
	spentJTI      map[string]time.Time
}

type sessionEntry struct {
	session        PendingSession
	agentSocket    *websocket.Conn
	browserSocket  *websocket.Conn
	active         bool
	forwardedBytes int64
	agentReady     chan struct{}
	browserReady   chan struct{}
	done           chan struct{}
}

func NewRegistry(pendingWindow time.Duration) *Registry {
	return &Registry{
		pendingWindow: pendingWindow,
		sessions:      make(map[string]*sessionEntry),
		spentJTI:      make(map[string]time.Time),
	}
}

func (r *Registry) CreatePendingSession(session PendingSession, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[session.SID] = &sessionEntry{
		session:      session,
		agentReady:   make(chan struct{}),
		browserReady: make(chan struct{}),
		done:         make(chan struct{}),
	}
	return nil
}

func (r *Registry) BindBrowserSocket(sid, jti string, conn *websocket.Conn, now time.Time) (*websocket.Conn, SessionState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if jti == "" {
		return nil, "", ErrUnknownSID
	}
	if exp, spent := r.spentJTI[jti]; spent {
		if !now.After(exp) {
			return nil, "", ErrReplay
		}
		delete(r.spentJTI, jti)
	}
	entry, ok := r.sessions[sid]
	if !ok || now.After(entry.session.ExpiresAt) {
		return nil, "", ErrUnknownSID
	}
	if entry.session.JTI == "" || entry.session.JTI != jti {
		return nil, "", ErrUnknownSID
	}
	r.spentJTI[jti] = entry.session.ExpiresAt
	entry.browserSocket = conn
	closeOnce(entry.browserReady)
	if isClosed(entry.agentReady) {
		entry.active = true
		return entry.agentSocket, StateActive, nil
	}
	return nil, StatePendingBrowser, nil
}

func (r *Registry) BindAgentSocket(sid, agentID string, conn *websocket.Conn, now time.Time) (*websocket.Conn, SessionState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[sid]
	if !ok || now.After(entry.session.ExpiresAt) {
		return nil, "", ErrUnknownSID
	}
	if entry.session.AgentID != "" && entry.session.AgentID != agentID {
		return nil, "", ErrUnknownSID
	}
	entry.agentSocket = conn
	closeOnce(entry.agentReady)
	if isClosed(entry.browserReady) {
		entry.active = true
		return entry.browserSocket, StateActive, nil
	}
	return nil, StatePendingAgent, nil
}

func (r *Registry) WaitForAgent(sid string, now time.Time) (*websocket.Conn, error) {
	return r.waitForPeer(sid, now, true)
}

func (r *Registry) WaitForBrowser(sid string, now time.Time) (*websocket.Conn, error) {
	return r.waitForPeer(sid, now, false)
}

func (r *Registry) waitForPeer(sid string, now time.Time, waitForAgent bool) (*websocket.Conn, error) {
	r.mu.Lock()
	entry, ok := r.sessions[sid]
	if !ok {
		r.mu.Unlock()
		return nil, ErrUnknownSID
	}
	deadline := now.Add(r.pendingWindow)
	if entry.session.ExpiresAt.Before(deadline) {
		deadline = entry.session.ExpiresAt
	}
	ready := entry.browserReady
	if waitForAgent {
		ready = entry.agentReady
	}
	r.mu.Unlock()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	select {
	case <-ready:
	case <-timer.C:
		r.mu.Lock()
		defer r.mu.Unlock()
		current, ok := r.sessions[sid]
		if !ok || current != entry {
			return nil, ErrUnknownSID
		}
		if !current.active && !isClosed(ready) {
			r.cleanupSessionLocked(sid)
			return nil, errors.New("relay: pending wait window exceeded")
		}
		if waitForAgent {
			return current.agentSocket, nil
		}
		return current.browserSocket, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.sessions[sid]
	if !ok || current != entry {
		return nil, ErrUnknownSID
	}
	if waitForAgent {
		return current.agentSocket, nil
	}
	return current.browserSocket, nil
}

func (r *Registry) WatchSession(sid string) (<-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[sid]
	if !ok {
		return nil, ErrUnknownSID
	}
	return entry.done, nil
}

func (r *Registry) AddForwardedBytes(sid string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.sessions[sid]; ok {
		entry.forwardedBytes += n
	}
}

func (r *Registry) Get(sid string) (PendingSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[sid]
	if !ok {
		return PendingSession{}, ErrUnknownSID
	}
	return entry.session, nil
}

func (r *Registry) MarkDirectSuccess(sid string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupSessionLocked(sid)
}

func (r *Registry) CloseSession(sid string) (string, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[sid]
	if !ok {
		return "", 0, ErrUnknownSID
	}
	accountID, bytes := entry.session.AccountID, entry.forwardedBytes
	r.cleanupSessionLocked(sid)
	return accountID, bytes, nil
}

func (r *Registry) CleanupExpired(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for sid, entry := range r.sessions {
		if !entry.active && now.After(entry.session.ExpiresAt) {
			r.cleanupSessionLocked(sid)
		}
	}
	for jti, exp := range r.spentJTI {
		if now.After(exp) {
			delete(r.spentJTI, jti)
		}
	}
}

func (r *Registry) cleanupSessionLocked(sid string) {
	entry, ok := r.sessions[sid]
	if !ok {
		return
	}
	closeOnce(entry.agentReady)
	closeOnce(entry.browserReady)
	closeOnce(entry.done)
	delete(r.sessions, sid)
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
