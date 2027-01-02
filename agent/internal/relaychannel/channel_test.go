// agent/internal/relaychannel/channel_test.go
package relaychannel

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"sharebridge/agent/internal/multilane"
)

func TestSecureRelayChannelExposesAllLogicalLanes(t *testing.T) {
	channel, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws://relay.test",
		RelayJWT:      "token",
		StaticPrivate: mustGenerateKey(),
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}
	for _, lane := range []multilane.Lane{multilane.LaneControl, multilane.LaneMedia, multilane.LaneBulk} {
		if channel.Endpoint(lane) == nil {
			t.Fatalf("Endpoint(%d) is nil", lane)
		}
	}
	if channel.Endpoint(multilane.Lane(0x03)) != nil {
		t.Fatal("reserved lane unexpectedly has an endpoint")
	}
}

func TestSecureRelayAddOnClosePreservesOwnerAndRunsAfterClose(t *testing.T) {
	channel := &SecureRelayChannel{}
	var owner, listener, late atomic.Int32
	channel.SetOnClose(func() { owner.Add(1) })
	channel.AddOnClose(func() { listener.Add(1) })
	channel.notifyClose()
	channel.AddOnClose(func() { late.Add(1) })
	if owner.Load() != 1 || listener.Load() != 1 || late.Load() != 1 {
		t.Fatalf("close callbacks owner=%d listener=%d late=%d, want all 1", owner.Load(), listener.Load(), late.Load())
	}
}

func TestSecureRelayEndpointThumbnailPriorityAndLaneValidation(t *testing.T) {
	channel, err := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://relay.test", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	if err != nil {
		t.Fatal(err)
	}
	_ = channel.scheduler.Close()
	classes := make(chan multilane.TrafficClass, 8)
	release := make(chan struct{}, 8)
	channel.scheduler = multilane.NewScheduler(func(class multilane.TrafficClass, _ multilane.Kind, _ []byte) error {
		classes <- class
		<-release
		return nil
	})
	t.Cleanup(func() { _ = channel.scheduler.Close() })

	media := channel.Endpoint(multilane.LaneMedia)
	if err := media.SendBinaryClass(multilane.ClassBulk, []byte{1}); err == nil {
		t.Fatal("media endpoint accepted bulk traffic class")
	}

	errs := make(chan error, 8)
	go func() {
		errs <- media.SendBinaryClass(multilane.ClassInteractiveMedia, make([]byte, multilane.BaseQuantumBytes))
	}()
	first := <-classes
	for i := 0; i < 5; i++ {
		go func() {
			errs <- media.SendBinaryClass(multilane.ClassInteractiveMedia, make([]byte, multilane.BaseQuantumBytes))
		}()
	}
	for i := 0; i < 2; i++ {
		go func() {
			errs <- media.SendBinaryClass(multilane.ClassThumbnail, make([]byte, multilane.BaseQuantumBytes))
		}()
	}
	// Hold the active write until all remaining producers have entered the
	// adapter's bounded scheduler, making both media subqueues continuously busy.
	time.Sleep(20 * time.Millisecond)
	release <- struct{}{}
	got := []multilane.TrafficClass{first}
	for len(got) < 8 {
		got = append(got, <-classes)
		release <- struct{}{}
	}
	for range got {
		if err := <-errs; err != nil {
			t.Fatalf("SendBinaryClass: %v", err)
		}
	}
	want := []multilane.TrafficClass{
		multilane.ClassInteractiveMedia, multilane.ClassInteractiveMedia,
		multilane.ClassInteractiveMedia, multilane.ClassThumbnail,
	}
	if !slices.Equal(got[1:5], want) {
		t.Fatalf("continuously busy media classes = %v, want %v", got[1:5], want)
	}
}

