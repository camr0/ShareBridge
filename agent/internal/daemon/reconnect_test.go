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
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/signaling"
)

type reconnectingSignalingMock struct {
	mu           sync.Mutex
	connectFn    func(ctx context.Context, attempt int) error
	listenFn     func(ctx context.Context, attempt int) error
	onMessage    func(signaling.Message)
	registered   []signaling.RegisterShareOptions
	connectCalls int
	listenCalls  int
	registerCh   chan signaling.RegisterShareOptions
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
	ch := m.registerCh
	m.mu.Unlock()
	if ch != nil {
		ch <- opts
	}
	return opts.PreferredCode, true, nil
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
	live.mu.Lock()
	require.Equal(t, 7, live.Downloads)
	require.Equal(t, 42, live.Views)
	require.Equal(t, "Summer Trip", live.Name)
	require.False(t, live.modeUnsettled)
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
			// Fail attempt 2 so attempt 3 happens after backoff grew.
			if attempt == 2 {
				return errors.New("dial failed")
			}
			return nil
		},
		listenFn: func(ctx context.Context, attempt int) error {
			if attempt == 1 {
				// Immediate drop — should NOT reset backoff.
				return io.EOF
			}
			if attempt == 2 {
				// Stay up past stableAfter — SHOULD reset backoff before next drop.
				time.Sleep(15 * time.Millisecond)
				return io.EOF
			}
			close(done)
			<-ctx.Done()
			return ctx.Err()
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
		t.Fatal("timed out waiting for third listen attempt")
	}

	delaysMu.Lock()
	defer delaysMu.Unlock()
	require.Len(t, delays, 3)
	require.Greater(t, delays[1], delays[0], "second delay should back off after failed connect")
	require.LessOrEqual(t, delays[2], 1200*time.Millisecond, "third delay should reset after stable connection")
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
