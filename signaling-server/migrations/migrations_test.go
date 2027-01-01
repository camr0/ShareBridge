package migrations_test

import (
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/require"
	"sharebridge/server/migrations"
)

func TestCreateCollections(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	// Bootstrap the app and run system migrations to create default collections (including users)
	err = testApp.Bootstrap()
	require.NoError(t, err)
	err = testApp.RunSystemMigrations()
	require.NoError(t, err)

	// Run the migration
	err = migrations.CreateCollections(testApp)
	require.NoError(t, err)

	// Verify api_keys collection exists
	apiKeysCol, err := testApp.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)
	require.NotNil(t, apiKeysCol)
	require.True(t, apiKeysCol.IsBase())

	// Verify sessions collection exists
	sessionsCol, err := testApp.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	require.NotNil(t, sessionsCol)
	require.True(t, sessionsCol.IsBase())

	// Check api_keys has expected fields
	require.NotNil(t, apiKeysCol.Fields.GetByName("account_id"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("key_hash"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("label"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("last_used_at"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("is_active"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("created"))
	require.NotNil(t, apiKeysCol.Fields.GetByName("updated"))

	// Check sessions has expected fields
	require.NotNil(t, sessionsCol.Fields.GetByName("code"))
	require.NotNil(t, sessionsCol.Fields.GetByName("api_key_id"))
	require.NotNil(t, sessionsCol.Fields.GetByName("agent_id"))
	require.NotNil(t, sessionsCol.Fields.GetByName("expires_at"))

	// Verify unique index on sessions.code
	idx := sessionsCol.GetIndex("idx_sessions_code")
	require.NotEmpty(t, idx)
}

func TestMigration3_AddQuotaFields(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	// Bootstrap the app and run system migrations to create default collections (including users)
	err = testApp.Bootstrap()
	require.NoError(t, err)
	err = testApp.RunSystemMigrations()
	require.NoError(t, err)

	// Run migrations 1 and 2 first
	err = migrations.CreateCollections(testApp)
	require.NoError(t, err)
	err = migrations.AddAPIKeyTimestamps(testApp)
	require.NoError(t, err)

	// Run migration 3
	err = migrations.AddQuotaFields(testApp)
	require.NoError(t, err)

	// users collection should have quota fields
	usersCol, err := testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.NotNil(t, usersCol)

	for _, fieldName := range []string{"relay_quota_gb", "current_period_usage_gb", "quota_period_start", "quota_period_end", "turn_baseline_bytes"} {
		require.NotNil(t, usersCol.Fields.GetByName(fieldName), "users collection missing field %q", fieldName)
	}

	// bandwidth_usage collection should exist
	bwCol, err := testApp.FindCollectionByNameOrId("bandwidth_usage")
	require.NoError(t, err)
	require.NotNil(t, bwCol)
	require.True(t, bwCol.IsBase())

	for _, fieldName := range []string{"account_id", "period_start", "period_end", "bytes_transferred"} {
		require.NotNil(t, bwCol.Fields.GetByName(fieldName), "bandwidth_usage collection missing field %q", fieldName)
	}

	// Idempotent: running again should not error
	err = migrations.AddQuotaFields(testApp)
	require.NoError(t, err)
}

func TestMigration4_AddRelayOnly(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))
	require.NoError(t, migrations.AddRelayOnly(testApp))

	sessionsCol, err := testApp.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	require.NotNil(t, sessionsCol.Fields.GetByName("relay_only"))
}

func TestMigration5_AddSessionRelayStaticPub(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))
	require.NoError(t, migrations.AddRelayOnly(testApp))
	require.NoError(t, migrations.AddSessionRelayStaticPub(testApp))

	sessionsCol, err := testApp.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	require.NotNil(t, sessionsCol.Fields.GetByName("relay_static_pub"))

	// Idempotent: running again should not error
	err = migrations.AddSessionRelayStaticPub(testApp)
	require.NoError(t, err)
}

func TestMigration6_AddImmichSessionFields(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))
	require.NoError(t, migrations.AddRelayOnly(testApp))
	require.NoError(t, migrations.AddSessionRelayStaticPub(testApp))
	require.NoError(t, migrations.AddImmichSessionFields(testApp))

	sessionsCol, err := testApp.FindCollectionByNameOrId("sessions")
	require.NoError(t, err)
	require.NotNil(t, sessionsCol.Fields.GetByName("share_type"))
	require.NotNil(t, sessionsCol.Fields.GetByName("is_password_protected"))

	require.NoError(t, migrations.AddImmichSessionFields(testApp))
}