func TestSecureRelayEndpointsScheduleConcurrentMediaAndBulkThreeToOne(t *testing.T) {
	channel, _ := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://relay.test", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	_ = channel.scheduler.Close()
	classes := make(chan multilane.TrafficClass, 9)
	release := make(chan struct{}, 9)
	channel.scheduler = multilane.NewScheduler(func(class multilane.TrafficClass, _ multilane.Kind, _ []byte) error {
		classes <- class
		<-release
		return nil
	})
	t.Cleanup(func() { _ = channel.scheduler.Close() })
	results := make(chan error, 9)
	media := channel.Endpoint(multilane.LaneMedia)
	bulk := channel.Endpoint(multilane.LaneBulk)
	go func() { results <- media.SendBinary(make([]byte, multilane.BaseQuantumBytes)) }()
	got := []multilane.TrafficClass{<-classes}
	for i := 0; i < 6; i++ {
		go func() { results <- media.SendBinary(make([]byte, multilane.BaseQuantumBytes)) }()
	}
	for i := 0; i < 2; i++ {
		go func() { results <- bulk.SendBinary(make([]byte, multilane.BaseQuantumBytes)) }()
	}
	time.Sleep(20 * time.Millisecond)
	release <- struct{}{}
	for len(got) < 9 {
		got = append(got, <-classes)
		release <- struct{}{}
	}
	for range got {
		if err := <-results; err != nil {
			t.Fatalf("endpoint send: %v", err)
		}
	}
	want := []multilane.TrafficClass{
		multilane.ClassInteractiveMedia, multilane.ClassInteractiveMedia,
		multilane.ClassInteractiveMedia, multilane.ClassBulk,
	}
	if !slices.Equal(got[1:5], want) {
		t.Fatalf("continuously busy outer classes = %v, want %v", got[1:5], want)
	}
}

func TestSecureRelayEndpointRejectsOversizeBeforeWriterAndKeepsSessionUsable(t *testing.T) {
	channel, _ := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://relay.test", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	_ = channel.scheduler.Close()
	writes := 0
	channel.scheduler = multilane.NewScheduler(func(_ multilane.TrafficClass, _ multilane.Kind, _ []byte) error { writes++; return nil })
	t.Cleanup(func() { _ = channel.scheduler.Close() })
	control := channel.Endpoint(multilane.LaneControl)
	if err := control.SendBinary(make([]byte, MaxRelayPayloadBytes+1)); err == nil {
		t.Fatal("boundary+1 payload was accepted")
	}
	if writes != 0 {
		t.Fatalf("oversize payload reached writer %d times", writes)
	}
	if err := control.SendBinary(make([]byte, MaxRelayPayloadBytes)); err != nil {
		t.Fatalf("exact boundary rejected: %v", err)
	}
	if err := control.SendBinary([]byte{1}); err != nil {
		t.Fatalf("following payload rejected: %v", err)
	}
	if writes != 2 {
		t.Fatalf("writes = %d, want 2", writes)
	}
}

func TestSecureRelayEndpointBackpressureAndWriterFailureUnblockAll(t *testing.T) {
	channel, _ := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://relay.test", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	_ = channel.scheduler.Close()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	wantErr := fmt.Errorf("relay writer failed")
	channel.scheduler = multilane.NewScheduler(func(_ multilane.TrafficClass, _ multilane.Kind, _ []byte) error {
		entered <- struct{}{}
		<-release
		return wantErr
	})
	t.Cleanup(func() { _ = channel.scheduler.Close() })

	bulk := channel.Endpoint(multilane.LaneBulk)
	results := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func() { results <- bulk.SendBinary(make([]byte, multilane.BaseQuantumBytes)) }()
	}
	<-entered
	select {
	case err := <-results:
		t.Fatalf("sender returned before writer released: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	for i := 0; i < 5; i++ {
		if err := <-results; err == nil {
			t.Fatal("sender was not unblocked with an error")
		}
	}
}

func TestSecureRelayChannelStartFailureClosesLifecycleOnce(t *testing.T) {
	channel, _ := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://127.0.0.1:1", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	closed := 0
	channel.SetOnClose(func() { closed++ })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := channel.Start(ctx); err == nil {
		t.Fatal("Start unexpectedly succeeded")
	}
	_ = channel.Close()
	if closed != 1 {
		t.Fatalf("onClose calls = %d, want 1", closed)
	}
	if err := channel.Endpoint(multilane.LaneControl).SendText("after failure"); err == nil {
		t.Fatal("scheduler remained usable after failed Start")
	}
}

