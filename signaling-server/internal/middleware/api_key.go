package middleware

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"golang.org/x/crypto/bcrypt"
)

const (
	defaultMaxConcurrentBcrypt = 4
	defaultMaxBcryptWaiters    = 16
	defaultBcryptWaitTimeout   = 500 * time.Millisecond
)

// APIKeyAuthOptions configures APIKeyAuthWithOptions.
// The zero value uses safe defaults: query-string keys disabled and bounded bcrypt concurrency.
type APIKeyAuthOptions struct {
	AllowQueryParam     bool
	MaxConcurrentBcrypt int
	MaxBcryptWaiters    int
	BcryptWaitTimeout   time.Duration
}

type bcryptLimiter struct {
	sem         chan struct{}
	waiters     atomic.Int64
	maxWaiters  int64
	waitTimeout time.Duration
}

func newBcryptLimiter(opts APIKeyAuthOptions) *bcryptLimiter {
	maxConcurrent := opts.MaxConcurrentBcrypt
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentBcrypt
	}
	maxWaiters := opts.MaxBcryptWaiters
	if maxWaiters < 0 {
		maxWaiters = 0
	} else if maxWaiters == 0 {
		maxWaiters = defaultMaxBcryptWaiters
	}
	waitTimeout := opts.BcryptWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultBcryptWaitTimeout
	}
	return &bcryptLimiter{
		sem:         make(chan struct{}, maxConcurrent),
		maxWaiters:  int64(maxWaiters),
		waitTimeout: waitTimeout,
	}
}

func (l *bcryptLimiter) acquire(ctx context.Context) (func(), bool) {
	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, true
	default:
	}

	if l.waiters.Add(1) > l.maxWaiters {
		l.waiters.Add(-1)
		return nil, false
	}
	defer l.waiters.Add(-1)

	timer := time.NewTimer(l.waitTimeout)
	defer timer.Stop()

	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// RedactAPIKeyQuery redacts sensitive query parameters (legacy api_key
// everywhere, and OAuth code/state on /oauth2/callback) after request handling
// completes so PocketBase's activity logger never records raw secrets.
func RedactAPIKeyQuery(e *core.RequestEvent) error {
	defer redactAPIKeyInRequest(e.Request)
	return e.Next()
}

func redactAPIKeyInRequest(r *http.Request) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// Fail closed: malformed queries can hide sensitive parameters.
		r.URL.RawQuery = ""
		r.RequestURI = r.URL.RequestURI()
		return
	}
	changed := false
	if q.Has("api_key") {
		q.Set("api_key", "REDACTED")
		changed = true
	}
	if r.URL.Path == "/oauth2/callback" {
		for _, param := range []string{"code", "state"} {
			if q.Has(param) {
				q.Set(param, "REDACTED")
				changed = true
			}
		}
	}
	if !changed {
		return
	}
	r.URL.RawQuery = q.Encode()
	r.RequestURI = r.URL.RequestURI()
}

func extractAPIKey(r *http.Request, allowQueryParam bool) string {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		if len(values) != 1 {
			return ""
		}
		scheme, token, ok := strings.Cut(strings.TrimSpace(values[0]), " ")
		if ok && strings.EqualFold(scheme, "bearer") {
			return strings.TrimSpace(token)
		}
		return ""
	}
	if !allowQueryParam {
		return ""
	}
	return r.URL.Query().Get("api_key")
}

// APIKeyAuth extracts and validates an API key from the Authorization Bearer header.
// Legacy ?api_key= query-string authentication is disabled by default; use
// APIKeyAuthWithOptions to opt in explicitly.
func APIKeyAuth(app core.App) func(http.Handler) http.Handler {
	return APIKeyAuthWithOptions(app, APIKeyAuthOptions{})
}

