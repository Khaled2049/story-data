-- +goose Up
-- What /compact folded the older conversation into, and the last message it covers.
ALTER TABLE assistant_threads
  ADD COLUMN summary TEXT CHECK (summary IS NULL OR char_length(summary) BETWEEN 1 AND 8000),
  ADD COLUMN summary_through BIGINT CHECK (summary_through IS NULL OR summary_through > 0),
  ADD CONSTRAINT assistant_threads_summary_pair CHECK ((summary IS NULL) = (summary_through IS NULL));

-- +goose Down
ALTER TABLE assistant_threads
  DROP CONSTRAINT IF EXISTS assistant_threads_summary_pair,
  DROP COLUMN IF EXISTS summary_through,
  DROP COLUMN IF EXISTS summary;
