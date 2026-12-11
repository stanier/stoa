-- +goose Up
-- Non-text content of a message: image parts as upload references (never
-- inline base64) and audio parts as transcripts. Before this column, image
-- parts were dropped when a session was saved to Postgres.
ALTER TABLE agentd_messages ADD COLUMN parts JSONB NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE agentd_messages DROP COLUMN parts;
