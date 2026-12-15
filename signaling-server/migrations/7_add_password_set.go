package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(AddPasswordSetField, nil)
}

// AddPasswordSetField adds an explicit password_set flag to the users
// collection and backfills existing accounts that have a stored password hash.
//
// PocketBase stores a random hashed password for OAuth2-created accounts, so a
// non-empty password hash cannot be used to tell whether the user actually has
// a password sign-in method.
func AddPasswordSetField(app core.App) error {
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("users collection not found: %w", err)
	}

	if usersCol.Fields.GetByName("password_set") != nil {
		return nil
	}

	usersCol.Fields.Add(&core.BoolField{
		Name:     "password_set",
		Hidden:   true,
		Required: false,
	})
	if err := app.Save(usersCol); err != nil {
		return fmt.Errorf("failed to add password_set field: %w", err)
	}

	// Existing accounts with a stored password hash predate OAuth2 sign-in and
	// therefore have a user-chosen password.
	records, err := app.FindAllRecords("users")
	if err != nil {
		return fmt.Errorf("failed to fetch users for backfill: %w", err)
	}
	for _, record := range records {
		pv, ok := record.GetRaw("password").(*core.PasswordFieldValue)
		if !ok || pv.Hash == "" {
			continue
		}
		record.Set("password_set", true)
		if err := app.SaveNoValidate(record); err != nil {
			return fmt.Errorf("failed to backfill user %s: %w", record.Id, err)
		}
	}

	return nil
}
