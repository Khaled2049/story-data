-- +goose Up
-- How much the assistant may change in this thread without asking.
ALTER TABLE assistant_threads ADD COLUMN edit_mode TEXT NOT NULL DEFAULT 'ask'
  CHECK (edit_mode IN ('ask', 'auto', 'read_only'));

-- +goose Down
ALTER TABLE assistant_threads DROP COLUMN IF EXISTS edit_mode;
