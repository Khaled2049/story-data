-- +goose Up
-- The writer's story memory: short entries the assistant reads on every run.
-- Owner-only; never served publicly or read by recs.
CREATE TABLE story_memory (
  story_id UUID PRIMARY KEY REFERENCES stories(id) ON DELETE CASCADE,
  entries JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(entries) = 'array'),
  revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS story_memory;
