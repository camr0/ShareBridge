package handler

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/bcrypt"
	"sharebridge/server/internal/hub"
)

const maxActiveAPIKeys = 5

var (
	errMaxActiveAPIKeys = errors.New("maximum of 5 active API keys reached; revoke an existing key first")
	errAPIKeyNotFound   = errors.New("key not found")
	errAPIKeyForbidden  = errors.New("access denied")
	errAPIKeyRevoked    = errors.New("key is already revoked")
)

type CreateAPIKeyResponse struct {
	ID        string    `json:"id"`
	Key       string    `json:"key"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}

type APIKeyListItem struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	IsActive   bool       `json:"is_active"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CreateAPIKey creates a new API key for the authenticated user (POST /api/keys).
func CreateAPIKey(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		if !e.Auth.Verified() {
			return jsonErr(e, http.StatusForbidden, "email verification required")
		}
		var req struct {
			Label string `json:"label"`
		}
		_ = json.NewDecoder(e.Request.Body).Decode(&req)

		var (
			record    *core.Record
			fullKey   string
			createdAt time.Time
		)
		err := app.RunInTransaction(func(txApp core.App) error {
			activeCount, err := txApp.CountRecords("api_keys", dbx.HashExp{
				"account_id": e.Auth.Id,
				"is_active":  true,
			})
			if err != nil {
				return errors.New("failed to count active keys")
			}
			if activeCount >= maxActiveAPIKeys {
				return errMaxActiveAPIKeys
			}
			record, fullKey, createdAt, err = createAPIKeyRecord(txApp, e.Auth.Id, req.Label)
			return err
		})
		if err != nil {
			if errors.Is(err, errMaxActiveAPIKeys) {
				return jsonErr(e, http.StatusConflict, err.Error())
			}
			return jsonErr(e, http.StatusInternalServerError, err.Error())
		}
		return e.JSON(http.StatusCreated, CreateAPIKeyResponse{
			ID: record.Id, Key: fullKey, Label: req.Label, CreatedAt: createdAt,
		})
	}
}

// RotateAPIKey replaces an active key, moves its sessions, revokes it, and disconnects its agent.
func RotateAPIKey(app core.App, sessionHub *hub.Hub) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		if !e.Auth.Verified() {
			return jsonErr(e, http.StatusForbidden, "email verification required")
		}
		oldKeyID := e.Request.PathValue("id")
		if oldKeyID == "" {
			return jsonErr(e, http.StatusBadRequest, "key id required")
		}

		var (
			newRecord  *core.Record
			newFullKey string
			newLabel   string
			createdAt  time.Time
		)

		err := app.RunInTransaction(func(txApp core.App) error {
			oldTx, err := txApp.FindRecordById("api_keys", oldKeyID)
			if err != nil {
				return errAPIKeyNotFound
			}
			if !ownsAPIKey(oldTx, e.Auth.Id) {
				return errAPIKeyForbidden
			}
			if !oldTx.GetBool("is_active") {
				return errAPIKeyRevoked
			}

			newLabel = oldTx.GetString("label")
			oldTx.Set("is_active", false)
			if err := txApp.Save(oldTx); err != nil {
				return err
			}
			if newRecord, newFullKey, createdAt, err = createAPIKeyRecord(txApp, e.Auth.Id, newLabel); err != nil {
				return err
			}
			_, err = txApp.DB().
				NewQuery(`UPDATE sessions SET api_key_id = {:newKeyID} WHERE api_key_id = {:oldKeyID}`).
				Bind(dbx.Params{"newKeyID": newRecord.Id, "oldKeyID": oldKeyID}).
				Execute()
			return err
		})
		if err != nil {
			switch {
			case errors.Is(err, errAPIKeyNotFound):
				return jsonErr(e, http.StatusNotFound, err.Error())
			case errors.Is(err, errAPIKeyForbidden):
				return jsonErr(e, http.StatusForbidden, err.Error())
			case errors.Is(err, errAPIKeyRevoked):
				return jsonErr(e, http.StatusBadRequest, err.Error())
			default:
				return jsonErr(e, http.StatusInternalServerError, err.Error())
			}
		}

		sessionHub.CloseAgent(oldKeyID)
		return e.JSON(http.StatusCreated, CreateAPIKeyResponse{
			ID: newRecord.Id, Key: newFullKey, Label: newLabel, CreatedAt: createdAt,
		})
	}
}

