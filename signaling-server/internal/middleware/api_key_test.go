package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"sharebridge/server/migrations"
)

func setupTestApp(t *testing.T) (core.App, func()) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)

	// Bootstrap the app and run system migrations
	err = testApp.Bootstrap()
	require.NoError(t, err)
	err = testApp.RunSystemMigrations()
	require.NoError(t, err)

	// Run our custom migrations
	err = migrations.CreateCollections(testApp)
	require.NoError(t, err)

	cleanup := func() { testApp.Cleanup() }
	return testApp, cleanup
}

func createTestUser(app core.App, email string) (*core.Record, error) {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}

	user := core.NewRecord(usersCol)
	user.SetEmail(email)
	user.SetPassword("testpassword123")
	user.SetVerified(true)
	if err := app.Save(user); err != nil {
		return nil, err
	}
	return user, nil
}

func createTestAPIKey(app core.App, userID string, secret string) (*core.Record, error) {
	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	if err != nil {
		return nil, err
	}

	// Save first to get the record ID, then hash fullKey = record.Id + "." + secret.
	// This matches the production CreateAPIKey handler.
	record := core.NewRecord(apiKeysCol)
	record.Set("account_id", userID)
	record.Set("is_active", true)
	record.Set("label", "test key")
	if err := app.Save(record); err != nil {
		return nil, err
	}

	fullKey := record.Id + "." + secret
	hash, err := bcrypt.GenerateFromPassword([]byte(fullKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	record.Set("key_hash", string(hash))
	if err := app.Save(record); err != nil {
		return nil, err
	}
	return record, nil
}

func TestAPIKeyAuth_ValidKey(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	// Create a test user and API key
	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)

	secret := "testsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	// Build the full API key: record_id.secret
	fullKey := apiKey.Id + "." + secret

	// Create handler that checks context values
	var capturedAPIKeyID, capturedAccountID string
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAPIKeyID = GetAPIKeyID(r.Context())
		capturedAccountID = GetAccountID(r.Context())
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	// Create router with middleware
	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, apiKey.Id, capturedAPIKeyID)
	assert.Equal(t, user.Id, capturedAccountID)
}

func TestAPIKeyAuth_InvalidKey(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer invalid")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAPIKeyAuth_MissingKey(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAPIKeyAuth_InactiveKey(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	// Create a test user and API key
	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)

	secret := "testsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	// Deactivate the key
	apiKey.Set("is_active", false)
	err = app.Save(apiKey)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAPIKeyAuth_WrongSecret(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	// Create a test user and API key
	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)

	secret := "testsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	// Use wrong secret
	fullKey := apiKey.Id + "." + "wrongsecret"

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAPIKeyAuth_UpdatesLastUsedAt(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	// Create a test user and API key
	user, err := createTestUser(app, "test@example.com")
	require.NoError(t, err)

	secret := "testsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	// Set last_used_at to a past time
	pastTime := types.NowDateTime().Add(-time.Hour)
	apiKey.Set("last_used_at", pastTime)
	err = app.Save(apiKey)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	authMiddleware := APIKeyAuth(app)
	router := authMiddleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	// Reload the API key record and check last_used_at was updated
	updatedKey, err := app.FindRecordById("api_keys", apiKey.Id)
	require.NoError(t, err)

	lastUsed := updatedKey.GetDateTime("last_used_at")
	assert.False(t, lastUsed.IsZero())
	assert.True(t, lastUsed.Time().After(pastTime.Time()))
}

func TestUpdateAPIKeyLastUsed_DoesNotReactivateRevokedKey(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "revoked-last-used@example.com")
	require.NoError(t, err)

	apiKey, err := createTestAPIKey(app, user.Id, "secret123")
	require.NoError(t, err)

	pastTime := types.NowDateTime().Add(-time.Hour)
	apiKey.Set("last_used_at", pastTime)
	apiKey.Set("is_active", false)
	require.NoError(t, app.Save(apiKey))

	active, err := updateAPIKeyLastUsed(app, apiKey.Id, types.NowDateTime())
	require.NoError(t, err)
	assert.False(t, active)

	reloaded, err := app.FindRecordById("api_keys", apiKey.Id)
	require.NoError(t, err)
	assert.False(t, reloaded.GetBool("is_active"))
	assert.Equal(t, pastTime.String(), reloaded.GetDateTime("last_used_at").String())
}

func TestAPIKeyAuth_AuthorizationBearerHeader(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "bearer@example.com")
	require.NoError(t, err)

	secret := "bearersecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	var capturedAPIKeyID, capturedAccountID string
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAPIKeyID = GetAPIKeyID(r.Context())
		capturedAccountID = GetAccountID(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	router := APIKeyAuth(app)(testHandler)
	req := httptest.NewRequest("GET", "/ws/agent", nil)
	req.Header.Set("Authorization", "Bearer "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, apiKey.Id, capturedAPIKeyID)
	assert.Equal(t, user.Id, capturedAccountID)
}

