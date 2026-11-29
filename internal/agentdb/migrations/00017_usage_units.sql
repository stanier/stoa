-- +goose Up
-- Usage in units other than tokens: audio seconds (transcription input,
-- speech output) and speech characters. Token rows keep unit 'tokens' and
-- their input/output columns; other rows carry the unit and an amount.
ALTER TABLE token_usage ADD COLUMN unit   TEXT             NOT NULL DEFAULT 'tokens';
ALTER TABLE token_usage ADD COLUMN amount DOUBLE PRECISION NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS token_usage_user_unit_idx ON token_usage (user_id, unit, recorded_at DESC);

-- Limits per unit, beside the token limits in token_budgets.
CREATE TABLE IF NOT EXISTS usage_budgets (
    user_id       TEXT             NOT NULL,
    unit          TEXT             NOT NULL,
    daily_limit   DOUBLE PRECISION,
    monthly_limit DOUBLE PRECISION,
    updated_at    TIMESTAMPTZ      NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, unit)
);

-- +goose Down
DROP TABLE IF EXISTS usage_budgets;
DROP INDEX IF EXISTS token_usage_user_unit_idx;
ALTER TABLE token_usage DROP COLUMN amount;
ALTER TABLE token_usage DROP COLUMN unit;
