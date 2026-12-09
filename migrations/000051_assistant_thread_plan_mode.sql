-- +goose Up
-- Plan mode is remembered per thread, like the chosen model.
ALTER TABLE assistant_threads ADD COLUMN plan_mode BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE assistant_threads DROP COLUMN IF EXISTS plan_mode;
