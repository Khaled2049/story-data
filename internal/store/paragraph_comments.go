package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ParagraphCommentInput starts a thread on a paragraph (ParagraphIndex and
// Anchor, as the summary or ParagraphsOf gave them) or replies to one
// (ParentID). A reply inherits its parent's anchor.
type ParagraphCommentInput struct {
	Message        string `json:"message"`
	ParentID       string `json:"parentId"`
	ParagraphIndex *int   `json:"paragraphIndex"`
	Anchor         string `json:"anchor"`
}

type ParagraphCommentCount struct {
	Index  int    `json:"index"`
	Anchor string `json:"anchor"`
	Count  int64  `json:"count"`
}

type ParagraphCommentSummary struct {
	Paragraphs    []ParagraphCommentCount `json:"paragraphs"`
	DetachedCount int64                   `json:"detachedCount"`
}

const commentSelect = `
	SELECT c.id, c.story_id, c.message, c.user_id, c.parent_id, c.created_at, c.updated_at,
	       COALESCE(p.username, ''), count(l.user_id), COALESCE(bool_or(l.user_id = $2), false),
	       c.chapter_id, c.anchor_hash, c.anchor_index, c.anchor_excerpt, c.anchor_occurrence, c.removed_by
	FROM story_comments c
	LEFT JOIN story_comment_likes l ON l.comment_id = c.id
	LEFT JOIN public_profiles p ON p.user_id = c.user_id`

// releasedChapterContent is the draft rule for paragraph comments: the story
// must be published and the chapter released, or the chapter does not exist.
func (s *Store) releasedChapterContent(ctx context.Context, q pgx.Tx, storyID, chapterID string) (string, error) {
	if _, err := uuid.Parse(chapterID); err != nil {
		return "", ErrNotFound
	}
	query := `
		SELECT ch.content FROM chapters ch JOIN stories st ON st.id = ch.story_id
		WHERE ch.id=$2 AND ch.story_id=$1 AND st.is_published AND ch.published_at IS NOT NULL`
	var row pgx.Row
	if q != nil {
		// Held until commit, so the text a new comment is anchored to cannot
		// change under it.
		row = q.QueryRow(ctx, query+` FOR SHARE OF ch`, storyID, chapterID)
	} else {
		row = s.db.QueryRow(ctx, query, storyID, chapterID)
	}
	var content string
	err := row.Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return content, err
}

func resolveCommentIndex(c *Comment, resolver anchorResolver) {
	if c.Anchor == nil || c.anchorIndex == nil || c.anchorOccur == nil {
		return
	}
	if index, ok := resolver.resolve(*c.Anchor, *c.anchorIndex, *c.anchorOccur); ok {
		c.ParagraphIndex = &index
	}
}

// GetParagraphCommentSummary lists every commentable paragraph with its
// fingerprint, which a reader needs to start a thread, and its comment count
// including replies.
func (s *Store) GetParagraphCommentSummary(ctx context.Context, storyID, chapterID string) (ParagraphCommentSummary, error) {
	content, err := s.releasedChapterContent(ctx, nil, storyID, chapterID)
	if err != nil {
		return ParagraphCommentSummary{}, err
	}
	paragraphs := ParagraphsOf(content)
	resolver := newAnchorResolver(paragraphs)
	out := ParagraphCommentSummary{Paragraphs: make([]ParagraphCommentCount, len(paragraphs))}
	for i, p := range paragraphs {
		out.Paragraphs[i] = ParagraphCommentCount{Index: p.Index, Anchor: p.Hash}
	}
	rows, err := s.db.Query(ctx, `
		SELECT anchor_hash, anchor_index, anchor_occurrence, count(*) FROM story_comments
		WHERE chapter_id=$1 AND removed_at IS NULL GROUP BY anchor_hash, anchor_index, anchor_occurrence`, chapterID)
	if err != nil {
		return ParagraphCommentSummary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		var stored, occurrence int
		var n int64
		if err := rows.Scan(&hash, &stored, &occurrence, &n); err != nil {
			return ParagraphCommentSummary{}, err
		}
		if index, ok := resolver.resolve(hash, stored, occurrence); ok {
			out.Paragraphs[index].Count += n
		} else {
			out.DetachedCount += n
		}
	}
	return out, rows.Err()
}

// ListParagraphComments returns the thread on one paragraph, or with detached
// set, every comment whose paragraph is no longer in the chapter's text.
func (s *Store) ListParagraphComments(ctx context.Context, storyID, chapterID, viewer, anchor string, index int, detached bool) ([]Comment, error) {
	content, err := s.releasedChapterContent(ctx, nil, storyID, chapterID)
	if err != nil {
		return nil, err
	}
	resolver := newAnchorResolver(ParagraphsOf(content))
	var rows pgx.Rows
	if detached {
		rows, err = s.db.Query(ctx, commentSelect+`
			WHERE c.chapter_id = $1 AND NOT (c.anchor_hash = ANY($3))
			GROUP BY c.id, p.username ORDER BY c.created_at, c.id`, chapterID, viewer, resolver.hashes())
	} else {
		if strings.TrimSpace(anchor) == "" || index < 0 {
			return nil, ErrValidation
		}
		rows, err = s.db.Query(ctx, commentSelect+`
			WHERE c.chapter_id = $1 AND c.anchor_hash = $3
			GROUP BY c.id, p.username ORDER BY c.created_at, c.id`, chapterID, viewer, anchor)
	}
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
		resolveCommentIndex(&comment, resolver)
		// A repeated paragraph shares its hash; keep only this one's thread.
		if !detached && (comment.ParagraphIndex == nil || *comment.ParagraphIndex != index) {
			continue
		}
		comments = append(comments, comment)
	}
	return comments, rows.Err()
}

