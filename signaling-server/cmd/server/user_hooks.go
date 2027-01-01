package main

import "github.com/pocketbase/pocketbase/core"

// PocketBase clears the plain value for generated passwords. Users with those
// passwords can sign in through OAuth but have no usable password yet.
func bindPasswordSetHooks(app core.App) {
	app.OnRecordCreate("users").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("password_set", e.Record.GetString("password") != "")
		return e.Next()
	})
	app.OnRecordUpdate("users").BindFunc(func(e *core.RecordEvent) error {
		// Keep the read and write together, including saves outside an OAuth request.
		app := e.App
		defer func() { e.App = app }()
		return app.RunInTransaction(func(tx core.App) error {
			e.App = tx
			stored, err := tx.FindRecordById("users", e.Record.Id)
			if err != nil {
				return err
			}
			mergeCredentials(e.Record, stored)
			mergeHostingAccess(e.Record, stored)
			return e.Next()
		})
	})
	app.OnRecordAfterCreateSuccess("users").BindFunc(rememberSavedUser)
	app.OnRecordAfterUpdateSuccess("users").BindFunc(rememberSavedUser)
}

var protectedQuotaFields = []string{
	"relay_quota_gb",
	"current_period_usage_gb",
	"quota_period_start",
	"quota_period_end",
	"turn_baseline_bytes",
}

// Non-superuser HTTP updates must not rewrite server-managed quota fields.
func bindQuotaFieldLockHooks(app core.App) {
	app.OnRecordUpdateRequest("users").BindFunc(func(e *core.RecordRequestEvent) error {
		if !e.HasSuperuserAuth() {
			original := e.Record.Original()
			for _, field := range protectedQuotaFields {
				e.Record.SetRaw(field, original.GetRaw(field))
			}
		}
		return e.Next()
	})
}

// PostScan refreshes Original() for repeated saves but snapshots the password's
// cleared plain value. Keep its hash separately in private, record-local metadata.
// The unexported field is neither a database column nor part of the JSON response.
type savedPassword struct{ hash string }

const savedPasswordKey = "@sharebridge.savedPassword"

func rememberSavedUser(e *core.RecordEvent) error {
	if err := e.Next(); err != nil {
		return err
	}
	e.Record.SetRaw(savedPasswordKey, savedPassword{hash: e.Record.GetString("password:hash")})
	return e.Record.PostScan()
}

// A full save may carry old credentials. Preserve the latest stored values for
// fields this caller didn't change, even when it reuses a previously saved record.
func mergeCredentials(user, stored *core.Record) {
	original := user.Original()
	originalHash := original.GetString("password:hash")
	if saved, ok := user.GetRaw(savedPasswordKey).(savedPassword); ok {
		originalHash = saved.hash
	}
	hash := user.GetString("password:hash")
	switch {
	case user.GetString("password") != "":
		user.Set("password_set", true)
	case hash != originalHash && hash != stored.GetString("password:hash"):
		// SetRandomPassword replaces the hash and clears the plain value.
		user.Set("password_set", false)
	default:
		user.SetRaw("password", stored.GetRaw("password"))
		user.Set("password_set", stored.GetBool("password_set"))
	}
	// Verification belongs to one address. An explicit email change supplies
	// its own verified state, including PocketBase's confirmed email changes.
	if user.Email() == original.Email() {
		if stored.Email() != original.Email() || user.Verified() == original.Verified() {
			user.SetVerified(stored.Verified())
		}
		user.SetEmail(stored.Email())
	}
	if user.TokenKey() == original.TokenKey() {
		user.SetTokenKey(stored.TokenKey())
	}
}

// A stale save must not undo an invite redeemed after the record was loaded.
func mergeHostingAccess(user, stored *core.Record) {
	original := user.Original()
	if user.GetBool("can_host") == original.GetBool("can_host") {
		user.Set("can_host", stored.GetBool("can_host"))
	}
	if user.GetString("invite") == original.GetString("invite") {
		user.Set("invite", stored.GetString("invite"))
	}
}