func TestSecureRelayChannelOnCloseMayCallCloseReentrantly(t *testing.T) {
	channel, _ := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://relay.test", RelayJWT: "token", StaticPrivate: mustGenerateKey()})
	callbackReturned := make(chan struct{})
	closeReturned := make(chan struct{})
	calls := 0
	channel.SetOnClose(func() {
		calls++
		_ = channel.Close()
		close(callbackReturned)
	})
	go func() {
		_ = channel.Close()
		close(closeReturned)
	}()
	for name, done := range map[string]<-chan struct{}{
		"callback": callbackReturned,
		"Close":    closeReturned,
	} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("%s deadlocked during re-entrant close", name)
		}
	}
	if calls != 1 {
		t.Fatalf("onClose calls = %d, want 1", calls)
	}
}

func TestSecureRelayEndpointDoesNotDeliverAfterClose(t *testing.T) {
	t.Run("suppresses delivery after close", func(t *testing.T) {
		channel, err := NewSecureRelayChannel(SecureRelayConfig{
			RelayURL:      "ws://relay.test",
			RelayJWT:      "token",
			StaticPrivate: mustGenerateKey(),
		})
		if err != nil {
			t.Fatalf("NewSecureRelayChannel: %v", err)
		}

		endpoint := channel.endpoints[multilane.LaneControl]
		var delivered atomic.Int32
		endpoint.SetOnMessage(func([]byte) {
			delivered.Add(1)
		})

		endpoint.deliver([]byte("before"))
		if got := delivered.Load(); got != 1 {
			t.Fatalf("delivered before Close = %d, want 1", got)
		}

		if err := channel.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		endpoint.deliver([]byte("after-close"))
		if got := delivered.Load(); got != 1 {
			t.Fatalf("delivered after Close = %d, want 1", got)
		}
	})

	t.Run("rejects delivery during transport shutdown after close begins", func(t *testing.T) {
		channel, err := NewSecureRelayChannel(SecureRelayConfig{
			RelayURL:      "ws://relay.test",
			RelayJWT:      "token",
			StaticPrivate: mustGenerateKey(),
		})
		if err != nil {
			t.Fatalf("NewSecureRelayChannel: %v", err)
		}

		transportClosing := make(chan struct{})
		releaseTransport := make(chan struct{})
		closeDone := make(chan struct{})
		onCloseFired := make(chan struct{}, 1)
		var handlerCalls atomic.Int32

		channel.closeTransport = func() error {
			close(transportClosing)
			<-releaseTransport
			return nil
		}
		channel.SetOnClose(func() {
			onCloseFired <- struct{}{}
		})

		endpoint := channel.endpoints[multilane.LaneControl]
		endpoint.SetOnMessage(func([]byte) {
			handlerCalls.Add(1)
		})

		go func() {
			_ = channel.Close()
			close(closeDone)
		}()

		select {
		case <-transportClosing:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for transport shutdown to begin")
		}

		// Close has begun (marked closed) while transport shutdown is still in
		// progress; new deliveries must be rejected immediately.
		endpoint.deliver([]byte("during-transport-shutdown"))
		if got := handlerCalls.Load(); got != 0 {
			t.Fatalf("handler calls during transport shutdown = %d, want 0", got)
		}

		close(releaseTransport)

		for name, ch := range map[string]<-chan struct{}{
			"Close":   closeDone,
			"onClose": onCloseFired,
		} {
			select {
			case <-ch:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for %s after releasing transport shutdown", name)
			}
		}

		if got := handlerCalls.Load(); got != 0 {
			t.Fatalf("handler calls after Close = %d, want 0", got)
		}
	})

	t.Run("close defers callbacks until blocked delivery finishes and blocks new deliveries", func(t *testing.T) {
		channel, err := NewSecureRelayChannel(SecureRelayConfig{
			RelayURL:      "ws://relay.test",
			RelayJWT:      "token",
			StaticPrivate: mustGenerateKey(),
		})
		if err != nil {
			t.Fatalf("NewSecureRelayChannel: %v", err)
		}

		endpoint := channel.endpoints[multilane.LaneControl]
		entered := make(chan struct{})
		release := make(chan struct{})
		deliverDone := make(chan struct{})
		closeReturned := make(chan struct{})
		onCloseFired := make(chan struct{}, 1)
		listenerFired := make(chan struct{}, 1)
		lateListenerFired := make(chan struct{}, 1)

		var handlerCalls atomic.Int32
		var handlerExited atomic.Bool
		var closeRanWhileHandlerActive atomic.Bool

		channel.SetOnClose(func() {
			if !handlerExited.Load() {
				closeRanWhileHandlerActive.Store(true)
			}
			onCloseFired <- struct{}{}
		})
		channel.AddOnClose(func() {
			if !handlerExited.Load() {
				closeRanWhileHandlerActive.Store(true)
			}
			listenerFired <- struct{}{}
		})
		endpoint.SetOnMessage(func([]byte) {
			if handlerCalls.Add(1) == 1 {
				close(entered)
				<-release
				handlerExited.Store(true)
			}
		})

		go func() {
			endpoint.deliver([]byte("in-flight"))
			close(deliverDone)
		}()

		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for delivery handler to enter")
		}

		go func() {
			_ = channel.Close()
			close(closeReturned)
		}()

		select {
		case <-closeReturned:
		case <-time.After(time.Second):
			t.Fatal("Close blocked on in-flight delivery")
		}

		// Close callbacks and listeners added while draining must not run until
		// the admitted delivery returns.
		channel.AddOnClose(func() {
			if !handlerExited.Load() {
				closeRanWhileHandlerActive.Store(true)
			}
			lateListenerFired <- struct{}{}
		})

		// New deliveries arriving after Close must be suppressed immediately.
		endpoint.deliver([]byte("during-drain"))
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("handler calls during drain = %d, want 1", got)
		}

		select {
		case <-onCloseFired:
			t.Fatal("onClose ran while admitted delivery handler was still active")
		case <-listenerFired:
			t.Fatal("close listener ran while admitted delivery handler was still active")
		case <-lateListenerFired:
			t.Fatal("late close listener ran while admitted delivery handler was still active")
		case <-time.After(25 * time.Millisecond):
		}

		close(release)

		for name, ch := range map[string]<-chan struct{}{
			"deliver":      deliverDone,
			"onClose":      onCloseFired,
			"listener":     listenerFired,
			"lateListener": lateListenerFired,
		} {
			select {
			case <-ch:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for %s after releasing handler", name)
			}
		}

		if closeRanWhileHandlerActive.Load() {
			t.Fatal("close callback ran before admitted delivery handler exited")
		}
		endpoint.deliver([]byte("after-drain"))
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("handler calls after drain = %d, want 1", got)
		}
	})

	t.Run("reentrant close from delivery handler does not deadlock", func(t *testing.T) {
		channel, err := NewSecureRelayChannel(SecureRelayConfig{
			RelayURL:      "ws://relay.test",
			RelayJWT:      "token",
			StaticPrivate: mustGenerateKey(),
		})
		if err != nil {
			t.Fatalf("NewSecureRelayChannel: %v", err)
		}

		endpoint := channel.endpoints[multilane.LaneControl]
		onCloseFired := make(chan struct{}, 1)
		deliverDone := make(chan struct{})
		var handlerCalls atomic.Int32
		var onCloseCalls atomic.Int32
		var onCloseRanBeforeHandlerReturn atomic.Bool

		channel.SetOnClose(func() {
			onCloseCalls.Add(1)
			onCloseFired <- struct{}{}
		})
		endpoint.SetOnMessage(func([]byte) {
			handlerCalls.Add(1)
			_ = channel.Close()
			if onCloseCalls.Load() != 0 {
				onCloseRanBeforeHandlerReturn.Store(true)
			}
		})

		go func() {
			endpoint.deliver([]byte("reentrant"))
			close(deliverDone)
		}()

		select {
		case <-deliverDone:
		case <-time.After(time.Second):
			t.Fatal("deliver deadlocked on re-entrant Close")
		}
		select {
		case <-onCloseFired:
		case <-time.After(time.Second):
			t.Fatal("onClose did not fire after re-entrant Close")
		}

		if onCloseRanBeforeHandlerReturn.Load() {
			t.Fatal("onClose ran synchronously before re-entrant handler returned")
		}
		if got := onCloseCalls.Load(); got != 1 {
			t.Fatalf("onClose calls = %d, want 1", got)
		}
		endpoint.deliver([]byte("after-reentrant-close"))
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("handler calls = %d, want 1", got)
		}
	})

	t.Run("concurrent deliver and close never overlap close callbacks", func(t *testing.T) {
		raceChannel, err := NewSecureRelayChannel(SecureRelayConfig{
			RelayURL:      "ws://relay.test",
			RelayJWT:      "token",
			StaticPrivate: mustGenerateKey(),
		})
		if err != nil {
			t.Fatalf("NewSecureRelayChannel: %v", err)
		}
		raceEndpoint := raceChannel.endpoints[multilane.LaneControl]

		var onCloseStarted atomic.Bool
		var activeHandlers atomic.Int32
		var startedAfterOnClose atomic.Int32
		var finishedAfterOnClose atomic.Int32
		var activeDuringOnClose atomic.Int32

		raceChannel.SetOnClose(func() {
			onCloseStarted.Store(true)
			if activeHandlers.Load() != 0 {
				activeDuringOnClose.Add(1)
			}
		})
		raceEndpoint.SetOnMessage(func([]byte) {
			if onCloseStarted.Load() {
				startedAfterOnClose.Add(1)
			}
			activeHandlers.Add(1)
			defer activeHandlers.Add(-1)
			runtime.Gosched()
			if onCloseStarted.Load() {
				finishedAfterOnClose.Add(1)
			}
		})

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					raceEndpoint.deliver([]byte("msg"))
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.Gosched()
			_ = raceChannel.Close()
		}()
		wg.Wait()

		if !onCloseStarted.Load() {
			t.Fatal("onClose was not called")
		}
		if got := startedAfterOnClose.Load(); got != 0 {
			t.Fatalf("handlers started after onClose = %d, want 0", got)
		}
		if got := finishedAfterOnClose.Load(); got != 0 {
			t.Fatalf("handlers finished after onClose = %d, want 0", got)
		}
		if got := activeDuringOnClose.Load(); got != 0 {
			t.Fatalf("active handlers observed during onClose = %d, want 0", got)
		}

		var afterRace atomic.Int32
		raceEndpoint.SetOnMessage(func([]byte) {
			afterRace.Add(1)
		})
		raceEndpoint.deliver([]byte("after-race-close"))
		if got := afterRace.Load(); got != 0 {
			t.Fatalf("delivered after concurrent Close = %d, want 0", got)
		}
	})
}

