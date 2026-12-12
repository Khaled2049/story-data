package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ReviewInput struct {
	Headline string   `json:"headline"`
	Body     string   `json:"body"`
	Tags     []string `json:"tags"`
	Progress string   `json:"progress"`
	Spoiler  bool     `json:"spoiler"`
	// Only explicit changes to sharing should affect a previously removed reference.
	Share *bool `json:"share"`
}

// All three surfaces read the same projection. Nothing from the review is
// copied into guestbook text, which older clients may display unconditionally.
const reviewSelect = `SELECT jsonb_build_object(
 'id',r.id,'reviewerId',r.reviewer_id,'username',COALESCE(u.username,'reader'),
 'headline',r.headline,'body',r.body,'progress',r.progress,'tags',r.tags,
 'spoiler',r.spoiler,'revision',r.revision,'createdAt',r.created_at,
 'ownerId',s.owner_id,'story',` + guestbookBookJSON + `,
 'shared',EXISTS(SELECT 1 FROM guestbook_entries g WHERE g.review_id=r.id),
 'replyCount',(SELECT count(*) FROM review_replies c WHERE c.review_id=r.id))`

const reviewFrom = ` FROM story_reviews r JOIN stories s ON s.id=r.story_id AND s.is_published
 LEFT JOIN public_profiles p ON p.user_id=s.owner_id
 LEFT JOIN public_profiles u ON u.user_id=r.reviewer_id `

