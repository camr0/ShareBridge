package handler

import (
	"net/http"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

const verificationPruneThreshold = 256

// GuardVerificationResend enforces a per-record resend cooldown synchronously
// before PocketBase dispatches its async verification email. PocketBase v0.40.6
// only records its resend key after SMTP completes, leaving a concurrent race.
func GuardVerificationResend(cooldown time.Duration) func(*core.RecordRequestVerificationRequestEvent) error {
	var (
		mu       sync.Mutex
		nextSend = make(map[string]time.Time)
	)
	return func(e *core.RecordRequestVerificationRequestEvent) error {
		if e.Record == nil || e.Record.Verified() {
			return e.NoContent(http.StatusNoContent)
		}

		key := e.Record.Collection().Id + ":" + e.Record.Id
		now := time.Now()

		mu.Lock()
		if len(nextSend) >= verificationPruneThreshold {
			for k, until := range nextSend {
				if !now.Before(until) {
					delete(nextSend, k)
				}
			}
		}
		if until, exists := nextSend[key]; exists && now.Before(until) {
			mu.Unlock()
			return e.NoContent(http.StatusNoContent)
		}
		nextSend[key] = now.Add(cooldown)
		mu.Unlock()

		err := e.Next()
		if err != nil {
			mu.Lock()
			delete(nextSend, key)
			mu.Unlock()
		}
		return err
	}
}
