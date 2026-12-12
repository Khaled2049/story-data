-- +goose Up
-- A paragraph comment is a story comment anchored to one paragraph of a
-- chapter. The anchor is the paragraph's text fingerprint, its index when the
-- comment was written and a short excerpt; reads match it against the
-- chapter's current text (internal/store/paragraphs.go).
ALTER TABLE story_comments
  ADD COLUMN chapter_id UUID REFERENCES chapters(id) ON DELETE CASCADE,
  ADD COLUMN anchor_hash TEXT,
  ADD COLUMN anchor_index INT,
  -- Which copy of a repeated paragraph (a scene-break "***", say) it was on.
  ADD COLUMN anchor_occurrence INT,
  ADD COLUMN anchor_excerpt TEXT,
  ADD CONSTRAINT story_comments_anchor_all_or_none CHECK (
    (chapter_id IS NULL AND anchor_hash IS NULL AND anchor_index IS NULL
     AND anchor_occurrence IS NULL AND anchor_excerpt IS NULL)
    OR (chapter_id IS NOT NULL AND anchor_hash IS NOT NULL AND anchor_index >= 0
        AND anchor_occurrence >= 0 AND char_length(anchor_excerpt) BETWEEN 1 AND 160)
  );

CREATE INDEX story_comments_chapter_anchor_idx
  ON story_comments (chapter_id, anchor_hash) WHERE chapter_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS story_comments_chapter_anchor_idx;
ALTER TABLE story_comments
  DROP CONSTRAINT IF EXISTS story_comments_anchor_all_or_none,
  DROP COLUMN IF EXISTS anchor_excerpt,
  DROP COLUMN IF EXISTS anchor_occurrence,
  DROP COLUMN IF EXISTS anchor_index,
  DROP COLUMN IF EXISTS anchor_hash,
  DROP COLUMN IF EXISTS chapter_id;
