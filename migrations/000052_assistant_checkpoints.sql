-- +goose Up
-- What one approved assistant change wrote, so the writer can rewind it. The
-- browser records it after applying; `items` holds each record's prior state.
CREATE TABLE assistant_checkpoints (
  id UUID PRIMARY KEY,
  thread_id UUID NOT NULL REFERENCES assistant_threads(id) ON DELETE CASCADE,
  message_key TEXT NOT NULL CHECK (char_length(message_key) BETWEEN 1 AND 200),
  approval_id TEXT NOT NULL CHECK (char_length(approval_id) BETWEEN 1 AND 200),
  items JSONB NOT NULL CHECK (jsonb_typeof(items) = 'array'),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  rewound_at TIMESTAMPTZ,
  rewind_results JSONB CHECK (rewind_results IS NULL OR jsonb_typeof(rewind_results) = 'array'),
  UNIQUE (thread_id, approval_id)
);
CREATE INDEX assistant_checkpoints_thread_idx ON assistant_checkpoints (thread_id, created_at);

-- +goose Down
DROP TABLE IF EXISTS assistant_checkpoints;
