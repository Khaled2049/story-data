-- +goose Up
ALTER TABLE guestbook_entries ADD COLUMN kind text NOT NULL DEFAULT 'note'
 CHECK (kind IN ('note','question','appreciation'));
CREATE INDEX guestbook_entries_kind_idx ON guestbook_entries(owner_id,kind,created_at DESC,id DESC);
CREATE TABLE guestbook_settings (
 owner_id text PRIMARY KEY,
 welcome text NOT NULL DEFAULT '' CHECK (char_length(welcome)<=400),
 feedback text[] NOT NULL DEFAULT '{}',
 story_id uuid REFERENCES stories(id) ON DELETE SET NULL,
 introduction text NOT NULL DEFAULT '' CHECK (char_length(introduction)<=240),
 pinned_id uuid REFERENCES guestbook_entries(id) ON DELETE SET NULL
);
CREATE INDEX guestbook_settings_pin ON guestbook_settings(pinned_id) WHERE pinned_id IS NOT NULL;
CREATE INDEX guestbook_settings_story ON guestbook_settings(story_id) WHERE story_id IS NOT NULL;

-- +goose Down
DROP TABLE guestbook_settings;
ALTER TABLE guestbook_entries DROP COLUMN kind;
