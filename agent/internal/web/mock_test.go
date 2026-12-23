package web

import (
	"context"
	"sync"
	"time"

	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
	"sharebridge/agent/internal/history"
	"sharebridge/agent/internal/traffic"
)

type mockDaemon struct {
	mu         sync.Mutex
	cfg        *config.Config
	sessions   map[string]*daemon.Session
	hasTURN    bool
	setModeErr error
}

func newMockDaemon(cfg *config.Config) *mockDaemon {
	return &mockDaemon{cfg: cfg, sessions: make(map[string]*daemon.Session)}
}

func (m *mockDaemon) addSession(code, shareURL, fileID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[code] = &daemon.Session{
		Code:      code,
		ShareURL:  shareURL,
		FileID:    fileID,
		ExpiresAt: time.Now().Add(24 * time.Hour),
		CreatedAt: time.Now(),
	}
}

func (m *mockDaemon) ListSessions() []*daemon.Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]*daemon.Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		result = append(result, s)
	}
	return result
}

func (m *mockDaemon) GetSession(code string) *daemon.Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[code]
}

func (m *mockDaemon) GetConfig() *config.Config { return m.cfg }

func (m *mockDaemon) SetRelayOnly(_ context.Context, code string, relayOnly bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setModeErr != nil {
		return m.setModeErr
	}
	session, ok := m.sessions[code]
	if !ok {
		return daemon.ErrShareNotFound
	}
	session.RelayOnly = relayOnly
	return nil
}

func (m *mockDaemon) HasTURN() bool                       { return m.hasTURN }
func (m *mockDaemon) IsConnected() bool                   { return true }
func (m *mockDaemon) IntegrationStatus(string) string     { return "Connected" }
func (m *mockDaemon) GetUptime() time.Duration            { return time.Hour }
func (m *mockDaemon) GetConfigPath() string               { return "" }
func (m *mockDaemon) SaveConfig(cfg *config.Config) error { m.cfg = cfg; return nil }
func (m *mockDaemon) Traffic() traffic.Snapshot           { return traffic.Snapshot{} }
func (m *mockDaemon) History() *history.Store             { return history.Open("", history.DefaultLimits) }