func TestAPIKeyAuth_QueryParamDisabledByDefault(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "redact@example.com")
	require.NoError(t, err)

	secret := "redactsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called when query param auth is disabled")
	})

	router := APIKeyAuth(app)(testHandler)
	req := httptest.NewRequest("GET", "/ws/agent?api_key="+fullKey+"&v=1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotContains(t, req.URL.RequestURI(), fullKey)
	assert.NotContains(t, req.RequestURI, fullKey)
	assert.Equal(t, "REDACTED", req.URL.Query().Get("api_key"))
	assert.Equal(t, "1", req.URL.Query().Get("v"))
}

func TestAPIKeyAuth_QueryParamAllowedWhenOptedIn(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "legacy-opt-in@example.com")
	require.NoError(t, err)

	secret := "legacysecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	router := APIKeyAuthWithOptions(app, APIKeyAuthOptions{AllowQueryParam: true})(testHandler)
	req := httptest.NewRequest("GET", "/ws/agent?api_key="+fullKey+"&v=1", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, req.URL.RequestURI(), fullKey)
	assert.NotContains(t, req.RequestURI, fullKey)
	assert.Equal(t, "REDACTED", req.URL.Query().Get("api_key"))
	assert.Equal(t, "1", req.URL.Query().Get("v"))
}

func TestBcryptLimiter_EnforcesBoundsAndRecovers(t *testing.T) {
	limiter := newBcryptLimiter(APIKeyAuthOptions{
		MaxConcurrentBcrypt: 1,
		MaxBcryptWaiters:    1,
		BcryptWaitTimeout:   50 * time.Millisecond,
	})

	release1, ok := limiter.acquire(context.Background())
	require.True(t, ok)

	// One waiter enters the queue and times out while the slot stays held.
	_, ok = limiter.acquire(context.Background())
	assert.False(t, ok)

	// Verify immediate rejection when waiter cap is saturated.
	releaseDone := make(chan struct{})
	go func() {
		defer close(releaseDone)
		rel, acquired := limiter.acquire(context.Background())
		assert.True(t, acquired)
		if rel != nil {
			rel()
		}
	}()
	time.Sleep(10 * time.Millisecond)
	_, ok = limiter.acquire(context.Background())
	assert.False(t, ok)

	release1()
	<-releaseDone
}

func TestBcryptLimiter_ContextCancellation(t *testing.T) {
	limiter := newBcryptLimiter(APIKeyAuthOptions{
		MaxConcurrentBcrypt: 1,
		MaxBcryptWaiters:    1,
		BcryptWaitTimeout:   5 * time.Second,
	})

	release, ok := limiter.acquire(context.Background())
	require.True(t, ok)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok = limiter.acquire(ctx)
	assert.False(t, ok)
}

func TestAPIKeyAuth_RejectsMalformedAuthorizationHeader(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "malformed@example.com")
	require.NoError(t, err)

	secret := "malformedsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	fullKey := apiKey.Id + "." + secret

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called with malformed Authorization header")
	})

	router := APIKeyAuth(app)(testHandler)
	req := httptest.NewRequest("GET", "/ws/agent?api_key="+fullKey, nil)
	req.Header.Set("Authorization", "Basic "+fullKey)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotContains(t, req.URL.RequestURI(), fullKey)
}

func TestRedactAPIKeyInRequest_FailsClosedOnMalformedQuery(t *testing.T) {
	req := httptest.NewRequest("GET", "/ws/agent?api_key=%ZZsecret_value", nil)
	redactAPIKeyInRequest(req)
	assert.Empty(t, req.URL.RawQuery)
	assert.NotContains(t, req.URL.RequestURI(), "secret_value")
	assert.NotContains(t, req.RequestURI, "secret_value")
}

