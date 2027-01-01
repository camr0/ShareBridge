package daemon

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/config"
	"sharebridge/gateway/internal/peer"
	"sharebridge/gateway/internal/signaling"
)

type reconnectingSignalingMock struct {
	mu            sync.Mutex
	connectFn     func(ctx context.Context, attempt int) error
	listenFn      func(ctx context.Context, attempt int) error
	registerFn    func(ctx context.Context, opts signaling.RegisterShareOptions) (string, bool, error)
	unregisterErr error
	onMessage     func(signaling.Message)
	registered    []signaling.RegisterShareOptions
	unregistered  []string
	connectCalls  int
	listenCalls   int
	registerCh    chan signaling.RegisterShareOptions
}

func (m *reconnectingSignalingMock) Connect(ctx context.Context) error {
	m.mu.Lock()
	m.connectCalls++
	attempt := m.connectCalls
	fn := m.connectFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, attempt)
	}
	return nil
}

func (m *reconnectingSignalingMock) Listen(ctx context.Context) error {
	m.mu.Lock()
	m.listenCalls++
	attempt := m.listenCalls
	fn := m.listenFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, attempt)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (m *reconnectingSignalingMock) RegisterShare(ctx context.Context, shareURL, preferredCode string, relayOnly bool, relayStaticPub string) (string, bool, error) {
	return m.RegisterShareWithOptions(ctx, signaling.RegisterShareOptions{
		ShareURL:       shareURL,
		PreferredCode:  preferredCode,
		RelayOnly:      relayOnly,
		RelayStaticPub: relayStaticPub,
	})
}

func (m *reconnectingSignalingMock) RegisterShareWithOptions(ctx context.Context, opts signaling.RegisterShareOptions) (string, bool, error) {
	m.mu.Lock()
	m.registered = append(m.registered, opts)
	fn := m.registerFn
	ch := m.registerCh
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, opts)
	}
	if ch != nil {
		ch <- opts
	}
	return opts.PreferredCode, true, nil
}

func (m *reconnectingSignalingMock) UnregisterShare(ctx context.Context, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unregistered = append(m.unregistered, code)
	return m.unregisterErr
}

func (m *reconnectingSignalingMock) DownloadComplete(ctx context.Context, code string, bytesTransferred int64) error {
	return nil
}

func (m *reconnectingSignalingMock) Send(ctx context.Context, msg any) error {
	return nil
}

func (m *reconnectingSignalingMock) GetICEServers() []webrtc.ICEServer {
	return []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}
}

func (m *reconnectingSignalingMock) SetOnMessage(handler func(signaling.Message)) {
	m.mu.Lock()
	m.onMessage = handler
	m.mu.Unlock()
}

func (m *reconnectingSignalingMock) emit(msg signaling.Message) {
	m.mu.Lock()
	h := m.onMessage
	m.mu.Unlock()
	if h != nil {
		h(msg)
	}
}