// ListAPIKeys returns all API keys for the authenticated user (GET /api/keys).
func ListAPIKeys(app core.App) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return jsonErr(e, http.StatusUnauthorized, "authentication required")
		}
		records, err := app.FindRecordsByFilter(
			"api_keys", "account_id.id = {:accountID}", "-created", 100, 0,
			map[string]any{"accountID": e.Auth.Id},
		)
		if err != nil {
			return jsonErr(e, http.StatusInternalServerError, "failed to list keys")
		}

		keys := make([]APIKeyListItem, 0, len(records))
		for _, rec := range records {
			item := APIKeyListItem{
				ID:       rec.Id,
				Label:    rec.GetString("label"),
				IsActive: rec.GetBool("is_active"),
			}
			if dt := rec.GetDateTime("created"); !dt.IsZero() {
				item.CreatedAt = dt.Time()
			}
			if dt := rec.GetDateTime("last_used_at"); !dt.IsZero() {
				t := dt.Time()
				item.LastUsedAt = &t
			}
			keys = append(keys, item)
		}
		return e.JSON(http.StatusOK, keys)
	}
}

// RevokeAPIKey marks an API key as inactive and disconnects any connected agent (DELETE /api/keys/:id).
func RevokeAPIKey(app core.App, h *hub.Hub) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		record, errResp, handled := loadOwnedAPIKey(app, e)
		if handled {
			return errResp
		}
		record.Set("is_active", false)
		if err := app.Save(record); err != nil {
			return jsonErr(e, http.StatusInternalServerError, "failed to revoke key")
		}
		h.CloseAgent(record.Id)
		return e.JSON(http.StatusOK, map[string]string{"message": "key revoked"})
	}
}

func loadOwnedAPIKey(app core.App, e *core.RequestEvent) (*core.Record, error, bool) {
	if e.Auth == nil {
		return nil, jsonErr(e, http.StatusUnauthorized, "authentication required"), true
	}
	keyID := e.Request.PathValue("id")
	if keyID == "" {
		return nil, jsonErr(e, http.StatusBadRequest, "key id required"), true
	}
	record, err := app.FindRecordById("api_keys", keyID)
	if err != nil {
		return nil, jsonErr(e, http.StatusNotFound, "key not found"), true
	}
	if !ownsAPIKey(record, e.Auth.Id) {
		return nil, jsonErr(e, http.StatusForbidden, "access denied"), true
	}
	return record, nil, false
}

func createAPIKeyRecord(app core.App, accountID, label string) (*core.Record, string, time.Time, error) {
	col, err := app.FindCollectionByNameOrId("api_keys")
	if err != nil {
		return nil, "", time.Time{}, errors.New("failed to find collection")
	}

	record := core.NewRecord(col)
	record.Set("account_id", accountID)
	record.Set("label", label)
	record.Set("is_active", true)
	if err := app.Save(record); err != nil {
		return nil, "", time.Time{}, errors.New("failed to create key")
	}

	ok := false
	defer func() {
		if !ok {
			_ = app.Delete(record)
		}
	}()

	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, "", time.Time{}, errors.New("failed to generate secret")
	}
	fullKey := record.Id + "." + base64.RawURLEncoding.EncodeToString(secretBytes)
	hash, err := bcrypt.GenerateFromPassword([]byte(fullKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, "", time.Time{}, errors.New("failed to hash key")
	}

	record.Set("key_hash", string(hash))
	if err := app.Save(record); err != nil {
		return nil, "", time.Time{}, errors.New("failed to save key hash")
	}
	ok = true

	createdAt := time.Now()
	if created := record.GetDateTime("created"); !created.IsZero() {
		createdAt = created.Time()
	}
	return record, fullKey, createdAt, nil
}

func ownsAPIKey(record *core.Record, accountID string) bool {
	if rel := record.ExpandedOne("account_id"); rel != nil {
		return rel.Id == accountID
	}
	return record.GetString("account_id") == accountID
}
