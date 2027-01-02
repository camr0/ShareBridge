package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sharebridge/server/internal/hub"
)

func TestListAPIKeys_ReturnsOnlyAuthenticatedUsersKeys(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice-list@example.com")
	require.NoError(t, err)
	bob, err := createTestUser(app, "bob-list@example.com")
	require.NoError(t, err)

	aliceKey, err := createTestAPIKey(app, alice.Id, "alice-secret")
	require.NoError(t, err)
	_, err = createTestAPIKey(app, bob.Id, "bob-secret")
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	recorder := httptest.NewRecorder()

	requestEvent := new(core.RequestEvent)
	requestEvent.App = app
	requestEvent.Request = request
	requestEvent.Response = recorder
	requestEvent.Auth = alice

	err = ListAPIKeys(app)(requestEvent)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var response []APIKeyListItem
	err = json.Unmarshal(recorder.Body.Bytes(), &response)
	require.NoError(t, err)
	require.Len(t, response, 1)
	require.Equal(t, aliceKey.Id, response[0].ID)
	require.Equal(t, "test key", response[0].Label)
	require.True(t, response[0].IsActive)
	require.False(t, response[0].CreatedAt.IsZero())
}

func TestRotateAPIKey_TransfersSessionsAndRevokesOldKey(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice-rotate@example.com")
	require.NoError(t, err)

	oldKey, err := createTestAPIKey(app, alice.Id, "old-secret")
	require.NoError(t, err)
	session, err := createTestSession(app, oldKey.Id, "agent-1", "ROTATE01")
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodPost, "/api/keys/"+oldKey.Id+"/rotate", bytes.NewBufferString(`{"label":"replacement key"}`))
	request.SetPathValue("id", oldKey.Id)
	recorder := httptest.NewRecorder()

	requestEvent := new(core.RequestEvent)
	requestEvent.App = app
	requestEvent.Request = request
	requestEvent.Response = recorder
	requestEvent.Auth = alice

	sessionHub := hub.New()
	err = RotateAPIKey(app, sessionHub)(requestEvent)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())

	var response CreateAPIKeyResponse
	err = json.Unmarshal(recorder.Body.Bytes(), &response)
	require.NoError(t, err)
	require.NotEmpty(t, response.ID)
	require.NotEmpty(t, response.Key)
	require.Equal(t, "test key", response.Label)

	oldKeyRecord, err := app.FindRecordById("api_keys", oldKey.Id)
	require.NoError(t, err)
	assert.False(t, oldKeyRecord.GetBool("is_active"))

	newKeyRecord, err := app.FindRecordById("api_keys", response.ID)
	require.NoError(t, err)
	assert.True(t, newKeyRecord.GetBool("is_active"))
	assert.Equal(t, "test key", newKeyRecord.GetString("label"))

	sessionRecord, err := app.FindRecordById("sessions", session.Id)
	require.NoError(t, err)
	assert.Equal(t, response.ID, sessionRecord.GetString("api_key_id"))
}

