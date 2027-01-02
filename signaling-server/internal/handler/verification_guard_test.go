package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func triggerVerificationGuard(
	guard func(*core.RecordRequestVerificationRequestEvent) error,
	record *core.Record,
	next func(*core.RecordRequestVerificationRequestEvent) error,
) (*httptest.ResponseRecorder, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/collections/users/request-verification", nil)
	ev := &core.RecordRequestVerificationRequestEvent{
		RequestEvent: &core.RequestEvent{},
		Record:       record,
	}
	ev.Request = req
	ev.Response = rec

	var h hook.Hook[*core.RecordRequestVerificationRequestEvent]
	h.BindFunc(guard)
	if next == nil {
		next = func(*core.RecordRequestVerificationRequestEvent) error { return nil }
	}
	err := h.Trigger(ev, next)
	return rec, err
}

func TestGuardVerificationResend_DeduplicatesConcurrentRequests(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "verify-race@example.com")
	require.NoError(t, err)
	user.SetVerified(false)
	require.NoError(t, app.Save(user))

	guard := GuardVerificationResend(2 * time.Minute)

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	const n = 10
	codes := make([]int, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			rec, err := triggerVerificationGuard(guard, user, func(*core.RecordRequestVerificationRequestEvent) error {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return nil
			})
			assert.NoError(t, err)
			codes[idx] = rec.Code
		}(i)
	}

	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load())
	suppressed := 0
	for _, code := range codes {
		if code == http.StatusNoContent {
			suppressed++
		}
	}
	assert.Equal(t, n-1, suppressed)
}

func TestGuardVerificationResend_VerifiedRecordSkipsNext(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "verified@example.com")
	require.NoError(t, err)
	user.SetVerified(true)
	require.NoError(t, app.Save(user))

	guard := GuardVerificationResend(2 * time.Minute)
	called := false
	rec, err := triggerVerificationGuard(guard, user, func(*core.RecordRequestVerificationRequestEvent) error {
		called = true
		return nil
	})

	require.NoError(t, err)
	assert.False(t, called)
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func TestGuardVerificationResend_AllowsAfterExpiryOrError(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "retry@example.com")
	require.NoError(t, err)
	user.SetVerified(false)
	require.NoError(t, app.Save(user))

	guard := GuardVerificationResend(30 * time.Millisecond)

	// Error clears cooldown immediately so retry succeeds.
	sentinel := errors.New("boom")
	_, err = triggerVerificationGuard(guard, user, func(*core.RecordRequestVerificationRequestEvent) error {
		return sentinel
	})
	assert.ErrorIs(t, err, sentinel)

	var calls int
	_, err = triggerVerificationGuard(guard, user, func(*core.RecordRequestVerificationRequestEvent) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)

	// After cooldown expires, another request proceeds.
	time.Sleep(40 * time.Millisecond)
	_, err = triggerVerificationGuard(guard, user, func(*core.RecordRequestVerificationRequestEvent) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}
