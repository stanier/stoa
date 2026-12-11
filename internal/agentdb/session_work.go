package agentdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SessionWork is a row from agentd_session_work: a session's long-running
// state. State is the task list as agentd's JSON; agentdb does not read it.
type SessionWork struct {
	MaxSteps         int
	PausedAfterSteps int
	State            json.RawMessage
}

// SaveSessionWork creates or replaces a session's work row.
func (d *DB) SaveSessionWork(ctx context.Context, sessionID string, w SessionWork) error {
	state := w.State
	if len(state) == 0 {
		state = json.RawMessage("{}")
	}
	const q = `
		INSERT INTO agentd_session_work (session_id, max_steps, paused_after_steps, state, updated_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (session_id) DO UPDATE
		SET max_steps=EXCLUDED.max_steps, paused_after_steps=EXCLUDED.paused_after_steps,
		    state=EXCLUDED.state, updated_at=now()`
	if _, err := d.pool.Exec(ctx, q, sessionID, w.MaxSteps, w.PausedAfterSteps, state); err != nil {
		return fmt.Errorf("agentdb: save session work: %w", err)
	}
	return nil
}

// GetSessionWork returns a session's work row, or nil when it has none.
func (d *DB) GetSessionWork(ctx context.Context, sessionID string) (*SessionWork, error) {
	const q = `SELECT max_steps, paused_after_steps, state FROM agentd_session_work WHERE session_id=$1`
	var w SessionWork
	if err := d.pool.QueryRow(ctx, q, sessionID).Scan(&w.MaxSteps, &w.PausedAfterSteps, &w.State); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("agentdb: get session work: %w", err)
	}
	return &w, nil
}
