package migrations

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(RenameGatewayID, nil)
}

// RenameGatewayID renames sessions.agent_id to gateway_id, keeping its
// values so gateways can still reclaim their existing shares.
func RenameGatewayID(app core.App) error {
	sessionsCol, err := app.FindCollectionByNameOrId("sessions")
	if err != nil {
		return fmt.Errorf("sessions collection not found: %w", err)
	}

	field := sessionsCol.Fields.GetByName("agent_id")
	if field == nil {
		return nil
	}

	field.SetName("gateway_id")
	return app.Save(sessionsCol)
}
