-- +goose Up
-- A removed comment that still has replies stays as a tombstone, so the
-- replies keep their context; its text is cleared. removed_by says who
-- removed it: its author, the story's owner, or an admin.
ALTER TABLE story_comments
  ADD COLUMN removed_at TIMESTAMPTZ,
  ADD COLUMN removed_by TEXT,
  DROP CONSTRAINT story_comments_message_check,
  ADD CONSTRAINT story_comments_message_check CHECK (
    (removed_at IS NULL AND removed_by IS NULL AND char_length(message) BETWEEN 1 AND 10000)
    OR (removed_at IS NOT NULL AND removed_by IN ('author', 'owner', 'admin') AND message = '')
  );

-- The writer can close a story to new paragraph comments; existing ones stay.
ALTER TABLE stories
  ADD COLUMN paragraph_comments_open BOOLEAN NOT NULL DEFAULT true;

-- The review actions belong to the guestbook reviews migration (000059); they are
-- listed here too so this list is right whichever of the two is applied last.
ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
  'story.view', 'chapter.view', 'story.delete',
  'competition.view', 'competition.delete', 'competition.settle', 'competition.cancel',
  'review.delete', 'review-reply.delete', 'comment.remove'
));

-- +goose Down
DELETE FROM admin_audit WHERE action = 'comment.remove';
ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
  'story.view', 'chapter.view', 'story.delete',
  'competition.view', 'competition.delete', 'competition.settle', 'competition.cancel',
  'review.delete', 'review-reply.delete'
));
ALTER TABLE stories DROP COLUMN IF EXISTS paragraph_comments_open;
DELETE FROM story_comments WHERE removed_at IS NOT NULL;
ALTER TABLE story_comments
  DROP CONSTRAINT story_comments_message_check,
  DROP COLUMN IF EXISTS removed_by,
  DROP COLUMN IF EXISTS removed_at,
  ADD CONSTRAINT story_comments_message_check CHECK (char_length(message) BETWEEN 1 AND 10000);