func TestSecureRelayChannel_HandshakeAndRoundTrip(t *testing.T) {
	serverStatic := mustGenerateKey()
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		_, helloBytes, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}
		if !bytes.Contains(helloBytes, []byte(`"relay.jwt.token"`)) {
			t.Fatalf("unexpected hello payload: %s", string(helloBytes))
		}

		iSend, iRecv := mustInitiate(t, ctx, conn, serverStatic)
		textCipher, err := iSend.Encrypt(nil, nil, mustEnvelope(t, multilane.LaneControl, []byte(`{"type":"list_request","path":""}`)))
		if err != nil {
			t.Fatalf("Encrypt text: %v", err)
		}
		if err := conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameText, textCipher)); err != nil {
			t.Fatalf("Write encrypted text: %v", err)
		}

		_, replyFrame, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read encrypted reply: %v", err)
		}
		replyCipher, err := mustDecodeFramePayload(replyFrame, FrameText)
		if err != nil {
			t.Fatalf("Decode reply frame: %v", err)
		}
		replyPlain, err := iRecv.Decrypt(nil, nil, replyCipher)
		if err != nil {
			t.Fatalf("Decrypt reply: %v", err)
		}
		if len(replyPlain) < 1 || multilane.Lane(replyPlain[0]) != multilane.LaneControl || string(replyPlain[1:]) != `{"type":"hello"}` {
			t.Fatalf("reply envelope=%q", replyPlain)
		}
	}))
	defer relayServer.Close()

	channel, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}

	gotMessages := make(chan []byte, 1)
	channel.SetOnMessage(func(data []byte) { gotMessages <- append([]byte(nil), data...) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := channel.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer channel.Close()

	if got := <-gotMessages; string(got) != `{"type":"list_request","path":""}` {
		t.Fatalf("got message = %s", got)
	}
	if err := channel.SendText(`{"type":"hello"}`); err != nil {
		t.Fatalf("SendText: %v", err)
	}
}

func TestSecureRelayChannel_RequiresConfig(t *testing.T) {
	_, err := NewSecureRelayChannel(SecureRelayConfig{})
	if err == nil {
		t.Fatal("expected error for missing config")
	}
	if !strings.Contains(err.Error(), "missing required config") {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err = NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://test"})
	if err == nil {
		t.Fatal("expected error for missing RelayJWT")
	}

	_, err = NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws://test", RelayJWT: "token"})
	if err == nil {
		t.Fatal("expected error for missing StaticPrivate")
	}
}

func TestSecureRelayChannel_SendBinary(t *testing.T) {
	serverStatic := mustGenerateKey()

	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		// Read hello
		_, _, err = conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read hello: %v", err)
		}

		// Run handshake as initiator
		iSend, iRecv := mustInitiate(t, ctx, conn, serverStatic)

		// Receive binary message
		_, binFrame, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read binary: %v", err)
		}
		binCipher, err := mustDecodeFramePayload(binFrame, FrameBinary)
		if err != nil {
			t.Fatalf("Decode binary frame: %v", err)
		}
		binPlain, err := iRecv.Decrypt(nil, nil, binCipher)
		if err != nil {
			t.Fatalf("Decrypt binary: %v", err)
		}
		if len(binPlain) < 1 || multilane.Lane(binPlain[0]) != multilane.LaneMedia || string(binPlain[1:]) != "binary-data" {
			t.Fatalf("binary envelope=%q", binPlain)
		}

		// Send reply
		replyCipher, _ := iSend.Encrypt(nil, nil, mustEnvelope(t, multilane.LaneMedia, []byte("ok")))
		conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameText, replyCipher))
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})

	gotMessages := make(chan []byte, 1)
	channel.Endpoint(multilane.LaneMedia).SetOnMessage(func(data []byte) { gotMessages <- data })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = channel.Start(ctx)
	defer channel.Close()

	// Send binary
	if err := channel.Endpoint(multilane.LaneMedia).SendBinaryClass(multilane.ClassThumbnail, []byte("binary-data")); err != nil {
		t.Fatalf("SendBinary: %v", err)
	}

	// Wait for reply
	select {
	case got := <-gotMessages:
		if string(got) != "ok" {
			t.Fatalf("unexpected reply: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for reply")
	}
}

