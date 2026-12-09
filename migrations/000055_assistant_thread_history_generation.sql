-- +goose Up
-- Counts truncations, which reuse message sequences, so a /compact summary
-- written from messages read before one can be told apart and refused.
ALTER TABLE assistant_threads
  ADD COLUMN history_generation BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE assistant_threads
  DROP COLUMN IF EXISTS history_generation;