func TestMigration7_AddPasswordSetField(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))
	require.NoError(t, migrations.AddRelayOnly(testApp))
	require.NoError(t, migrations.AddSessionRelayStaticPub(testApp))
	require.NoError(t, migrations.AddImmichSessionFields(testApp))

	usersCol, err := testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	// Simulate a data dir created before migration 7 (the registered migration is
	// applied automatically when the test app is bootstrapped with no users).
	if usersCol.Fields.GetByName("password_set") != nil {
		usersCol.Fields.RemoveByName("password_set")
		require.NoError(t, testApp.Save(usersCol))
		usersCol, err = testApp.FindCollectionByNameOrId("users")
		require.NoError(t, err)
	}
	require.Nil(t, usersCol.Fields.GetByName("password_set"))

	passwordUser := core.NewRecord(usersCol)
	passwordUser.SetEmail("migration-password@example.com")
	passwordUser.SetPassword("testpassword123")
	require.NoError(t, testApp.Save(passwordUser))

	emptyPasswordUser := core.NewRecord(usersCol)
	emptyPasswordUser.SetEmail("migration-empty@example.com")
	require.NoError(t, testApp.SaveNoValidate(emptyPasswordUser))

	require.NoError(t, migrations.AddPasswordSetField(testApp))

	usersCol, err = testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	passwordSetField := usersCol.Fields.GetByName("password_set")
	require.NotNil(t, passwordSetField)
	require.True(t, passwordSetField.GetHidden())

	reloadedPassword, err := testApp.FindRecordById("users", passwordUser.Id)
	require.NoError(t, err)
	require.True(t, reloadedPassword.GetBool("password_set"))

	reloadedEmpty, err := testApp.FindRecordById("users", emptyPasswordUser.Id)
	require.NoError(t, err)
	pv, ok := reloadedEmpty.GetRaw("password").(*core.PasswordFieldValue)
	require.True(t, ok)
	require.Empty(t, pv.Hash)
	require.False(t, reloadedEmpty.GetBool("password_set"))

	// Re-running must be a no-op and must not backfill OAuth-style accounts
	// (random hash, password_set false) that existed before the re-run.
	oauthUser := core.NewRecord(usersCol)
	oauthUser.SetEmail("migration-oauth@example.com")
	oauthUser.SetRandomPassword()
	oauthUser.Set("password_set", false)
	require.NoError(t, testApp.Save(oauthUser))

	require.NoError(t, migrations.AddPasswordSetField(testApp))
	reloadedOAuth, err := testApp.FindRecordById("users", oauthUser.Id)
	require.NoError(t, err)
	require.False(t, reloadedOAuth.GetBool("password_set"))
}

func TestMigration8_LockAPIKeysWrites(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))

	// Simulate an existing DB created before migration 8.
	apiKeysCol, err := testApp.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)
	ownerRule := "@request.auth.id != '' && account_id.id = @request.auth.id"
	apiKeysCol.CreateRule = &ownerRule
	apiKeysCol.UpdateRule = &ownerRule
	apiKeysCol.DeleteRule = &ownerRule
	require.NoError(t, testApp.Save(apiKeysCol))

	require.NoError(t, migrations.LockAPIKeysWrites(testApp))

	apiKeysCol, err = testApp.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)
	require.Nil(t, apiKeysCol.CreateRule)
	require.Nil(t, apiKeysCol.UpdateRule)
	require.NotNil(t, apiKeysCol.ListRule)
	require.NotNil(t, apiKeysCol.ViewRule)
	require.NotNil(t, apiKeysCol.DeleteRule)

	// Idempotent: running again should succeed without changing rules.
	require.NoError(t, migrations.LockAPIKeysWrites(testApp))
}

func TestMigration9_HardenUsersAndAPIKeys(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	require.NoError(t, testApp.Bootstrap())
	require.NoError(t, testApp.RunSystemMigrations())
	require.NoError(t, migrations.CreateCollections(testApp))

	// Simulate an existing DB created before migration 9.
	usersCol, err := testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	emptyRule := ""
	usersCol.AuthRule = &emptyRule
	require.NoError(t, testApp.Save(usersCol))

	apiKeysCol, err := testApp.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)
	ownerRule := "@request.auth.id != '' && account_id.id = @request.auth.id"
	apiKeysCol.DeleteRule = &ownerRule
	keyHashField, ok := apiKeysCol.Fields.GetByName("key_hash").(*core.TextField)
	require.True(t, ok)
	keyHashField.Hidden = false
	require.NoError(t, testApp.Save(apiKeysCol))

	require.NoError(t, migrations.HardenUsersAndAPIKeys(testApp))

	usersCol, err = testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.NotNil(t, usersCol.AuthRule)
	require.Equal(t, "verified = true", *usersCol.AuthRule)

	apiKeysCol, err = testApp.FindCollectionByNameOrId("api_keys")
	require.NoError(t, err)
	require.True(t, apiKeysCol.Fields.GetByName("key_hash").GetHidden())
	require.Nil(t, apiKeysCol.DeleteRule)
	require.NotNil(t, apiKeysCol.ListRule)
	require.NotNil(t, apiKeysCol.ViewRule)

	// Idempotent: running again should succeed without error.
	require.NoError(t, migrations.HardenUsersAndAPIKeys(testApp))
}

func TestMigration10_ExistingUsersKeepHostingAccess(t *testing.T) {
	testApp, err := tests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { testApp.Cleanup() })

	// Simulate a data dir created before migration 10.
	usersCol, err := testApp.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	usersCol.Fields.RemoveByName("can_host")
	usersCol.Fields.RemoveByName("invite")
	require.NoError(t, testApp.Save(usersCol))
	user := core.NewRecord(usersCol)
	user.SetEmail("existing@example.com")
	user.SetPassword("testpassword123")
	require.NoError(t, testApp.Save(user))

	require.NoError(t, migrations.AddHostingInvites(testApp))
	user, err = testApp.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.True(t, user.GetBool("can_host"))
}