func TestSecureRelayChannel_ConcurrentSendsAreSerialized(t *testing.T) {
	serverStatic := mustGenerateKey()

	const sends = 32
	received := make(chan []string, 1)
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.CloseNow()

		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("Read hello: %v", err)
		}

		_, iRecv := mustInitiate(t, ctx, conn, serverStatic)
		var out []string
		for i := 0; i < sends; i++ {
			_, frameBytes, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("Read encrypted frame %d: %v", i, err)
			}
			payload, err := mustDecodeFramePayload(frameBytes, FrameText)
			if err != nil {
				t.Fatalf("Decode encrypted frame %d: %v", i, err)
			}
			plain, err := iRecv.Decrypt(nil, nil, payload)
			if err != nil {
				t.Fatalf("Decrypt encrypted frame %d: %v", i, err)
			}
			if len(plain) < 1 {
				t.Fatalf("empty envelope frame %d", i)
			}
			lane, decoded := multilane.Lane(plain[0]), plain[1:]
			if lane != multilane.LaneMedia && lane != multilane.LaneBulk {
				t.Fatalf("envelope frame %d: lane=%d", i, lane)
			}
			out = append(out, fmt.Sprintf("%d:%s", lane, decoded))
		}
		received <- out
	}))
	defer relayServer.Close()

	channel, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := channel.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer channel.Close()

	var wg sync.WaitGroup
	for i := 0; i < sends; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lane := multilane.LaneMedia
			if i%2 == 1 {
				lane = multilane.LaneBulk
			}
			if err := channel.Endpoint(lane).SendText(fmt.Sprintf("msg-%02d", i)); err != nil {
				t.Errorf("SendText(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	select {
	case got := <-received:
		if len(got) != sends {
			t.Fatalf("received %d frames, want %d", len(got), sends)
		}
		seen := make(map[string]bool, sends)
		for _, msg := range got {
			seen[msg] = true
		}
		for i := 0; i < sends; i++ {
			lane := multilane.LaneMedia
			if i%2 == 1 {
				lane = multilane.LaneBulk
			}
			want := fmt.Sprintf("%d:msg-%02d", lane, i)
			if !seen[want] {
				t.Fatalf("missing %q in %#v", want, got)
			}
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for concurrent sends")
	}
}

func TestSecureRelayChannel_CloseCallsOnClose(t *testing.T) {
	serverStatic := mustGenerateKey()

	onCloseCalled := make(chan struct{}, 1)

	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, nil)
		defer conn.CloseNow()
		ctx := r.Context()
		// Read hello
		conn.Read(ctx)
		// Run handshake
		mustInitiate(t, ctx, conn, serverStatic)
		conn.Read(ctx)
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	channel.SetOnClose(func() { onCloseCalled <- struct{}{} })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = channel.Start(ctx)

	// Close the channel
	time.Sleep(100 * time.Millisecond) // let readLoop start
	channel.Close()

	select {
	case <-onCloseCalled:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("onClose was not called")
	}
}

