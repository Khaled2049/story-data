package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type DiscoveryInput struct {
	Community bool        `json:"community"`
	ChapterID *uuid.UUID  `json:"chapterId"`
	Quote     string      `json:"quote"`
	ClubID    *uuid.UUID  `json:"clubId"`
	Books     []uuid.UUID `json:"books"`
	Signature string      `json:"signature"`
	Stamp     string      `json:"stamp"`
}

func validGuestbookKind(kind string) bool {
	switch kind {
	case "note", "appreciation", "question", "review", "recommendation", "writing", "reading", "milestone", "feedback", "excerpt", "behind", "club", "list":
		return true
	}
	return false
}

// A list is an explicit selection of public books. Never populate it from a
// reader's private saves. A quote is tied to the released revision we checked.
func (d *DiscoveryInput) validate(ctx context.Context, tx pgx.Tx, kind string, self bool, story *uuid.UUID) (int64, error) {
	d.Signature = strings.TrimSpace(d.Signature)
	d.Quote = strings.Join(strings.Fields(d.Quote), " ")
	if !validText(d.Signature, 80) || !validText(d.Quote, 240) {
		return 0, ErrValidation
	}
	switch d.Stamp {
	case "", "quill", "moon", "leaf":
	default:
		return 0, ErrValidation
	}
	if !self && (d.Community || (kind != "note" && kind != "question" && kind != "appreciation" && kind != "recommendation")) {
		return 0, ErrValidation
	}
	if kind == "recommendation" && story == nil || (kind == "club") != (d.ClubID != nil) || (kind == "list") != (len(d.Books) > 0) || d.Quote != "" && d.ChapterID == nil {
		return 0, ErrValidation
	}
	if kind == "list" {
		if story != nil || len(d.Books) < 2 || len(d.Books) > 5 {
			return 0, ErrValidation
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM stories WHERE is_published AND id=ANY($1::uuid[])`, d.Books).Scan(&count); err != nil {
			return 0, err
		}
		if count != len(d.Books) {
			return 0, ErrValidation
		}
	} else {
		d.Books = nil
	}
	if kind == "club" {
		if story != nil {
			return 0, ErrValidation
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM book_clubs WHERE id=$1)", d.ClubID).Scan(&exists); err != nil {
			return 0, err
		}
		if !exists {
			return 0, ErrValidation
		}
	}
	if d.ChapterID == nil {
		return 0, nil
	}
	var rev int64
	var content string
	err := tx.QueryRow(ctx, `SELECT revision,CASE WHEN $3 THEN content ELSE '' END FROM chapters WHERE id=$1 AND story_id=$2 AND published_at IS NOT NULL`, d.ChapterID, story, d.Quote != "").Scan(&rev, &content)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrValidation
	}
	if err != nil {
		return 0, err
	}
	if d.Quote != "" && !strings.Contains(passageText(content), d.Quote) {
		return 0, ErrValidation
	}
	return rev, nil
}

// Resolve references at read time. No draft metadata, member details, or
// identities behind reactions are returned.
func discoveryColumns(viewer string) string {
	return `jsonb_strip_nulls(jsonb_build_object(
 'community',e.community,'signature',NULLIF(e.signature,''),'stamp',NULLIF(e.stamp,''),
 'club',(SELECT jsonb_build_object('id',b.id,'name',b.name) FROM book_clubs b WHERE b.id=e.club_id),
 'books',(SELECT jsonb_agg(` + guestbookBookJSON + ` ORDER BY array_position(e.list_books,s.id)) ` + publicStoryFrom + ` WHERE s.id=ANY(e.list_books) AND s.is_published),
 'chapter',(SELECT jsonb_build_object('id',c.id,'title',c.title,'quote',CASE WHEN c.revision=e.quote_revision THEN NULLIF(e.quotation,'') END)
 FROM chapters c JOIN stories s ON s.id=c.story_id WHERE c.id=e.chapter_id AND s.id=e.story_id AND s.is_published AND c.published_at IS NOT NULL),
 'reactions',(SELECT jsonb_object_agg(t.reaction,t.n) FROM (SELECT reaction,count(*) n FROM guestbook_reactions WHERE entry_id=e.id GROUP BY reaction) t),
 'myReaction',(SELECT reaction FROM guestbook_reactions WHERE entry_id=e.id AND user_id=` + viewer + `)))`
}

const discoveryAllowed = ` AND NOT EXISTS(SELECT 1 FROM guestbook_blocks b WHERE
 (b.owner_id=$1 AND b.user_id IN (e.author_id,e.owner_id)) OR (b.user_id=$1 AND b.owner_id IN (e.author_id,e.owner_id)))`

func (s *Store) SetReaction(ctx context.Context, user, owner, id, reaction string) error {
	if reaction == "" {
		_, err := s.db.Exec(ctx, `DELETE FROM guestbook_reactions v USING guestbook_entries e WHERE e.id=v.entry_id AND e.owner_id=$1 AND e.id=$2 AND v.user_id=$3`, owner, id, user)
		return err
	}
	if reaction != "inspiring" && reaction != "beautiful" && reaction != "encourage" {
		return ErrValidation
	}
	result, err := s.db.Exec(ctx, `INSERT INTO guestbook_reactions(user_id,entry_id,reaction)
 SELECT $1,e.id,$4 FROM guestbook_entries e WHERE e.id=$2 AND e.owner_id=$3 AND e.author_id<>$1 AND e.review_id IS NULL`+discoveryAllowed+`
 ON CONFLICT(entry_id,user_id) DO UPDATE SET reaction=excluded.reaction`, user, id, owner, reaction)
	if err == nil && result.RowsAffected() == 0 {
		return ErrForbidden
	}
	return err
}

func (s *Store) WithdrawCommunity(ctx context.Context, user, owner, id string) error {
	result, err := s.db.Exec(ctx, "UPDATE guestbook_entries SET community=false WHERE id=$1 AND author_id=$2 AND owner_id=$3", id, user, owner)
	if err == nil && result.RowsAffected() == 0 {
		return ErrForbidden
	}
	return err
}

func (s *Store) SavedStories(ctx context.Context, user string) ([]GuestbookStory, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id::text,s.title,COALESCE(p.username,s.author_name),COALESCE(NULLIF(s.thumbnail_url,''),s.cover_image_url,'')`+publicStoryFrom+` JOIN saved_stories v ON v.story_id=s.id WHERE v.user_id=$1 AND s.is_published ORDER BY v.saved_at DESC`, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GuestbookStory])
}

func (s *Store) SaveForLater(ctx context.Context, user, id string, save bool) error {
	if !save {
		_, err := s.db.Exec(ctx, "DELETE FROM saved_stories WHERE user_id=$1 AND story_id=$2", user, id)
		return err
	}
	result, err := s.db.Exec(ctx, `INSERT INTO saved_stories(user_id,story_id) SELECT $1,id FROM stories WHERE id=$2 AND is_published
 ON CONFLICT(user_id,story_id) DO UPDATE SET user_id=excluded.user_id`, user, id)
	if err == nil && result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