type ReviewPage struct {
	Items      []json.RawMessage `json:"items"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

func (s *Store) ListReviews(ctx context.Context, story, reviewer, thread, cursor string) (ReviewPage, error) {
	page := ReviewPage{Items: []json.RawMessage{}}
	query := reviewSelect + `,r.created_at,r.id` + reviewFrom
	var args []any
	if thread != "" {
		query = `SELECT jsonb_build_object('id',r.id,'authorId',r.author_id,'username',COALESCE(u.username,'reader'),
 'body',r.body,'createdAt',r.created_at),r.created_at,r.id
 FROM review_replies r JOIN story_reviews v ON v.id=r.review_id JOIN stories s ON s.id=v.story_id AND s.is_published
 LEFT JOIN public_profiles u ON u.user_id=r.author_id WHERE r.review_id=$1`
		args = []any{thread}
	} else if story != "" {
		query += " WHERE r.story_id=$1"
		args = []any{story}
		if reviewer != "" {
			query += " AND r.reviewer_id=$2"
			args = append(args, reviewer)
		}
	} else if reviewer != "" {
		query += " WHERE r.reviewer_id=$1"
		args = []any{reviewer}
	} else {
		return page, ErrValidation
	}
	if cursor != "" {
		c, err := decodeGuestbookCursor(cursor)
		if err != nil {
			return page, ErrValidation
		}
		args = append(args, c.CreatedAt, c.ID)
		query += " AND (r.created_at,r.id)<($" + strconvArg(len(args)-1) + ",$" + strconvArg(len(args)) + ")"
	}
	rows, err := s.db.Query(ctx, query+" ORDER BY r.created_at DESC,r.id DESC LIMIT 11", args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var last guestbookCursor
	for rows.Next() {
		if len(page.Items) == 10 {
			b, _ := json.Marshal(last)
			page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
			break
		}
		var item json.RawMessage
		var id uuid.UUID
		if err = rows.Scan(&item, &last.CreatedAt, &id); err != nil {
			return page, err
		}
		last.ID = id.String()
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

func (s *Store) SaveReview(ctx context.Context, story, user string, revision int64, in ReviewInput) error {
	in.Headline = strings.TrimSpace(in.Headline)
	in.Body = strings.TrimSpace(in.Body)
	in.Progress = strings.TrimSpace(in.Progress)
	if in.Headline == "" || in.Body == "" || utf8.RuneCountInString(in.Headline) > 140 || utf8.RuneCountInString(in.Body) > 5000 || utf8.RuneCountInString(in.Progress) > 80 || len(in.Tags) > 5 {
		return ErrValidation
	}
	if in.Tags == nil {
		in.Tags = []string{}
	}
	seen := map[string]bool{}
	for i, t := range in.Tags {
		t = strings.TrimSpace(t)
		if t == "" || utf8.RuneCountInString(t) > 32 || seen[strings.ToLower(t)] {
			return ErrValidation
		}
		seen[strings.ToLower(t)] = true
		in.Tags[i] = t
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var owner string
	err = tx.QueryRow(ctx, `SELECT owner_id FROM stories WHERE id=$1 AND is_published FOR SHARE`, story).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner == user {
		return ErrForbidden
	}
	var id uuid.UUID
	if revision == 0 {
		err = tx.QueryRow(ctx, `INSERT INTO story_reviews(id,story_id,reviewer_id,headline,body,tags,spoiler,progress)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(story_id,reviewer_id) DO NOTHING RETURNING id`, uuid.New(), story, user, in.Headline, in.Body, in.Tags, in.Spoiler, in.Progress).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `UPDATE story_reviews SET headline=$3,body=$4,tags=$5,spoiler=$6,progress=$7,revision=revision+1
 WHERE story_id=$1 AND reviewer_id=$2 AND revision=$8 RETURNING id`, story, user, in.Headline, in.Body, in.Tags, in.Spoiler, in.Progress, revision).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if in.Share != nil && *in.Share {
		var allowed bool
		err = tx.QueryRow(ctx, "SELECT "+guestbookCanPostSQL("$1::text", "$2::text"), owner, user).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrForbidden
		}
		result, err := tx.Exec(ctx, `INSERT INTO guestbook_entries(id,owner_id,author_id,content,kind,story_id,review_id)
 VALUES($1,$2,$3,'Shared a review','review',$4,$5) ON CONFLICT(review_id) DO NOTHING`, uuid.New(), owner, user, story, id)
		if err != nil {
			return err
		}
		if result.RowsAffected() > 0 {
			if err = s.consumeGuestbookQuota(ctx, tx, user, "entry_count", 10); err != nil {
				return err
			}
		}
	} else if in.Share != nil {
		if _, err = tx.Exec(ctx, "DELETE FROM guestbook_entries WHERE review_id=$1", id); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) ReplyToReview(ctx context.Context, id, user, body string) error {
	body = strings.TrimSpace(body)
	if body == "" || utf8.RuneCountInString(body) > 1500 {
		return ErrValidation
	}
	result, err := s.db.Exec(ctx, `INSERT INTO review_replies(id,review_id,author_id,body)
 SELECT $1,r.id,$3,$4 FROM story_reviews r JOIN stories s ON s.id=r.story_id
 WHERE r.id=$2 AND s.is_published`, uuid.New(), id, user, body)
	if err == nil && result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) DeleteReviewContent(ctx context.Context, id, reply, actor string, rev int64, admin bool) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	action, target := "review.delete", id
	if reply != "" {
		action, target = "review-reply.delete", reply
		result, err := tx.Exec(ctx, `DELETE FROM review_replies WHERE id=$1 AND review_id=$2 AND (author_id=$3 OR $4)`, reply, id, actor, admin)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return ErrForbidden
		}
	} else {
		var current int64
		err = tx.QueryRow(ctx, `SELECT revision FROM story_reviews WHERE id=$1 AND (reviewer_id=$2 OR $3) FOR UPDATE`, id, actor, admin).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		}
		if err != nil {
			return err
		}
		if current != rev {
			return ErrConflict
		}
		if _, err = tx.Exec(ctx, "DELETE FROM story_reviews WHERE id=$1", id); err != nil {
			return err
		}
	}
	if admin {
		if err = writeAdminAudit(ctx, tx, actor, action, target, map[string]any{"reviewId": id}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
