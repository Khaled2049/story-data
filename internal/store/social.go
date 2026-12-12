package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type StorySocial struct {
	LikeCount     int64    `json:"likeCount"`
	AverageRating *float64 `json:"averageRating,omitempty"`
	RatingsCount  int      `json:"ratingsCount"`
}

type StorySocialMe struct {
	Liked  bool `json:"liked"`
	Rating *int `json:"rating,omitempty"`
}

type Comment struct {
	ID       string  `json:"id"`
	StoryID  string  `json:"storyId"`
	Message  string  `json:"message"`
	UserID   string  `json:"userId"`
	ParentID *string `json:"parentId,omitempty"`
	// Joined from public_profiles rather than stored, so a rename shows up on
	// every past comment at once. Empty when the author has no profile yet.
	AuthorUsername string    `json:"authorUsername"`
	LikeCount      int64     `json:"likeCount"`
	LikedByMe      bool      `json:"likedByMe"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	// Set only on a paragraph comment. ParagraphIndex is where the anchor
	// matches the chapter's current text, and nil when it no longer does.
	ChapterID      *string `json:"chapterId,omitempty"`
	Anchor         *string `json:"anchor,omitempty"`
	ParagraphIndex *int    `json:"paragraphIndex,omitempty"`
	Excerpt        *string `json:"excerpt,omitempty"`
	// Removed is who removed a comment kept as a tombstone for its replies
	// ("author", "owner" or "admin"); its text and author are not returned.
	Removed     string `json:"removed,omitempty"`
	anchorIndex *int
	anchorOccur *int
}

type CommentInput struct {
	Message  string `json:"message"`
	ParentID string `json:"parentId"`
}

func (s *Store) StorySocialSummary(ctx context.Context, storyID string) (StorySocial, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return StorySocial{}, err
	}
	return s.storySocialSummary(ctx, storyID)
}

func (s *Store) StorySocialMe(ctx context.Context, storyID, userID string) (StorySocialMe, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return StorySocialMe{}, err
	}
	var out StorySocialMe
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM story_likes WHERE story_id=$1 AND user_id=$2)`, storyID, userID).Scan(&out.Liked); err != nil {
		return StorySocialMe{}, err
	}
	var rating int
	err := s.db.QueryRow(ctx, `SELECT rating FROM story_ratings WHERE story_id=$1 AND user_id=$2`, storyID, userID).Scan(&rating)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return StorySocialMe{}, err
	}
	out.Rating = &rating
	return out, nil
}

func (s *Store) SetStoryLike(ctx context.Context, storyID, userID string, liked bool) (StorySocial, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return StorySocial{}, err
	}
	if liked {
		_, err := s.db.Exec(ctx, `INSERT INTO story_likes (story_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, storyID, userID)
		if err != nil {
			return StorySocial{}, err
		}
	} else if _, err := s.db.Exec(ctx, `DELETE FROM story_likes WHERE story_id=$1 AND user_id=$2`, storyID, userID); err != nil {
		return StorySocial{}, err
	}
	return s.storySocialSummary(ctx, storyID)
}

func (s *Store) CreateStoryRating(ctx context.Context, storyID, userID string, rating int) (StorySocial, error) {
	if rating < 1 || rating > 5 {
		return StorySocial{}, ErrValidation
	}
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return StorySocial{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return StorySocial{}, err
	}
	defer tx.Rollback(ctx)
	if err = s.consumeDailyQuota(ctx, tx, userID, "rating", MaxRatingsPerDay); err != nil {
		return StorySocial{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO story_ratings (story_id, user_id, rating) VALUES ($1,$2,$3)`, storyID, userID, rating); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return StorySocial{}, ErrConflict
		}
		return StorySocial{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return StorySocial{}, err
	}
	return s.storySocialSummary(ctx, storyID)
}