func TestRunSignalingLoop_ReconnectsAndReregistersSessions(t *testing.T) {
	st := newMockStore()
	cfgMgr := &mockConfigManager{cfg: &config.Config{SignalingURL: "wss://example.test", APIKey: "k"}}

	dropFirst := make(chan struct{})
	firstListenUp := make(chan struct{})
	secondListenUp := make(chan struct{})
	disconnectedObserved := make(chan bool, 1)

	var sig *reconnectingSignalingMock
	sig = &reconnectingSignalingMock{
		registerCh: make(chan signaling.RegisterShareOptions, 4),
		connectFn: func(ctx context.Context, attempt int) error {
			// Initial connect is attempt 1; fail attempt 2 to exercise backoff growth.
			if attempt == 2 {
				return errors.New("temporary dial failure")
			}
			return nil
		},
		listenFn: func(ctx context.Context, attempt int) error {
			switch attempt {
			case 1:
				sig.emit(signaling.Message{Type: "welcome"})
				close(firstListenUp)
				<-dropFirst
				return io.EOF
			case 2:
				sig.emit(signaling.Message{Type: "welcome"})
				close(secondListenUp)
				<-ctx.Done()
				return ctx.Err()
			default:
				<-ctx.Done()
				return ctx.Err()
			}
		},
	}

	d, err := NewWithSignaling(cfgMgr, st, sig)
	require.NoError(t, err)

	var delaysMu sync.Mutex
	var delays []time.Duration
	d.stableAfter = time.Hour // keep backoff from resetting on the short first connection
	d.waitReconnect = func(ctx context.Context, delay time.Duration) error {
		delaysMu.Lock()
		if len(delays) == 0 {
			disconnectedObserved <- d.IsConnected()
		}
		delays = append(delays, delay)
		delaysMu.Unlock()
		return nil
	}

	// Pre-populate an active session to verify live state survives reconnect.
	sess := &Session{
		Code:                "ALBUM123",
		Name:                "Summer Trip",
		ShareURL:            "immich://ALBUM123",
		ShareType:           "immich",
		IsPasswordProtected: true,
		RelayOnly:           true,
		Downloads:           7,
		Views:               42,
		modeUnsettled:       true,
		peers:               make(map[string]*peer.Peer),
		relayChannels:       make(map[string]relayTransferChannel),
	}
	d.addSession(sess, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errChan := d.Start(ctx)
	<-firstListenUp
	require.True(t, d.IsConnected())

	// Trigger disconnect.
	close(dropFirst)

	require.False(t, <-disconnectedObserved, "daemon should mark signaling disconnected before reconnecting")

	select {
	case <-secondListenUp:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect")
	}

	require.True(t, d.IsConnected())

	select {
	case got := <-sig.registerCh:
		require.Equal(t, "ALBUM123", got.PreferredCode)
		require.Equal(t, "immich://ALBUM123", got.ShareURL)
		require.Equal(t, "immich", got.ShareType)
		require.True(t, got.RelayOnly)
		require.True(t, got.IsPasswordProtected)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session re-registration")
	}

	// Verify live session metadata was preserved and modeUnsettled cleared.
	live := d.GetSession("ALBUM123")
	require.Same(t, sess, live)
	require.Eventually(t, func() bool {
		live.mu.Lock()
		defer live.mu.Unlock()
		return !live.modeUnsettled
	}, 2*time.Second, 5*time.Millisecond)
	live.mu.Lock()
	require.Equal(t, 7, live.Downloads)
	require.Equal(t, 42, live.Views)
	require.Equal(t, "Summer Trip", live.Name)
	live.mu.Unlock()

	// Backoff should grow between initial failure and failed reconnect attempt (1s±20% -> 2s±20%).
	delaysMu.Lock()
	require.Len(t, delays, 2)
	require.Greater(t, delays[1], delays[0])
	delaysMu.Unlock()

	// Daemon should not have emitted any fatal error on errChan.
	select {
	case err := <-errChan:
		t.Fatalf("unexpected fatal daemon error: %v", err)
	default:
	}

	cancel()
	require.Eventually(t, func() bool { return !d.IsConnected() }, time.Second, 10*time.Millisecond)
}

func TestRunSignalingLoop_ResetsBackoffAfterStableConnection(t *testing.T) {
	st := newMockStore()
	cfgMgr := &mockConfigManager{cfg: &config.Config{SignalingURL: "wss://example.test", APIKey: "k"}}

	done := make(chan struct{})
	var sig *reconnectingSignalingMock
	sig = &reconnectingSignalingMock{
		connectFn: func(ctx context.Context, attempt int) error {
			// Fail attempt 2 so backoff accumulates before the unauthenticated connection.
			if attempt == 2 {
				return errors.New("dial failed")
			}
			return nil
		},
		listenFn: func(ctx context.Context, attempt int) error {
			switch attempt {
			case 1:
				// Immediate drop — starts backoff at attempt 0 (~1s).
				return io.EOF
			case 2:
				// Stay up past stableAfter WITHOUT welcome — must NOT reset backoff.
				time.Sleep(15 * time.Millisecond)
				return io.EOF
			case 3:
				// Authenticate and stay up past stableAfter — MUST reset backoff before next drop.
				sig.emit(signaling.Message{Type: "welcome"})
				time.Sleep(15 * time.Millisecond)
				return io.EOF
			default:
				close(done)
				<-ctx.Done()
				return ctx.Err()
			}
		},
	}

	d, err := NewWithSignaling(cfgMgr, st, sig)
	require.NoError(t, err)

	var delaysMu sync.Mutex
	var delays []time.Duration
	d.stableAfter = 5 * time.Millisecond
	d.waitReconnect = func(ctx context.Context, delay time.Duration) error {
		delaysMu.Lock()
		delays = append(delays, delay)
		delaysMu.Unlock()
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = d.Start(ctx)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fourth listen attempt")
	}

	delaysMu.Lock()
	defer delaysMu.Unlock()
	require.Len(t, delays, 4)
	require.Greater(t, delays[1], delays[0], "second delay should back off after failed connect")
	require.GreaterOrEqual(t, delays[2], 3200*time.Millisecond, "unauthenticated connection must not reset backoff")
	require.LessOrEqual(t, delays[3], 1200*time.Millisecond, "authenticated stable connection should reset backoff")
}

func TestRunSignalingLoop_StopsDuringBackoffOnCancel(t *testing.T) {
	st := newMockStore()
	cfgMgr := &mockConfigManager{cfg: &config.Config{SignalingURL: "wss://example.test", APIKey: "k"}}

	waiting := make(chan struct{})
	loopDone := make(chan struct{})

	sig := &reconnectingSignalingMock{
		listenFn: func(ctx context.Context, attempt int) error {
			return io.EOF
		},
	}

	d, err := NewWithSignaling(cfgMgr, st, sig)
	require.NoError(t, err)
	d.waitReconnect = func(ctx context.Context, delay time.Duration) error {
		close(waiting)
		<-ctx.Done()
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(loopDone)
		d.runSignalingLoop(ctx)
	}()

	<-waiting
	cancel()

	select {
	case <-loopDone:
	case <-time.After(time.Second):
		t.Fatal("runSignalingLoop did not stop promptly when context was canceled during backoff")
	}

	sig.mu.Lock()
	require.Equal(t, 0, sig.connectCalls, "should not dial again after cancel during backoff")
	sig.mu.Unlock()
}

func TestRunSignalingLoop_DisconnectDuringReregisterAndPendingRemoval(t *testing.T) {
	st := newMockStore()
	cfgMgr := &mockConfigManager{cfg: &config.Config{SignalingURL: "wss://example.test", APIKey: "k"}}

	reregStarted := make(chan struct{})
	reregCanceled := make(chan struct{})
	dropSecond := make(chan struct{})
	thirdRegistered := make(chan signaling.RegisterShareOptions, 1)

	var attemptMu sync.Mutex
	reregAttempt := 0

	sig := &reconnectingSignalingMock{
		unregisterErr: errors.New("disconnected"),
		listenFn: func(ctx context.Context, attempt int) error {
			switch attempt {
			case 1:
				return io.EOF
			case 2:
				<-dropSecond
				return io.EOF
			default:
				<-ctx.Done()
				return ctx.Err()
			}
		},
		registerFn: func(ctx context.Context, opts signaling.RegisterShareOptions) (string, bool, error) {
			attemptMu.Lock()
			reregAttempt++
			n := reregAttempt
			attemptMu.Unlock()
			if n == 1 {
				close(reregStarted)
				<-ctx.Done()
				close(reregCanceled)
				return "", false, ctx.Err()
			}
			thirdRegistered <- opts
			return opts.PreferredCode, true, nil
		},
	}

	d, err := NewWithSignaling(cfgMgr, st, sig)
	require.NoError(t, err)
	d.waitReconnect = func(ctx context.Context, delay time.Duration) error { return nil }

	// Revoking while unregister fails should queue pendingRemoval for retry on reconnect.
	revoked := &Session{
		Code:          "REVOKED1",
		ShareURL:      "immich://REVOKED1",
		ShareType:     "immich",
		peers:         make(map[string]*peer.Peer),
		relayChannels: make(map[string]relayTransferChannel),
	}
	d.addSession(revoked, false)
	d.mu.Lock()
	delete(d.sessions, "REVOKED1")
	d.mu.Unlock()
	d.finalizeRemovedSession(revoked)
	require.True(t, d.pendingRemoval["REVOKED1"])

	active := &Session{
		Code:          "ACTIVE01",
		ShareURL:      "immich://ACTIVE01",
		ShareType:     "immich",
		peers:         make(map[string]*peer.Peer),
		relayChannels: make(map[string]relayTransferChannel),
	}
	d.addSession(active, false)

	sig.mu.Lock()
	sig.unregisterErr = nil
	sig.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = d.Start(ctx)

	select {
	case <-reregStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first re-registration attempt")
	}

	// Drop connection mid-reregistration; connCtx should cancel and next reconnect should succeed.
	close(dropSecond)

	select {
	case <-reregCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected in-flight reregisterSessions context to cancel on disconnect")
	}

	select {
	case got := <-thirdRegistered:
		require.Equal(t, "ACTIVE01", got.PreferredCode)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry re-registration on next reconnect")
	}

	require.Eventually(t, func() bool {
		sig.mu.Lock()
		defer sig.mu.Unlock()
		return len(sig.unregistered) >= 2 && sig.unregistered[len(sig.unregistered)-1] == "REVOKED1"
	}, 2*time.Second, 5*time.Millisecond)
	require.NoError(t, d.lockShares(ctx))
	require.NotContains(t, d.pendingRemoval, "REVOKED1")
	d.unlockShares()
}
