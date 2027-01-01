package relay

import (
	"fmt"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

const (
	GB              = 1e9 // decimal gigabyte
	QuotaPeriodDays = 30
)

// EnsureCurrentQuotaPeriod loads the user record and rolls over an expired
// quota period so admission and accounting see fresh period bounds and usage.
func EnsureCurrentQuotaPeriod(app core.App, accountID string, now time.Time) (*core.Record, error) {
	record, err := app.FindRecordById("users", accountID)
	if err != nil {
		return nil, err
	}
	if !isQuotaPeriodExpired(record, now) {
		return record, nil
	}

	var current *core.Record
	err = app.RunInTransaction(func(txApp core.App) error {
		var txErr error
		current, txErr = ensureCurrentQuotaPeriodTx(txApp, accountID, now)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return current, nil
}

// ApplyRelayBytes adds forwarded bytes to the user's current_period_usage_gb,
// rolling over and archiving expired quota periods first. It returns the
// post-commit persisted byte count and quota period end for in-memory sync.
func ApplyRelayBytes(app core.App, accountID string, forwardedBytes int64, now time.Time) (int64, time.Time, error) {
	var usedBytes int64
	var periodEnd time.Time
	err := app.RunInTransaction(func(txApp core.App) error {
		if _, err := ensureCurrentQuotaPeriodTx(txApp, accountID, now); err != nil {
			return err
		}

		_, err := txApp.DB().NewQuery("UPDATE users SET current_period_usage_gb = current_period_usage_gb + {:inc} WHERE id = {:id}").
			Bind(map[string]any{"inc": float64(forwardedBytes) / GB, "id": accountID}).
			Execute()
		if err != nil {
			return err
		}

		updated, err := txApp.FindRecordById("users", accountID)
		if err != nil {
			return err
		}
		usedBytes = int64(updated.GetFloat("current_period_usage_gb") * GB)
		periodEnd = updated.GetDateTime("quota_period_end").Time()
		return nil
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	return usedBytes, periodEnd, nil
}

func isQuotaPeriodExpired(record *core.Record, now time.Time) bool {
	periodEnd := record.GetDateTime("quota_period_end").Time()
	return !periodEnd.IsZero() && !now.Before(periodEnd)
}

func ensureCurrentQuotaPeriodTx(txApp core.App, accountID string, now time.Time) (*core.Record, error) {
	record, err := txApp.FindRecordById("users", accountID)
	if err != nil {
		return nil, err
	}
	if !isQuotaPeriodExpired(record, now) {
		return record, nil
	}
	if err := rollQuotaPeriod(txApp, record, now); err != nil {
		return nil, err
	}
	return record, nil
}

func rollQuotaPeriod(app core.App, record *core.Record, now time.Time) error {
	bytesTransferred := int64(record.GetFloat("current_period_usage_gb") * GB)
	if bytesTransferred > 0 {
		bwCol, err := app.FindCollectionByNameOrId("bandwidth_usage")
		if err != nil {
			return err
		}

		archive := core.NewRecord(bwCol)
		archive.Set("account_id", record.Id)
		archive.Set("period_start", record.GetDateTime("quota_period_start").Time())
		archive.Set("period_end", record.GetDateTime("quota_period_end").Time())
		archive.Set("bytes_transferred", bytesTransferred)
		if err := app.Save(archive); err != nil {
			return fmt.Errorf("archive quota period: %w", err)
		}
	}

	utcNow := now.UTC()
	record.Set("current_period_usage_gb", 0.0)
	record.Set("quota_period_start", utcNow)
	record.Set("quota_period_end", utcNow.Add(QuotaPeriodDays*24*time.Hour))
	// Only write the quota fields changed above so a stale copy cannot
	// overwrite a concurrent password or tokenKey change on the same user.
	return app.Save(record.IgnoreUnchangedFields(true))
}