func TestRedactOAuthCallbackQuery(t *testing.T) {
	t.Run("redacts code and state on /oauth2/callback", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/oauth2/callback?code=secret-code&state=secret-state&error=access_denied", nil)
		redactAPIKeyInRequest(req)
		assert.NotContains(t, req.URL.RequestURI(), "secret-code")
		assert.NotContains(t, req.URL.RequestURI(), "secret-state")
		assert.NotContains(t, req.RequestURI, "secret-code")
		assert.NotContains(t, req.RequestURI, "secret-state")
		assert.Equal(t, "REDACTED", req.URL.Query().Get("code"))
		assert.Equal(t, "REDACTED", req.URL.Query().Get("state"))
		assert.Equal(t, "access_denied", req.URL.Query().Get("error"))
	})

	t.Run("does not redact code and state on other paths", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/join?code=abc&state=xyz", nil)
		redactAPIKeyInRequest(req)
		assert.Equal(t, "abc", req.URL.Query().Get("code"))
		assert.Equal(t, "xyz", req.URL.Query().Get("state"))
	})

	t.Run("fails closed on malformed query on /oauth2/callback", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/oauth2/callback?code=%ZZsecret-code&state=secret-state", nil)
		redactAPIKeyInRequest(req)
		assert.Empty(t, req.URL.RawQuery)
		assert.NotContains(t, req.URL.RequestURI(), "secret-code")
		assert.NotContains(t, req.RequestURI, "secret-state")
	})
}

func TestAPIKeyAuth_EmptyOrDuplicateAuthHeadersDoNotFallback(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "dup@example.com")
	require.NoError(t, err)

	secret := "dupsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)
	fullKey := apiKey.Id + "." + secret

	router := APIKeyAuth(app)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	}))

	// Explicitly empty Authorization header must not fall back to query param.
	emptyReq := httptest.NewRequest("GET", "/ws/agent?api_key="+fullKey, nil)
	emptyReq.Header.Add("Authorization", "")
	emptyRec := httptest.NewRecorder()
	router.ServeHTTP(emptyRec, emptyReq)
	assert.Equal(t, http.StatusUnauthorized, emptyRec.Code)
	assert.NotContains(t, emptyReq.URL.RequestURI(), fullKey)

	// Duplicate Authorization headers must be rejected even if the first is valid.
	dupReq := httptest.NewRequest("GET", "/ws/agent", nil)
	dupReq.Header.Add("Authorization", "Bearer "+fullKey)
	dupReq.Header.Add("Authorization", "Bearer other.key")
	dupRec := httptest.NewRecorder()
	router.ServeHTTP(dupRec, dupReq)
	assert.Equal(t, http.StatusUnauthorized, dupRec.Code)
}

func TestAPIKeyAuth_RejectsUnverifiedUser(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "unverified@example.com")
	require.NoError(t, err)
	user.SetVerified(false)
	require.NoError(t, app.Save(user))

	secret := "unverifiedsecret123"
	apiKey, err := createTestAPIKey(app, user.Id, secret)
	require.NoError(t, err)

	pastTime := types.NowDateTime().Add(-time.Hour)
	apiKey.Set("last_used_at", pastTime)
	require.NoError(t, app.Save(apiKey))

	router := APIKeyAuth(app)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called for unverified user")
	}))

	req := httptest.NewRequest(http.MethodGet, "/ws/agent", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey.Id+"."+secret)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "email verification required")

	reloaded, err := app.FindRecordById("api_keys", apiKey.Id)
	require.NoError(t, err)
	assert.Equal(t, pastTime.String(), reloaded.GetDateTime("last_used_at").String())
}

func TestAPIKeyAuth_Returns429WhenBcryptLimiterSaturated(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "ratelimit@example.com")
	require.NoError(t, err)

	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)

	record := core.NewRecord(apiKeysCol)
	record.Set("account_id", user.Id)
	record.Set("is_active", true)
	record.Set("label", "slow key")
	require.NoError(t, app.Save(record))

	fullKey := record.Id + ".slowsecret123"
	hash, err := bcrypt.GenerateFromPassword([]byte(fullKey), 12)
	require.NoError(t, err)
	record.Set("key_hash", string(hash))
	require.NoError(t, app.Save(record))

	router := APIKeyAuthWithOptions(app, APIKeyAuthOptions{
		MaxConcurrentBcrypt: 1,
		MaxBcryptWaiters:    -1, // disable waiter queue so saturation returns 429 immediately
		BcryptWaitTimeout:   50 * time.Millisecond,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	const numRequests = 6
	results := make([]*httptest.ResponseRecorder, numRequests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numRequests)
	for i := range numRequests {
		go func(idx int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest("GET", "/ws/agent", nil)
			req.Header.Set("Authorization", "Bearer "+fullKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			results[idx] = rec
		}(i)
	}
	close(start)
	wg.Wait()

	saw200 := false
	saw429 := false
	for _, rec := range results {
		switch rec.Code {
		case http.StatusOK:
			saw200 = true
		case http.StatusTooManyRequests:
			saw429 = true
			assert.Equal(t, "1", rec.Header().Get("Retry-After"))
		default:
			t.Fatalf("unexpected status code %d: %s", rec.Code, rec.Body.String())
		}
	}
	assert.True(t, saw200, "expected at least one request to succeed")
	assert.True(t, saw429, "expected at least one request to be rate-limited with 429")
}