func TestCreateAPIKey_EnforcesActiveKeyCapPerAccount(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice-cap@example.com")
	require.NoError(t, err)
	bob, err := createTestUser(app, "bob-cap@example.com")
	require.NoError(t, err)

	callCreate := func(user *core.Record, label string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"label":%q}`, label)
		req := httptest.NewRequest(http.MethodPost, "/api/keys", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		ev := new(core.RequestEvent)
		ev.App = app
		ev.Request = req
		ev.Response = rec
		ev.Auth = user
		require.NoError(t, CreateAPIKey(app)(ev))
		return rec
	}

	var createdIDs []string
	for i := 1; i <= maxActiveAPIKeys; i++ {
		rec := callCreate(alice, fmt.Sprintf("key-%d", i))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp CreateAPIKeyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		createdIDs = append(createdIDs, resp.ID)
	}

	// 6th active key for alice is rejected with 409 and does not create a record.
	rec := callCreate(alice, "key-6")
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var errResp map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, errMaxActiveAPIKeys.Error(), errResp["error"])

	activeCount, err := app.CountRecords("api_keys", dbx.HashExp{"account_id": alice.Id, "is_active": true})
	require.NoError(t, err)
	assert.Equal(t, int64(maxActiveAPIKeys), activeCount)

	// Another account can still create keys independently.
	bobRec := callCreate(bob, "bob-key-1")
	require.Equal(t, http.StatusCreated, bobRec.Code, bobRec.Body.String())

	// Revoking one active key frees a slot for alice.
	revokeReq := httptest.NewRequest(http.MethodDelete, "/api/keys/"+createdIDs[0], nil)
	revokeReq.SetPathValue("id", createdIDs[0])
	revokeRec := httptest.NewRecorder()
	revokeEv := new(core.RequestEvent)
	revokeEv.App = app
	revokeEv.Request = revokeReq
	revokeEv.Response = revokeRec
	revokeEv.Auth = alice
	require.NoError(t, RevokeAPIKey(app, hub.New())(revokeEv))
	require.Equal(t, http.StatusOK, revokeRec.Code, revokeRec.Body.String())

	replacementRec := callCreate(alice, "key-replacement")
	require.Equal(t, http.StatusCreated, replacementRec.Code, replacementRec.Body.String())

	activeCount, err = app.CountRecords("api_keys", dbx.HashExp{"account_id": alice.Id, "is_active": true})
	require.NoError(t, err)
	assert.Equal(t, int64(maxActiveAPIKeys), activeCount)
}

func TestRotateAPIKey_SucceedsWhenAccountAtActiveKeyCap(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice-rotate-cap@example.com")
	require.NoError(t, err)

	var keys []*core.Record
	for i := 1; i <= maxActiveAPIKeys; i++ {
		key, err := createTestAPIKey(app, alice.Id, fmt.Sprintf("secret-%d", i))
		require.NoError(t, err)
		keys = append(keys, key)
	}

	targetKey := keys[0]
	req := httptest.NewRequest(http.MethodPost, "/api/keys/"+targetKey.Id+"/rotate", nil)
	req.SetPathValue("id", targetKey.Id)
	rec := httptest.NewRecorder()

	ev := new(core.RequestEvent)
	ev.App = app
	ev.Request = req
	ev.Response = rec
	ev.Auth = alice

	require.NoError(t, RotateAPIKey(app, hub.New())(ev))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	activeCount, err := app.CountRecords("api_keys", dbx.HashExp{"account_id": alice.Id, "is_active": true})
	require.NoError(t, err)
	assert.Equal(t, int64(maxActiveAPIKeys), activeCount)

	oldKeyRecord, err := app.FindRecordById("api_keys", targetKey.Id)
	require.NoError(t, err)
	assert.False(t, oldKeyRecord.GetBool("is_active"))
}

func TestRotateAPIKey_ConcurrentRotationsDoNotExceedCap(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	alice, err := createTestUser(app, "alice-concurrent-rotate@example.com")
	require.NoError(t, err)

	var keys []*core.Record
	for i := 1; i <= maxActiveAPIKeys; i++ {
		key, err := createTestAPIKey(app, alice.Id, fmt.Sprintf("secret-%d", i))
		require.NoError(t, err)
		keys = append(keys, key)
	}

	targetKey := keys[0]
	sessionHub := hub.New()

	const workers = 5
	start := make(chan struct{})
	codes := make([]int, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/keys/"+targetKey.Id+"/rotate", nil)
			req.SetPathValue("id", targetKey.Id)
			rec := httptest.NewRecorder()

			ev := new(core.RequestEvent)
			ev.App = app
			ev.Request = req
			ev.Response = rec
			ev.Auth = alice

			if err := RotateAPIKey(app, sessionHub)(ev); err != nil {
				codes[idx] = http.StatusInternalServerError
				return
			}
			codes[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()

	created, badRequest := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusBadRequest:
			badRequest++
		default:
			t.Fatalf("unexpected status code %d (all: %v)", code, codes)
		}
	}
	assert.Equal(t, 1, created, "only one concurrent rotation should succeed")
	assert.Equal(t, workers-1, badRequest, "remaining concurrent rotations should see key already revoked")

	activeCount, err := app.CountRecords("api_keys", dbx.HashExp{"account_id": alice.Id, "is_active": true})
	require.NoError(t, err)
	assert.Equal(t, int64(maxActiveAPIKeys), activeCount)
}

func TestAPIKeyMutations_RequireVerifiedEmail(t *testing.T) {
	app, cleanup := setupAgentTestApp(t)
	defer cleanup()

	user, err := createTestUser(app, "unverified-keys@example.com")
	require.NoError(t, err)
	user.SetVerified(false)
	require.NoError(t, app.Save(user))

	existingKey, err := createTestAPIKey(app, user.Id, "existing-secret")
	require.NoError(t, err)

	t.Run("create denied", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/keys", bytes.NewBufferString(`{"label":"new"}`))
		rec := httptest.NewRecorder()
		ev := &core.RequestEvent{App: app, Request: req, Response: rec, Auth: user}

		require.NoError(t, CreateAPIKey(app)(ev))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "email verification required")

		count, err := app.CountRecords("api_keys", dbx.HashExp{"account_id": user.Id})
		require.NoError(t, err)
		assert.Equal(t, int64(1), count)
	})

	t.Run("rotate denied", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/keys/"+existingKey.Id+"/rotate", nil)
		req.SetPathValue("id", existingKey.Id)
		rec := httptest.NewRecorder()
		ev := &core.RequestEvent{App: app, Request: req, Response: rec, Auth: user}

		require.NoError(t, RotateAPIKey(app, hub.New())(ev))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "email verification required")

		reloaded, err := app.FindRecordById("api_keys", existingKey.Id)
		require.NoError(t, err)
		assert.True(t, reloaded.GetBool("is_active"))
	})
}