func TestSecureRelayChannel_HandshakeFailure(t *testing.T) {
	serverStatic := mustGenerateKey()

	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, nil)
		defer conn.CloseNow()
		ctx := r.Context()
		conn.Read(ctx) // read hello

		// Send malformed handshake frame (wrong length)
		conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameHandshake, []byte("bad")))
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	closed := 0
	channel.SetOnClose(func() { closed++ })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := channel.Start(ctx)
	if err == nil {
		t.Fatal("expected handshake failure")
	}
	if !strings.Contains(err.Error(), "48-byte Noise handshake") {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = channel.Close()
	if closed != 1 {
		t.Fatalf("onClose calls = %d, want 1", closed)
	}
	if err := channel.Endpoint(multilane.LaneControl).SendText("after failed handshake"); err == nil {
		t.Fatal("scheduler remained usable after failed Noise handshake")
	}
}

func TestSecureRelayChannel_OnOpenCallback(t *testing.T) {
	serverStatic := mustGenerateKey()
	onOpenCalled := make(chan struct{}, 1)

	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, nil)
		defer conn.CloseNow()
		ctx := r.Context()
		conn.Read(ctx) // hello
		mustInitiate(t, ctx, conn, serverStatic)
		time.Sleep(500 * time.Millisecond)
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	channel.SetOnOpen(func() { onOpenCalled <- struct{}{} })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = channel.Start(ctx)
	defer channel.Close()

	select {
	case <-onOpenCalled:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("onOpen was not called")
	}
}

