package agentdb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Usage units other than tokens, recorded in token_usage.unit.
const (
	UnitTokens           = "tokens"
	UnitAudioSecondsIn   = "audio_seconds_in"  // seconds of audio transcribed
	UnitAudioSecondsOut  = "audio_seconds_out" // seconds of speech generated, when known
	UnitSpeechCharacters = "speech_characters" // characters sent to text-to-speech
)

// KnownUsageUnits lists the units budgets can be set for.
var KnownUsageUnits = []string{UnitAudioSecondsIn, UnitAudioSecondsOut, UnitSpeechCharacters}

// IsUsageUnit reports whether unit is one of KnownUsageUnits.
func IsUsageUnit(unit string) bool {
	for _, u := range KnownUsageUnits {
		if u == unit {
			return true
		}
	}
	return false
}

// RecordUsage inserts one usage record in a unit other than tokens. No-op if
// userID is empty or amount is not positive.
func (db *DB) RecordUsage(ctx context.Context, userID, sessionID, provider, model, unit string, amount float64) error {
	if userID == "" || amount <= 0 {
		return nil
	}
	if unit == "" || unit == UnitTokens {
		return fmt.Errorf("agentdb: record usage: use RecordTokens for tokens")
	}
	_, err := db.pool.Exec(ctx,
		`INSERT INTO token_usage (user_id, session_id, provider, model, unit, amount)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		userID, sessionID, provider, model, unit, amount,
	)
	if err != nil {
		return fmt.Errorf("agentdb: record usage: %w", err)
	}
	return nil
}

// UnitBudget is one row of usage_budgets.
type UnitBudget struct {
	Unit         string   `json:"unit"`
	DailyLimit   *float64 `json:"daily_limit"`
	MonthlyLimit *float64 `json:"monthly_limit"`
}

// UnitUsage is today's and this month's usage in one unit, with its limits.
type UnitUsage struct {
	Unit         string   `json:"unit"`
	Today        float64  `json:"today"`
	Month        float64  `json:"month"`
	DailyLimit   *float64 `json:"daily_limit,omitempty"`
	MonthlyLimit *float64 `json:"monthly_limit,omitempty"`
}

// SetUnitBudget upserts the limits for one unit. Both nil removes the row.
func (db *DB) SetUnitBudget(ctx context.Context, userID, unit string, daily, monthly *float64) error {
	if !IsUsageUnit(unit) {
		return fmt.Errorf("agentdb: unknown usage unit %q", unit)
	}
	if daily == nil && monthly == nil {
		_, err := db.pool.Exec(ctx, `DELETE FROM usage_budgets WHERE user_id = $1 AND unit = $2`, userID, unit)
		if err != nil {
			return fmt.Errorf("agentdb: delete unit budget: %w", err)
		}
		return nil
	}
	_, err := db.pool.Exec(ctx,
		`INSERT INTO usage_budgets (user_id, unit, daily_limit, monthly_limit, updated_at)
		 VALUES ($1, $2, $3, $4, now())
		 ON CONFLICT (user_id, unit) DO UPDATE SET
		   daily_limit   = EXCLUDED.daily_limit,
		   monthly_limit = EXCLUDED.monthly_limit,
		   updated_at    = now()`,
		userID, unit, daily, monthly,
	)
	if err != nil {
		return fmt.Errorf("agentdb: set unit budget: %w", err)
	}
	return nil
}

// usageWindows returns the start of today and of this month in UTC.
func usageWindows(now time.Time) (time.Time, time.Time) {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC),
		time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// unitUsage sums usage in unit since today's and this month's start.
func (db *DB) unitUsage(ctx context.Context, userID, unit string) (today, month float64, err error) {
	todayStart, monthStart := usageWindows(time.Now())
	err = db.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(amount) FILTER (WHERE recorded_at >= $3), 0),
		        COALESCE(SUM(amount), 0)
		 FROM token_usage WHERE user_id = $1 AND unit = $2 AND recorded_at >= $4`,
		userID, unit, todayStart, monthStart,
	).Scan(&today, &month)
	if err != nil {
		err = fmt.Errorf("agentdb: unit usage: %w", err)
	}
	return
}

// CheckUnitBudget reports whether userID may spend more of unit. Like
// CheckBudget it fails open on DB errors, returning the error alongside ok.
func (db *DB) CheckUnitBudget(ctx context.Context, userID, unit string) (ok bool, reason string, err error) {
	if userID == "" {
		return true, "", nil
	}
	var b UnitBudget
	scanErr := db.pool.QueryRow(ctx,
		`SELECT daily_limit, monthly_limit FROM usage_budgets WHERE user_id = $1 AND unit = $2`,
		userID, unit,
	).Scan(&b.DailyLimit, &b.MonthlyLimit)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return true, "", nil
	}
	if scanErr != nil {
		return true, "", fmt.Errorf("agentdb: check unit budget: %w", scanErr)
	}
	today, month, err := db.unitUsage(ctx, userID, unit)
	if err != nil {
		return true, "", err
	}
	return unitWithinLimits(unit, today, month, b.DailyLimit, b.MonthlyLimit)
}

func unitWithinLimits(unit string, today, month float64, daily, monthly *float64) (bool, string, error) {
	if daily != nil && today >= *daily {
		return false, fmt.Sprintf("daily %s limit exceeded (%.0f/%.0f)", unit, today, *daily), nil
	}
	if monthly != nil && month >= *monthly {
		return false, fmt.Sprintf("monthly %s limit exceeded (%.0f/%.0f)", unit, month, *monthly), nil
	}
	return true, "", nil
}

// GetUnitUsage returns usage and limits for every known unit that has usage
// this month or a budget row.
func (db *DB) GetUnitUsage(ctx context.Context, userID string) ([]UnitUsage, error) {
	if db == nil || userID == "" {
		return nil, nil
	}
	todayStart, monthStart := usageWindows(time.Now())
	rows, err := db.pool.Query(ctx,
		`WITH used AS (
		   SELECT unit,
		          COALESCE(SUM(amount) FILTER (WHERE recorded_at >= $2), 0) AS today,
		          COALESCE(SUM(amount), 0) AS month
		   FROM token_usage
		   WHERE user_id = $1 AND unit <> 'tokens' AND recorded_at >= $3
		   GROUP BY unit)
		 SELECT COALESCE(u.unit, b.unit), COALESCE(u.today, 0), COALESCE(u.month, 0),
		        b.daily_limit, b.monthly_limit
		 FROM used u
		 FULL OUTER JOIN (SELECT * FROM usage_budgets WHERE user_id = $1) b ON b.unit = u.unit
		 ORDER BY 1`,
		userID, todayStart, monthStart,
	)
	if err != nil {
		return nil, fmt.Errorf("agentdb: unit usage summary: %w", err)
	}
	defer rows.Close()
	var out []UnitUsage
	for rows.Next() {
		var u UnitUsage
		if err := rows.Scan(&u.Unit, &u.Today, &u.Month, &u.DailyLimit, &u.MonthlyLimit); err != nil {
			return nil, fmt.Errorf("agentdb: scan unit usage: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
