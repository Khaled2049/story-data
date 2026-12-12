-- +goose Up
ALTER TABLE guestbook_entries
  ADD COLUMN story_id UUID REFERENCES stories(id) ON DELETE SET NULL,
  ADD COLUMN spoiler BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX guestbook_story_idx ON guestbook_entries(story_id) WHERE story_id IS NOT NULL;

CREATE TABLE guestbook_blocks (
  owner_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  PRIMARY KEY (owner_id, user_id),
  CHECK (owner_id <> user_id)
);

-- +goose Down
DROP TABLE guestbook_blocks;
ALTER TABLE guestbook_entries DROP COLUMN story_id, DROP COLUMN spoiler;