func TestSecureRelayChannel_InvalidEncryptedLaneClosesWholeSet(t *testing.T) {
	serverStatic := mustGenerateKey()
	onCloseCalled := make(chan struct{}, 1)

	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, nil)
		defer conn.CloseNow()
		ctx := r.Context()
		conn.Read(ctx) // hello
		iSend, _ := mustInitiate(t, ctx, conn, serverStatic)
		ciphertext, _ := iSend.Encrypt(nil, nil, []byte{0x03, 0x01})
		conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameBinary, ciphertext))
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws" + strings.TrimPrefix(relayServer.URL, "http"),
		RelayJWT:      "relay.jwt.token",
		StaticPrivate: serverStatic,
	})
	channel.SetOnClose(func() { onCloseCalled <- struct{}{} })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = channel.Start(ctx)

	select {
	case <-onCloseCalled:
		// success - one invalid encrypted lane closes the shared relay set
	case <-time.After(2 * time.Second):
		t.Fatal("onClose was not called after invalid encrypted lane")
	}
}

func TestSecureRelayChannelRejectsTrailingFrameInWebSocketMessage(t *testing.T) {
	serverStatic := mustGenerateKey()
	onCloseCalled := make(chan struct{}, 1)
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, nil)
		defer conn.CloseNow()
		ctx := r.Context()
		_, _, _ = conn.Read(ctx)
		iSend, _ := mustInitiate(t, ctx, conn, serverStatic)
		first, _ := iSend.Encrypt(nil, nil, mustEnvelope(t, multilane.LaneControl, []byte("one")))
		second, _ := iSend.Encrypt(nil, nil, mustEnvelope(t, multilane.LaneControl, []byte("two")))
		combined := append(mustFrame(FrameText, first), mustFrame(FrameText, second)...)
		_ = conn.Write(ctx, websocket.MessageBinary, combined)
	}))
	defer relayServer.Close()

	channel, _ := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL: "ws" + strings.TrimPrefix(relayServer.URL, "http"), RelayJWT: "relay.jwt.token", StaticPrivate: serverStatic,
	})
	channel.SetOnClose(func() { onCloseCalled <- struct{}{} })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := channel.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-onCloseCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("onClose was not called after trailing relay frame")
	}
}

