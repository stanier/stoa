package agentdb

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/stanier/stoa/internal/chat"
)

// insertMessageSQL writes one message row. ON CONFLICT DO NOTHING makes
// InsertMessages safe to call with overlapping ranges (idempotent).
const insertMessageSQL = `
		INSERT INTO agentd_messages
		  (session_id, seq, role, content, thinking, tool_name, tool_use_id, tool_success)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (session_id, seq) DO NOTHING`

// queueMessageInserts adds one insert per message to batch, numbered from
// seqStart. InsertMessages and ReplaceMessages share it so both write the same
// columns.
func queueMessageInserts(batch *pgx.Batch, sessionID string, msgs []chat.Message, seqStart int) error {
	for i, m := range msgs {
		batch.Queue(insertMessageSQL,
			sessionID, seqStart+i,
			string(m.Role), m.Content, m.Thinking,
			m.ToolName, m.ToolUseID, m.ToolSuccess,
		)
	}
	return nil
}

// InsertMessages inserts messages starting at seqStart using ON CONFLICT DO NOTHING
// so it is safe to call with overlapping ranges (idempotent).
func (d *DB) InsertMessages(ctx context.Context, sessionID string, msgs []chat.Message, seqStart int) error {
	if len(msgs) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	if err := queueMessageInserts(batch, sessionID, msgs, seqStart); err != nil {
		return err
	}
	return d.sendBatch(ctx, batch, func(i int) string {
		return fmt.Sprintf("insert message seq %d", seqStart+i)
	})
}

// ReplaceMessages makes msgs the session's whole stored history, numbered from
// zero. The delete and the inserts go in one batch, which Postgres runs as one
// implicit transaction, so a failure leaves the old history in place.
//
// Use it after anything that rewrites history rather than appending to it
// (compaction, clear, restore): InsertMessages would skip every seq that
// already exists and silently drop the new messages.
func (d *DB) ReplaceMessages(ctx context.Context, sessionID string, msgs []chat.Message) error {
	batch := &pgx.Batch{}
	batch.Queue(`DELETE FROM agentd_messages WHERE session_id=$1`, sessionID)
	if err := queueMessageInserts(batch, sessionID, msgs, 0); err != nil {
		return err
	}
	return d.sendBatch(ctx, batch, func(i int) string {
		if i == 0 {
			return "delete messages"
		}
		return fmt.Sprintf("insert message seq %d", i-1)
	})
}

// sendBatch runs batch and reports the first failing statement, named by what.
func (d *DB) sendBatch(ctx context.Context, batch *pgx.Batch, what func(i int) string) error {
	br := d.pool.SendBatch(ctx, batch)
	defer br.Close()
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("agentdb: %s: %w", what(i), err)
		}
	}
	return br.Close()
}

// GetMessages returns all non-system messages for a session in seq order.
func (d *DB) GetMessages(ctx context.Context, sessionID string) ([]chat.Message, error) {
	const q = `
		SELECT role, content, thinking, tool_name, tool_use_id, tool_success, created_at
		FROM agentd_messages
		WHERE session_id=$1
		ORDER BY seq ASC`
	rows, err := d.pool.Query(ctx, q, sessionID)
	if err != nil {
		return nil, fmt.Errorf("agentdb: get messages: %w", err)
	}
	defer rows.Close()

	var msgs []chat.Message
	for rows.Next() {
		var m chat.Message
		var role string
		if err := rows.Scan(&role, &m.Content, &m.Thinking, &m.ToolName, &m.ToolUseID, &m.ToolSuccess, &m.Timestamp); err != nil {
			return nil, fmt.Errorf("agentdb: scan message: %w", err)
		}
		m.Role = chat.Role(role)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// DeleteMessages removes all messages for a session. Used when clearing a session.
func (d *DB) DeleteMessages(ctx context.Context, sessionID string) error {
	_, err := d.pool.Exec(ctx,
		`DELETE FROM agentd_messages WHERE session_id=$1`, sessionID)
	if err != nil {
		return fmt.Errorf("agentdb: delete messages: %w", err)
	}
	return nil
}

// MessageCount returns the number of persisted messages for a session.
func (d *DB) MessageCount(ctx context.Context, sessionID string) (int, error) {
	var count int
	err := d.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM agentd_messages WHERE session_id=$1`, sessionID,
	).Scan(&count)
	return count, err
}

// MessageCounts returns the number of persisted messages for each of ids, in
// one query. Sessions with no messages are absent from the map.
func (d *DB) MessageCounts(ctx context.Context, ids []string) (map[string]int, error) {
	counts := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return counts, nil
	}
	rows, err := d.pool.Query(ctx,
		`SELECT session_id, COUNT(*) FROM agentd_messages WHERE session_id = ANY($1) GROUP BY session_id`, ids)
	if err != nil {
		return nil, fmt.Errorf("agentdb: message counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("agentdb: message counts: %w", err)
		}
		counts[id] = n
	}
	return counts, rows.Err()
}
