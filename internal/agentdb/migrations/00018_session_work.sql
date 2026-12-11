-- +goose Up
-- Long-running work state for a session: its own step budget, whether the
-- last turn stopped at that budget, and the task list the model keeps with the
-- task_list tool. A separate table so the session queries stay as they are.
-- Numbered 00018 because 00016 and 00017 are taken on the speech-sessions branch.
CREATE TABLE agentd_session_work (
    session_id         TEXT        PRIMARY KEY REFERENCES agentd_sessions(id) ON DELETE CASCADE,
    max_steps          INT         NOT NULL DEFAULT 0,
    paused_after_steps INT         NOT NULL DEFAULT 0,
    state              JSONB       NOT NULL DEFAULT '{}',
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS agentd_session_work;
