-- +goose Up
-- Tool calls an assistant message made (id, name, input), so restored and
-- lazily loaded sessions keep each call paired with its tool result message.
ALTER TABLE agentd_messages ADD COLUMN tool_calls JSONB NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE agentd_messages DROP COLUMN tool_calls;
