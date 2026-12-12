-- +goose Up
ALTER TABLE guestbook_entries DROP CONSTRAINT guestbook_entries_kind_check,
 ADD CONSTRAINT guestbook_entries_kind_check CHECK (
 (kind IN ('note','question','appreciation','recommendation','writing','reading','milestone','feedback','excerpt','behind','list','club') AND review_id IS NULL)
 OR (kind='review' AND review_id IS NOT NULL)),
 ADD COLUMN community boolean NOT NULL DEFAULT false CHECK (NOT community OR owner_id=author_id),
 ADD COLUMN chapter_id uuid REFERENCES chapters(id) ON DELETE SET NULL,
 ADD COLUMN quote_revision bigint,
 ADD COLUMN quotation text CHECK (char_length(quotation)<=240),
 ADD COLUMN club_id uuid REFERENCES book_clubs(id) ON DELETE SET NULL,
 ADD COLUMN list_books uuid[] CHECK (cardinality(list_books) BETWEEN 2 AND 5),
 ADD COLUMN signature text NOT NULL DEFAULT '' CHECK (char_length(signature)<=80),
 ADD COLUMN stamp text NOT NULL DEFAULT '';
CREATE INDEX guestbook_community ON guestbook_entries(created_at DESC,id DESC) WHERE community;
CREATE INDEX guestbook_chapter ON guestbook_entries(chapter_id) WHERE chapter_id IS NOT NULL;
CREATE INDEX guestbook_club ON guestbook_entries(club_id) WHERE club_id IS NOT NULL;

CREATE TABLE guestbook_reactions (
 entry_id uuid NOT NULL REFERENCES guestbook_entries(id) ON DELETE CASCADE,
 user_id text NOT NULL,
 reaction text NOT NULL CHECK (reaction IN ('inspiring','beautiful','encourage')),
 PRIMARY KEY(entry_id,user_id)
);
CREATE TABLE saved_stories (
 user_id text NOT NULL,
 story_id uuid NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
 saved_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(user_id,story_id)
);
CREATE INDEX saved_stories_story ON saved_stories(story_id);
ALTER TABLE guestbook_daily_events DROP CONSTRAINT guestbook_daily_events_event_check,
 ADD CONSTRAINT guestbook_daily_events_event_check CHECK (event IN ('invitation','note','story-open','first-note','continue','report-click'));

-- +goose Down
DELETE FROM guestbook_daily_events WHERE event IN ('first-note','continue','report-click');
ALTER TABLE guestbook_daily_events DROP CONSTRAINT guestbook_daily_events_event_check,
 ADD CONSTRAINT guestbook_daily_events_event_check CHECK (event IN ('invitation','note','story-open'));
DROP TABLE saved_stories,guestbook_reactions;
UPDATE guestbook_entries SET kind='note' WHERE kind NOT IN ('note','question','appreciation','review');
ALTER TABLE guestbook_entries DROP CONSTRAINT guestbook_entries_kind_check,
 ADD CONSTRAINT guestbook_entries_kind_check CHECK (
 (kind IN ('note','question','appreciation') AND review_id IS NULL)
 OR (kind='review' AND review_id IS NOT NULL)),
 DROP COLUMN community,DROP COLUMN chapter_id,DROP COLUMN quote_revision,DROP COLUMN quotation,
 DROP COLUMN club_id,DROP COLUMN list_books,DROP COLUMN signature,DROP COLUMN stamp;
