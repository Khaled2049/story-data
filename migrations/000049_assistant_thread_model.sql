-- +goose Up
-- The writer's chosen model for a thread, "provider/model"; NULL means the
-- platform default. Only the shape is checked: creditProxy decides what runs.
ALTER TABLE assistant_threads
  ADD COLUMN model TEXT
    CHECK (model IS NULL OR (
      char_length(model) <= 120
      AND model ~ '^(gemini|anthropic|openai)/[A-Za-z0-9][A-Za-z0-9._:-]*$'
    ));

-- +goose Down
ALTER TABLE assistant_threads DROP COLUMN IF EXISTS model;
