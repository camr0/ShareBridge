package relay

import (
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"
)

var (
	ErrUnknownSID    = errors.New("relay: unknown sid")
	ErrReplay        = errors.New("relay: replayed jti")
	ErrQuotaExceeded = errors.New("relay: quota exceeded")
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
	now           func() time.Time
	sessions      map[string]*sessionEntry
	spentJTI      map[string]time.Time
	accounts      map[string]*accountQuota
}

type accountQuota struct {
	limitBytes     int64
	persistedBytes int64
	inFlightBytes  int64
	flushingBytes  int64
	periodEnd      time.Time
	hasQuota       bool
}

func (a *accountQuota) usedBytes() int64 {
	return a.persistedBytes + a.inFlightBytes + a.flushingBytes
}

func (a *accountQuota) rollIfExpired(now time.Time) {
	if !a.periodEnd.IsZero() && !now.Before(a.periodEnd) {
		a.persistedBytes = 0
	}
}

func (a *accountQuota) syncPersisted(persistedBytes int64, periodEnd, now time.Time) {
	a.rollIfExpired(now)
	if !periodEnd.IsZero() && !now.Before(periodEnd) {
		if !a.hasQuota || periodEnd.After(a.periodEnd) {
			a.periodEnd = periodEnd
			a.persistedBytes = 0
		}
		return
	}
	if !a.hasQuota || periodEnd.After(a.periodEnd) {
		a.persistedBytes = persistedBytes
		a.periodEnd = periodEnd
	} else if a.periodEnd.Equal(periodEnd) && persistedBytes > a.persistedBytes {
		a.persistedBytes = persistedBytes
	}
}

func (a *accountQuota) sync(limitBytes, persistedBytes int64, periodEnd, now time.Time) {
	a.syncPersisted(persistedBytes, periodEnd, now)
	a.limitBytes = limitBytes
	a.hasQuota = true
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
		now:           time.Now,
		sessions:      make(map[string]*sessionEntry),
		spentJTI:      make(map[string]time.Time),
		accounts:      make(map[string]*accountQuota),
	}
}

// SetClock overrides the clock used for quota period expiry checks.
func (r *Registry) SetClock(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now == nil {
		r.now = time.Now
		return
	}
	r.now = now
}

func (r *Registry) currentTimeLocked() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *Registry) accountLocked(accountID string) *accountQuota {
	acct, ok := r.accounts[accountID]
	if !ok {
		acct = &accountQuota{}
		r.accounts[accountID] = acct
	}
	return acct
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

// TryCreatePendingSession enforces the account's shared quota (persisted +
// in-flight + flushing bytes) atomically before registering a pending session.
func (r *Registry) TryCreatePendingSession(session PendingSession, limitBytes, persistedBytes int64, periodEnd, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if session.AccountID != "" {
		acct := r.accountLocked(session.AccountID)
		acct.sync(limitBytes, persistedBytes, periodEnd, now)
		if acct.usedBytes() >= acct.limitBytes {
			return ErrQuotaExceeded
		}
	}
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
	if isClosed(entry.agentReady) {
		return nil, "", ErrReplay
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
	_ = r.TryAddForwardedBytes(sid, n)
}

func (r *Registry) TryAddForwardedBytes(sid string, n int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[sid]
	if !ok {
		return ErrUnknownSID
	}
	if n <= 0 {
		return nil
	}
	if entry.session.AccountID != "" {
		acct := r.accountLocked(entry.session.AccountID)
		acct.rollIfExpired(r.currentTimeLocked())
		if acct.hasQuota {
			used := acct.usedBytes()
			if used >= acct.limitBytes || n > acct.limitBytes-used {
				return ErrQuotaExceeded
			}
		}
		acct.inFlightBytes += n
	}
	entry.forwardedBytes += n
	return nil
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

func (r *Registry) CloseSession(sid string) (string, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeSessionLocked(sid, false)
}

// CloseSessionForFlush detaches the session and keeps its forwarded bytes
// counted under flushingBytes until FinishFlush reports the DB write result.
func (r *Registry) CloseSessionForFlush(sid string) (string, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeSessionLocked(sid, true)
}

func (r *Registry) FinishFlush(accountID string, flushedBytes, persistedBytes int64, periodEnd time.Time, applied bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if accountID == "" || flushedBytes <= 0 {
		return
	}
	acct, ok := r.accounts[accountID]
	if !ok {
		return
	}
	acct.flushingBytes -= flushedBytes
	if acct.flushingBytes < 0 {
		acct.flushingBytes = 0
	}
	if applied && acct.hasQuota {
		acct.syncPersisted(persistedBytes, periodEnd, r.currentTimeLocked())
	}
}

func (r *Registry) closeSessionLocked(sid string, forFlush bool) (string, int64, error) {
	entry, ok := r.sessions[sid]
	if !ok {
		return "", 0, ErrUnknownSID
	}
	accountID, bytes := entry.session.AccountID, entry.forwardedBytes
	if forFlush && accountID != "" && bytes > 0 {
		acct := r.accountLocked(accountID)
		acct.inFlightBytes -= bytes
		if acct.inFlightBytes < 0 {
			acct.inFlightBytes = 0
		}
		acct.flushingBytes += bytes
		entry.forwardedBytes = 0
	}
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
	if entry.session.AccountID != "" && entry.forwardedBytes > 0 {
		if acct, ok := r.accounts[entry.session.AccountID]; ok {
			acct.inFlightBytes -= entry.forwardedBytes
			if acct.inFlightBytes < 0 {
				acct.inFlightBytes = 0
			}
		}
		entry.forwardedBytes = 0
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