// APIKeyAuthWithOptions extracts and validates an API key in <record_id>.<secret> format,
// bounding concurrent bcrypt comparisons to protect against CPU denial of service.
// Returns 403 if the owning account's email is not verified.
func APIKeyAuthWithOptions(app core.App, opts APIKeyAuthOptions) func(http.Handler) http.Handler {
	limiter := newBcryptLimiter(opts)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiKeyFull := extractAPIKey(r, opts.AllowQueryParam)
			redactAPIKeyInRequest(r)
			if apiKeyFull == "" {
				http.Error(w, `{"error":"api_key required"}`, http.StatusUnauthorized)
				return
			}

			recordID, _, ok := splitAPIKey(apiKeyFull)
			if !ok {
				http.Error(w, `{"error":"invalid api_key format"}`, http.StatusUnauthorized)
				return
			}

			record, err := app.FindRecordById("api_keys", recordID)
			if err != nil {
				http.Error(w, `{"error":"invalid api_key"}`, http.StatusUnauthorized)
				return
			}

			if !record.GetBool("is_active") {
				http.Error(w, `{"error":"api_key inactive"}`, http.StatusUnauthorized)
				return
			}

			storedHash := record.GetString("key_hash")
			bcryptErr, limited := func() (error, bool) {
				release, ok := limiter.acquire(r.Context())
				if !ok {
					return nil, true
				}
				defer release()
				return bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(apiKeyFull)), false
			}()
			if limited {
				if r.Context().Err() != nil {
					return
				}
				w.Header().Set("Retry-After", "1")
				http.Error(w, `{"error":"too many authentication requests"}`, http.StatusTooManyRequests)
				return
			}
			if bcryptErr != nil {
				http.Error(w, `{"error":"invalid api_key"}`, http.StatusUnauthorized)
				return
			}

			// Get account_id from the relation field
			accountID := ""
			if relRecord := record.ExpandedOne("account_id"); relRecord != nil {
				accountID = relRecord.Id
			} else {
				// Fallback: get the raw value if expansion didn't work
				accountID = record.GetString("account_id")
			}
			if accountID == "" {
				http.Error(w, `{"error":"invalid api_key"}`, http.StatusUnauthorized)
				return
			}
			user, err := app.FindRecordById("users", accountID)
			if err != nil {
				http.Error(w, `{"error":"invalid api_key"}`, http.StatusUnauthorized)
				return
			}
			if !user.Verified() {
				http.Error(w, `{"error":"email verification required"}`, http.StatusForbidden)
				return
			}

			// Update only last_used_at for active keys so a concurrent revocation
			// during bcrypt verification cannot be overwritten by a stale save.
			if active, err := updateAPIKeyLastUsed(app, record.Id, types.NowDateTime()); err != nil {
				// Log but don't fail the request - the key is valid
				_ = err
			} else if !active {
				http.Error(w, `{"error":"api_key inactive"}`, http.StatusUnauthorized)
				return
			}

			// Store api_key_id and account_id in request context
			ctx := r.Context()
			ctx = withAPIKeyID(ctx, record.Id)
			ctx = WithAccountID(ctx, accountID)

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// updateAPIKeyLastUsed updates last_used_at only if the key is still active,
// avoiding overwriting a concurrent revocation with a stale record save.
func updateAPIKeyLastUsed(app core.App, id string, now types.DateTime) (bool, error) {
	res, err := app.DB().
		NewQuery(`UPDATE api_keys SET last_used_at = {:now} WHERE id = {:id} AND is_active = true`).
		Bind(dbx.Params{"now": now, "id": id}).
		Execute()
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return true, nil
	}
	return rows > 0, nil
}

// splitAPIKey parses the API key format <record_id>.<secret>
// Returns the recordID, secret, and true if parsing succeeds.
func splitAPIKey(fullKey string) (recordID, secret string, ok bool) {
	dotIdx := strings.LastIndex(fullKey, ".")
	if dotIdx == -1 || dotIdx == len(fullKey)-1 {
		return "", "", false
	}
	return fullKey[:dotIdx], fullKey[dotIdx+1:], true
}

// contextKey is a private type for context keys to avoid collisions
type contextKey string

const (
	apiKeyIDContextKey  contextKey = "api_key_id"
	accountIDContextKey contextKey = "account_id"
)

// withAPIKeyID returns a new context with the API key ID.
func withAPIKeyID(ctx context.Context, apiKeyID string) context.Context {
	return context.WithValue(ctx, apiKeyIDContextKey, apiKeyID)
}

// WithAccountID returns a new context with the account ID.
func WithAccountID(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, accountIDContextKey, accountID)
}

// GetAPIKeyID retrieves the API key ID from the request context.
// Returns empty string if not found.
func GetAPIKeyID(ctx context.Context) string {
	if id, ok := ctx.Value(apiKeyIDContextKey).(string); ok {
		return id
	}
	return ""
}

// GetAccountID retrieves the account ID from the request context.
// Returns empty string if not found.
func GetAccountID(ctx context.Context) string {
	if id, ok := ctx.Value(accountIDContextKey).(string); ok {
		return id
	}
	return ""
}
