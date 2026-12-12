-- +goose Up
CREATE TABLE story_reviews (
 id uuid PRIMARY KEY,
 story_id uuid NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
 reviewer_id text NOT NULL,
 headline text NOT NULL CHECK (char_length(headline) BETWEEN 1 AND 140),
 body text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 5000),
 tags text[] NOT NULL DEFAULT '{}' CHECK (cardinality(tags)<=5),
 spoiler boolean NOT NULL DEFAULT false,
 progress text NOT NULL DEFAULT '' CHECK (char_length(progress)<=80),
 revision bigint NOT NULL DEFAULT 1,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(story_id,reviewer_id)
);
CREATE INDEX reviews_by_story ON story_reviews(story_id,created_at DESC,id DESC);
CREATE INDEX reviews_by_reader ON story_reviews(reviewer_id,created_at DESC,id DESC);
CREATE TABLE review_replies (
 id uuid PRIMARY KEY,
 review_id uuid NOT NULL REFERENCES story_reviews(id) ON DELETE CASCADE,
 author_id text NOT NULL,
 body text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 1500),
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX replies_by_review ON review_replies(review_id,created_at DESC,id DESC);

ALTER TABLE guestbook_entries DROP CONSTRAINT guestbook_entries_kind_check,
 ADD COLUMN review_id uuid UNIQUE REFERENCES story_reviews(id) ON DELETE CASCADE,
 ADD CONSTRAINT guestbook_entries_kind_check CHECK (
 (kind IN ('note','question','appreciation') AND review_id IS NULL)
 OR (kind='review' AND review_id IS NOT NULL));

ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
 'story.view','chapter.view','story.delete','competition.view','competition.delete',
 'competition.settle','competition.cancel','review.delete','review-reply.delete'
));

-- +goose Down
ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
 'story.view','chapter.view','story.delete','competition.view','competition.delete',
 'competition.settle','competition.cancel'
)) NOT VALID;
DELETE FROM guestbook_entries WHERE review_id IS NOT NULL;
ALTER TABLE guestbook_entries DROP CONSTRAINT guestbook_entries_kind_check,
 DROP COLUMN review_id,
 ADD CONSTRAINT guestbook_entries_kind_check CHECK(kind IN ('note','question','appreciation'));
DROP TABLE review_replies,story_reviews;
