-- +goose Up
CREATE INDEX IF NOT EXISTS idx_messages_session_role_finished ON messages (session_id, role, finished_at);
CREATE INDEX IF NOT EXISTS idx_sessions_parent_session_id ON sessions (parent_session_id);

-- +goose Down
DROP INDEX IF EXISTS idx_sessions_parent_session_id;
DROP INDEX IF EXISTS idx_messages_session_role_finished;
