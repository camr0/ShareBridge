package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(LockAPIKeysWrites, nil)
}

// LockAPIKeysWrites restricts direct PocketBase create/update access on
// api_keys to superusers so key creation, rotation, and revocation go through
// the /api/keys endpoints.
func LockAPIKeysWrites(app core.App) error {
	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	if err != nil {
		return fmt.Errorf("api_keys collection not found: %w", err)
	}

	if apiKeysCol.CreateRule == nil && apiKeysCol.UpdateRule == nil {
		return nil
	}

	apiKeysCol.CreateRule = nil
	apiKeysCol.UpdateRule = nil
	return app.Save(apiKeysCol)
}
