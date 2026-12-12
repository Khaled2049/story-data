-- +goose Up
ALTER TABLE guestbook_entries ADD COLUMN thanked boolean NOT NULL DEFAULT false,
 ADD COLUMN reader_request_id uuid,
 ADD UNIQUE(author_id, reader_request_id);

CREATE TABLE story_follows (
 user_id text NOT NULL,
 story_id uuid NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
 PRIMARY KEY(user_id, story_id)
);
CREATE INDEX story_follows_story_idx ON story_follows(story_id);

CREATE TABLE guestbook_daily_events (
 day date NOT NULL DEFAULT current_date,
 event text NOT NULL CHECK(event IN ('invitation','note','story-open')),
 total bigint NOT NULL DEFAULT 1,
 PRIMARY KEY(day,event)
);

-- +goose Down
DROP TABLE guestbook_daily_events, story_follows;
ALTER TABLE guestbook_entries DROP COLUMN thanked, DROP COLUMN reader_request_id;