func (s *Store) CreateParagraphComment(ctx context.Context, storyID, chapterID, userID string, input ParagraphCommentInput) (Comment, error) {
	input.Message = strings.TrimSpace(input.Message)
	if input.Message == "" || len(input.Message) > 10000 {
		return Comment{}, ErrValidation
	}
	if input.ParentID == "" && (input.ParagraphIndex == nil || strings.TrimSpace(input.Anchor) == "") {
		return Comment{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback(ctx)
	content, err := s.releasedChapterContent(ctx, tx, storyID, chapterID)
	if err != nil {
		return Comment{}, err
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT paragraph_comments_open FROM stories WHERE id=$1`, storyID).Scan(&open); err != nil {
		return Comment{}, err
	}
	if !open {
		return Comment{}, sentinelErrf(ErrForbidden, "paragraph comments are closed on this story")
	}
	paragraphs := ParagraphsOf(content)
	resolver := newAnchorResolver(paragraphs)

	var parent any
	var hash, excerpt string
	var index, occurrence int
	if input.ParentID != "" {
		parentID, err := uuid.Parse(input.ParentID)
		if err != nil {
			return Comment{}, ErrNotFound
		}
		err = tx.QueryRow(ctx, `
			SELECT anchor_hash, anchor_index, anchor_occurrence, anchor_excerpt FROM story_comments
			WHERE id=$1 AND story_id=$2 AND chapter_id=$3 AND removed_at IS NULL`, parentID, storyID, chapterID).Scan(&hash, &index, &occurrence, &excerpt)
		if errors.Is(err, pgx.ErrNoRows) {
			return Comment{}, ErrNotFound
		}
		if err != nil {
			return Comment{}, err
		}
		parent = parentID
	} else {
		resolved, ok := locateParagraph(paragraphs, resolver, *input.ParagraphIndex, input.Anchor)
		if !ok {
			return Comment{}, conflictErrf("paragraph changed since the chapter was loaded")
		}
		hash, index, excerpt = paragraphs[resolved].Hash, resolved, paragraphs[resolved].Excerpt
		occurrence = occurrenceOf(paragraphs, resolved)
	}

	if err = s.consumeDailyQuota(ctx, tx, userID, "comment", MaxCommentsPerDay); err != nil {
		return Comment{}, err
	}
	row := tx.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO story_comments (id, story_id, user_id, parent_id, message, chapter_id, anchor_hash, anchor_index, anchor_excerpt, anchor_occurrence)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			RETURNING id, story_id, message, user_id, parent_id, created_at, updated_at,
			          chapter_id, anchor_hash, anchor_index, anchor_excerpt, anchor_occurrence, removed_by
		)
		SELECT i.id, i.story_id, i.message, i.user_id, i.parent_id, i.created_at, i.updated_at,
		       COALESCE(p.username, ''), 0::bigint, false,
		       i.chapter_id, i.anchor_hash, i.anchor_index, i.anchor_excerpt, i.anchor_occurrence, i.removed_by
		FROM inserted i LEFT JOIN public_profiles p ON p.user_id = i.user_id`,
		uuid.New(), storyID, userID, parent, input.Message, chapterID, hash, index, excerpt, occurrence)
	comment, err := scanComment(row)
	if err != nil {
		return Comment{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Comment{}, err
	}
	resolveCommentIndex(&comment, resolver)
	return comment, nil
}

// locateParagraph trusts the reader's index only when that paragraph still has
// the fingerprint the reader saw; otherwise it follows the fingerprint (a
// paragraph was inserted above), and fails if the text itself changed.
func locateParagraph(paragraphs []Paragraph, resolver anchorResolver, index int, anchor string) (int, bool) {
	if index >= 0 && index < len(paragraphs) && paragraphs[index].Hash == anchor {
		return index, true
	}
	return resolver.resolve(anchor, index, -1)
}

// paragraphCommentGate applies the draft rule to an existing comment. It
// returns the chapter text for a paragraph comment ("" for a story comment),
// and ErrNotFound when its chapter is not released any more.
func (s *Store) paragraphCommentGate(ctx context.Context, storyID, commentID string) (string, error) {
	var chapterID *uuid.UUID
	err := s.db.QueryRow(ctx, `SELECT chapter_id FROM story_comments WHERE id=$1 AND story_id=$2`, commentID, storyID).Scan(&chapterID)
	if errors.Is(err, pgx.ErrNoRows) || chapterID == nil {
		// A missing comment is left to the caller, which already reports it.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.releasedChapterContent(ctx, nil, storyID, chapterID.String())
}

func withParagraphIndex(c Comment, content string) Comment {
	if content != "" {
		resolveCommentIndex(&c, newAnchorResolver(ParagraphsOf(content)))
	}
	return c
}
