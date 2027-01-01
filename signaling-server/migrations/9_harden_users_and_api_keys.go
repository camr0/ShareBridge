package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

func init() {
	m.Register(HardenUsersAndAPIKeys, nil)
}

// HardenUsersAndAPIKeys requires verified users for authentication and closes
// remaining api_keys exposures (hiding key_hash and restricting direct deletes
// to superusers so revocation goes through /api/keys).
func HardenUsersAndAPIKeys(app core.App) error {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("users collection not found: %w", err)
	}

	const verifiedAuthRule = "verified = true"
	if usersCol.AuthRule == nil || *usersCol.AuthRule != verifiedAuthRule {
		usersCol.AuthRule = types.Pointer(verifiedAuthRule)
		if err := app.Save(usersCol); err != nil {
			return fmt.Errorf("failed to update users auth rule: %w", err)
		}
	}

	apiKeysCol, err := app.FindCollectionByNameOrId("api_keys")
	if err != nil {
		return fmt.Errorf("api_keys collection not found: %w", err)
	}

	apiKeysChanged := false
	if keyHashField, ok := apiKeysCol.Fields.GetByName("key_hash").(*core.TextField); ok && !keyHashField.Hidden {
		keyHashField.Hidden = true
		apiKeysChanged = true
	}
	if apiKeysCol.DeleteRule != nil {
		apiKeysCol.DeleteRule = nil
		apiKeysChanged = true
	}

	if apiKeysChanged {
		if err := app.Save(apiKeysCol); err != nil {
			return fmt.Errorf("failed to harden api_keys collection: %w", err)
		}
	}

	return nil
}