// viewer may be empty for an anonymous reader, in which case likedByMe is
// false for every row. One join and aggregate rather than a count per comment:
// a story's thread is the highest fan-out read in the app.
func (s *Store) ListPublicComments(ctx context.Context, storyID, viewer string) ([]Comment, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT c.id, c.story_id, c.message, c.user_id, c.parent_id, c.created_at, c.updated_at,
		       COALESCE(p.username, ''), count(l.user_id), COALESCE(bool_or(l.user_id = $2), false),
		       c.chapter_id, c.anchor_hash, c.anchor_index, c.anchor_excerpt, c.anchor_occurrence, c.removed_by
		FROM story_comments c
		LEFT JOIN story_comment_likes l ON l.comment_id = c.id
		LEFT JOIN public_profiles p ON p.user_id = c.user_id
		WHERE c.story_id = $1 AND c.chapter_id IS NULL
		GROUP BY c.id, p.username
		ORDER BY c.created_at, c.id`, storyID, viewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	comments := []Comment{}
	for rows.Next() {
		comment, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		comments = append(comments, comment)
	}
	return comments, rows.Err()
}

// SetCommentLike is idempotent in both directions so a double-tap cannot 409.
func (s *Store) SetCommentLike(ctx context.Context, storyID, commentID, userID string, liked bool) (Comment, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return Comment{}, err
	}
	id, err := uuid.Parse(commentID)
	if err != nil {
		return Comment{}, ErrNotFound
	}
	content, err := s.paragraphCommentGate(ctx, storyID, commentID)
	if err != nil {
		return Comment{}, err
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM story_comments WHERE id=$1 AND story_id=$2 AND removed_at IS NULL)`, id, storyID).Scan(&exists); err != nil {
		return Comment{}, err
	}
	if !exists {
		return Comment{}, ErrNotFound
	}
	if liked {
		_, err = s.db.Exec(ctx, `INSERT INTO story_comment_likes (comment_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, id, userID)
	} else {
		_, err = s.db.Exec(ctx, `DELETE FROM story_comment_likes WHERE comment_id=$1 AND user_id=$2`, id, userID)
	}
	if err != nil {
		return Comment{}, err
	}
	row := s.db.QueryRow(ctx, `
		SELECT c.id, c.story_id, c.message, c.user_id, c.parent_id, c.created_at, c.updated_at,
		       COALESCE(p.username, ''), count(l.user_id), COALESCE(bool_or(l.user_id = $2), false),
		       c.chapter_id, c.anchor_hash, c.anchor_index, c.anchor_excerpt, c.anchor_occurrence, c.removed_by
		FROM story_comments c
		LEFT JOIN story_comment_likes l ON l.comment_id = c.id
		LEFT JOIN public_profiles p ON p.user_id = c.user_id
		WHERE c.id = $1
		GROUP BY c.id, p.username`, id, userID)
	comment, err := scanComment(row)
	return withParagraphIndex(comment, content), err
}

func (s *Store) CreateComment(ctx context.Context, storyID, userID string, input CommentInput) (Comment, error) {
	input.Message = strings.TrimSpace(input.Message)
	if input.Message == "" || len(input.Message) > 10000 {
		return Comment{}, ErrValidation
	}
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return Comment{}, err
	}
	var parent any
	if input.ParentID != "" {
		parentID, err := uuid.Parse(input.ParentID)
		if err != nil {
			return Comment{}, ErrNotFound
		}
		var exists bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM story_comments WHERE id=$1 AND story_id=$2 AND chapter_id IS NULL AND removed_at IS NULL)`, parentID, storyID).Scan(&exists); err != nil {
			return Comment{}, err
		}
		if !exists {
			return Comment{}, ErrNotFound
		}
		parent = parentID
	}
	// The budget and the comment commit together: a user must not be able to
	// spend quota on a write that fails, nor slip a write past the count.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback(ctx)
	if err = s.consumeDailyQuota(ctx, tx, userID, "comment", MaxCommentsPerDay); err != nil {
		return Comment{}, err
	}
	row := tx.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO story_comments (id, story_id, user_id, parent_id, message)
			VALUES ($1,$2,$3,$4,$5)
			RETURNING id, story_id, message, user_id, parent_id, created_at, updated_at
		)
		SELECT i.id, i.story_id, i.message, i.user_id, i.parent_id, i.created_at, i.updated_at,
		       COALESCE(p.username, ''), 0::bigint, false, NULL::uuid, NULL::text, NULL::int, NULL::text, NULL::int, NULL::text
		FROM inserted i LEFT JOIN public_profiles p ON p.user_id = i.user_id`,
		uuid.New(), storyID, userID, parent, input.Message)
	comment, err := scanComment(row)
	if err != nil {
		return Comment{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Comment{}, err
	}
	return comment, nil
}

func (s *Store) UpdateComment(ctx context.Context, storyID, commentID, userID, message string) (Comment, error) {
	message = strings.TrimSpace(message)
	if message == "" || len(message) > 10000 {
		return Comment{}, ErrValidation
	}
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return Comment{}, err
	}
	if _, err := uuid.Parse(commentID); err != nil {
		return Comment{}, ErrNotFound
	}
	content, err := s.paragraphCommentGate(ctx, storyID, commentID)
	if err != nil {
		return Comment{}, err
	}
	row := s.db.QueryRow(ctx, `
		WITH updated AS (
			UPDATE story_comments SET message=$1, updated_at=now()
			WHERE id=$2 AND story_id=$3 AND user_id=$4 AND removed_at IS NULL
			RETURNING id, story_id, message, user_id, parent_id, created_at, updated_at,
			          chapter_id, anchor_hash, anchor_index, anchor_excerpt, anchor_occurrence, removed_by
		)
		SELECT u.id, u.story_id, u.message, u.user_id, u.parent_id, u.created_at, u.updated_at,
		       COALESCE(p.username, ''),
		       (SELECT count(*) FROM story_comment_likes l WHERE l.comment_id = u.id),
		       EXISTS(SELECT 1 FROM story_comment_likes l WHERE l.comment_id = u.id AND l.user_id = $4),
		       u.chapter_id, u.anchor_hash, u.anchor_index, u.anchor_excerpt, u.anchor_occurrence, u.removed_by
		FROM updated u LEFT JOIN public_profiles p ON p.user_id = u.user_id`, message, commentID, storyID, userID)
	comment, err := scanComment(row)
	if errors.Is(err, ErrNotFound) {
		// No row matched, which conflates "no such comment" with "not yours".
		// classifyCommentWrite is what turns the second into a 403.
		return Comment{}, s.classifyCommentWrite(ctx, storyID, commentID, userID)
	}
	return withParagraphIndex(comment, content), err
}

// DeleteComment removes a comment for its author or the story's owner.
func (s *Store) DeleteComment(ctx context.Context, storyID, commentID, userID string) error {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return err
	}
	if _, err := uuid.Parse(commentID); err != nil {
		return ErrNotFound
	}
	if _, err := s.paragraphCommentGate(ctx, storyID, commentID); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var author, owner string
	err = tx.QueryRow(ctx, `
		SELECT c.user_id, st.owner_id FROM story_comments c JOIN stories st ON st.id = c.story_id
		WHERE c.id=$1 AND c.story_id=$2 AND c.removed_at IS NULL FOR UPDATE OF c`, commentID, storyID).Scan(&author, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	role := "author"
	switch userID {
	case author:
	case owner:
		role = "owner"
	default:
		return ErrForbidden
	}
	if err := removeComment(ctx, tx, commentID, role); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// removeComment keeps a comment that has replies as a tombstone, so they keep
// their context, and deletes one that has none, along with any tombstoned
// ancestors it was the last reply to.
func removeComment(ctx context.Context, tx pgx.Tx, commentID, role string) error {
	var hasReplies bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM story_comments WHERE parent_id=$1)`, commentID).Scan(&hasReplies); err != nil {
		return err
	}
	if hasReplies {
		if _, err := tx.Exec(ctx, `UPDATE story_comments SET message='', removed_at=now(), removed_by=$2 WHERE id=$1`, commentID, role); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM story_comment_likes WHERE comment_id=$1`, commentID)
		return err
	}
	var parent *uuid.UUID
	if err := tx.QueryRow(ctx, `DELETE FROM story_comments WHERE id=$1 RETURNING parent_id`, commentID).Scan(&parent); err != nil {
		return err
	}
	for parent != nil {
		var next *uuid.UUID
		err := tx.QueryRow(ctx, `
			DELETE FROM story_comments c WHERE c.id=$1 AND c.removed_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM story_comments r WHERE r.parent_id=c.id)
			RETURNING c.parent_id`, *parent).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		parent = next
	}
	return nil
}

// AdminRemoveComment removes any comment, recording what it said in the audit
// log, since the comment itself no longer holds its text.
func (s *Store) AdminRemoveComment(ctx context.Context, actor, commentID string) error {
	if _, err := uuid.Parse(commentID); err != nil {
		return ErrNotFound
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var storyID, author, message string
	var chapterID *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT story_id::text, chapter_id, user_id, message FROM story_comments
		WHERE id=$1 AND removed_at IS NULL FOR UPDATE`, commentID).Scan(&storyID, &chapterID, &author, &message)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	detail := map[string]any{"storyId": storyID, "authorId": author, "message": message}
	if chapterID != nil {
		detail["chapterId"] = chapterID.String()
	}
	if err := writeAdminAudit(ctx, tx, actor, "comment.remove", commentID, detail); err != nil {
		return err
	}
	if err := removeComment(ctx, tx, commentID, "admin"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) storySocialSummary(ctx context.Context, storyID string) (StorySocial, error) {
	var out StorySocial
	err := s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM story_likes WHERE story_id=$1), (SELECT round(avg(rating)::numeric, 1) FROM story_ratings WHERE story_id=$1), (SELECT count(*) FROM story_ratings WHERE story_id=$1)`, storyID).Scan(&out.LikeCount, &out.AverageRating, &out.RatingsCount)
	return out, err
}

func (s *Store) classifyCommentWrite(ctx context.Context, storyID, commentID, userID string) error {
	var owner string
	var removed bool
	err := s.db.QueryRow(ctx, `SELECT user_id, removed_at IS NOT NULL FROM story_comments WHERE id=$1 AND story_id=$2`, commentID, storyID).Scan(&owner, &removed)
	if errors.Is(err, pgx.ErrNoRows) || removed {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner != userID {
		return ErrForbidden
	}
	return ErrConflict
}

func scanComment(row pgx.Row) (Comment, error) {
	var out Comment
	var id, storyID uuid.UUID
	var parentID, chapterID *uuid.UUID
	var removedBy *string
	err := row.Scan(&id, &storyID, &out.Message, &out.UserID, &parentID, &out.CreatedAt, &out.UpdatedAt, &out.AuthorUsername, &out.LikeCount, &out.LikedByMe,
		&chapterID, &out.Anchor, &out.anchorIndex, &out.Excerpt, &out.anchorOccur, &removedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		// Surfaced by SetCommentLike's re-read when the comment is deleted
		// mid-call. Left raw it becomes a 500 for what is really a 404.
		return Comment{}, ErrNotFound
	}
	out.ID, out.StoryID = id.String(), storyID.String()
	if parentID != nil {
		value := parentID.String()
		out.ParentID = &value
	}
	if chapterID != nil {
		value := chapterID.String()
		out.ChapterID = &value
	}
	if removedBy != nil {
		out.Removed = *removedBy
		out.UserID, out.AuthorUsername, out.LikeCount, out.LikedByMe = "", "", 0, false
	}
	return out, err
}
