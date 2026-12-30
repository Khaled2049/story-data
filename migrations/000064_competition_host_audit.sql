-- +goose Up
-- A host's own edits and cancels are recorded like the admin page's, since
-- hosting is an admin power.
ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
  'story.view', 'chapter.view', 'story.delete',
  'competition.view', 'competition.delete', 'competition.settle', 'competition.cancel',
  'competition.update', 'competition.host_cancel',
  'review.delete', 'review-reply.delete', 'comment.remove'
));

-- +goose Down
DELETE FROM admin_audit WHERE action IN ('competition.update', 'competition.host_cancel');
ALTER TABLE admin_audit DROP CONSTRAINT admin_audit_action_check;
ALTER TABLE admin_audit ADD CONSTRAINT admin_audit_action_check CHECK (action IN (
  'story.view', 'chapter.view', 'story.delete',
  'competition.view', 'competition.delete', 'competition.settle', 'competition.cancel',
  'review.delete', 'review-reply.delete', 'comment.remove'
));
