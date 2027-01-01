package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

func init() {
	m.Register(AddHostingInvites, nil)
}

// AddHostingInvites creates the superuser-only invites collection and adds
// hosting access to users. Accounts that already exist keep hosting access.
// Names sort as text, so on a new database this runs before migrations 1 to 9 and
// must not depend on them.
func AddHostingInvites(app core.App) error {
	invites, err := app.FindCollectionByNameOrId("invites")
	if err != nil {
		invites = core.NewBaseCollection("invites")
		invites.Fields.Add(
			&core.TextField{
				Name:     "code",
				Required: true,
				Min:      6,
				Max:      64,
				// Redeeming uppercases input, so a lowercase code could never match.
				Pattern:             `^[A-Z0-9-]+$`,
				AutogeneratePattern: `[A-HJ-NP-Z2-9]{12}`,
			},
			&core.TextField{Name: "note"},
			&core.NumberField{Name: "max_uses", Required: true, OnlyInt: true, Min: types.Pointer(1.0)},
			&core.NumberField{Name: "uses", OnlyInt: true, Min: types.Pointer(0.0)},
			&core.DateField{Name: "expires_at"},
			&core.AutodateField{Name: "created", OnCreate: true},
		)
		invites.AddIndex("idx_invites_code", true, "code", "")
		if err := app.Save(invites); err != nil {
			return fmt.Errorf("failed to create invites collection: %w", err)
		}
	}

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return fmt.Errorf("users collection not found: %w", err)
	}
	if users.Fields.GetByName("can_host") != nil {
		return nil
	}
	// Hidden fields are ignored in requests from anyone but a superuser.
	users.Fields.Add(
		&core.BoolField{Name: "can_host", Hidden: true},
		&core.RelationField{Name: "invite", CollectionId: invites.Id, MaxSelect: 1, Hidden: true},
	)
	if err := app.Save(users); err != nil {
		return fmt.Errorf("failed to add hosting access to users: %w", err)
	}
	if _, err := app.DB().NewQuery("UPDATE {{users}} SET [[can_host]] = 1").Execute(); err != nil {
		return fmt.Errorf("failed to keep hosting access for existing users: %w", err)
	}
	return nil
}