// Helper functions for tests

func mustEnvelope(t *testing.T, lane multilane.Lane, payload []byte) []byte {
	t.Helper()
	return append([]byte{byte(lane)}, payload...)
}

func mustFrame(kind byte, payload []byte) []byte {
	frame, err := WriteFrame(kind, payload)
	if err != nil {
		panic(fmt.Sprintf("mustFrame: %v", err))
	}
	return frame
}

func mustDecodeFramePayload(raw []byte, wantKind byte) ([]byte, error) {
	if len(raw) < 5 {
		return nil, fmt.Errorf("frame too short")
	}
	kind := raw[0]
	length := int(binary.BigEndian.Uint32(raw[1:5]))
	if kind != wantKind {
		return nil, fmt.Errorf("unexpected frame kind: got 0x%02x want 0x%02x", kind, wantKind)
	}
	if len(raw) < 5+length {
		return nil, fmt.Errorf("incomplete frame payload")
	}
	return raw[5 : 5+length], nil
}

func mustGenerateKey() []byte {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return key.Bytes()
}

// mustInitiate plays the browser: sends msg1, reads msg2 and returns (send, recv) ciphers.
func mustInitiate(t *testing.T, ctx context.Context, conn *websocket.Conn, agentPrivate []byte) (*noise.CipherState, *noise.CipherState) {
	t.Helper()
	agent, err := staticKeypair(agentPrivate)
	if err != nil {
		t.Fatalf("staticKeypair: %v", err)
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noiseSuite, Pattern: noise.HandshakeNK, Initiator: true,
		Prologue: NoisePrologue, PeerStatic: agent.Public,
	})
	if err != nil {
		t.Fatalf("NewHandshakeState: %v", err)
	}
	msg1, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		t.Fatalf("WriteMessage msg1: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameHandshake, msg1)); err != nil {
		t.Fatalf("Write msg1: %v", err)
	}
	_, msg2Frame, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("Read msg2: %v", err)
	}
	msg2, err := mustDecodeFramePayload(msg2Frame, FrameHandshake)
	if err != nil {
		t.Fatalf("Decode msg2: %v", err)
	}
	_, send, recv, err := hs.ReadMessage(nil, msg2)
	if err != nil {
		t.Fatalf("ReadMessage msg2: %v", err)
	}
	return send, recv
}

func TestSecureRelayHandshakeTimesOutWithBackgroundContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Read hello and then stall without sending Noise msg1.
		_, _, _ = conn.Read(r.Context())
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ch, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:         wsURL,
		RelayJWT:         "token",
		StaticPrivate:    mustGenerateKey(),
		HandshakeTimeout: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}

	start := time.Now()
	err = ch.Start(context.Background())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected handshake timeout error when peer stalls msg1")
	}
	if !strings.Contains(err.Error(), "read msg1") {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("handshake took %s, expected prompt timeout", elapsed)
	}
}

func TestSecureRelayDefaultHandshakeTimeoutCoversFallbackWindow(t *testing.T) {
	const (
		serverPendingWaitWindow = 45 * time.Second
		browserDirectTimeout    = 10 * time.Second
	)
	ch, err := NewSecureRelayChannel(SecureRelayConfig{
		RelayURL:      "ws://relay.test",
		RelayJWT:      "token",
		StaticPrivate: mustGenerateKey(),
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}
	got := ch.handshakeTimeout()
	if got != DefaultHandshakeTimeout {
		t.Fatalf("handshakeTimeout() = %s, want %s", got, DefaultHandshakeTimeout)
	}
	if got <= serverPendingWaitWindow {
		t.Fatalf("default handshake timeout %s must exceed server pending wait window %s", got, serverPendingWaitWindow)
	}
	if got <= browserDirectTimeout {
		t.Fatalf("default handshake timeout %s must exceed browser direct timeout %s", got, browserDirectTimeout)
	}
	if defaultHandshakeWriteTimeout <= 0 || defaultHandshakeWriteTimeout >= got {
		t.Fatalf("defaultHandshakeWriteTimeout %s must be positive and shorter than %s", defaultHandshakeWriteTimeout, got)
	}
}
