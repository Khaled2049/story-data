package store

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type GuestbookSettings struct {
	Welcome      string          `json:"welcome"`
	Feedback     []string        `json:"feedback"`
	Introduction string          `json:"introduction"`
	Story        *GuestbookStory `json:"story,omitempty"`
	PinnedID     *uuid.UUID      `json:"pinnedId,omitempty"`
}

func (s *Store) GuestbookSettings(ctx context.Context, owner string) (GuestbookSettings, error) {
	x := GuestbookSettings{Feedback: []string{}}
	err := s.db.QueryRow(ctx, `SELECT g.welcome,g.feedback,g.pinned_id,
 CASE WHEN s.id IS NULL THEN '' ELSE g.introduction END,
 CASE WHEN s.id IS NOT NULL THEN `+guestbookBookJSON+` END
 FROM guestbook_settings g LEFT JOIN stories s ON s.id=g.story_id AND s.is_published AND s.owner_id=g.owner_id
 LEFT JOIN public_profiles p ON p.user_id=s.owner_id WHERE g.owner_id=$1`, owner).Scan(&x.Welcome, &x.Feedback, &x.PinnedID, &x.Introduction, &x.Story)
	if errors.Is(err, pgx.ErrNoRows) {
		return GuestbookSettings{Feedback: []string{}}, nil
	}
	return x, err
}

func (s *Store) SaveGuestbookSettings(ctx context.Context, owner, welcome, intro string, feedback []string, story *uuid.UUID) error {
	welcome = strings.TrimSpace(welcome)
	intro = strings.TrimSpace(intro)
	if utf8.RuneCountInString(welcome) > 400 || utf8.RuneCountInString(intro) > 240 || (story == nil && intro != "") {
		return ErrValidation
	}
	allowed := map[string]bool{"critique": true, "beta": true, "questions": true, "encouragement": true, "sharing": true}
	for _, f := range feedback {
		if !allowed[f] {
			return ErrValidation
		}
		delete(allowed, f)
	}
	if feedback == nil {
		feedback = []string{}
	}
	result, err := s.db.Exec(ctx, `INSERT INTO guestbook_settings(owner_id,welcome,feedback,introduction,story_id)
 SELECT $1,$2,$3,$4,$5::uuid WHERE $5 IS NULL OR EXISTS(SELECT 1 FROM stories WHERE id=$5 AND owner_id=$1 AND is_published)
 ON CONFLICT(owner_id) DO UPDATE SET welcome=excluded.welcome,feedback=excluded.feedback,introduction=excluded.introduction,story_id=excluded.story_id`, owner, welcome, feedback, intro, story)
	if err == nil && result.RowsAffected() == 0 {
		return ErrValidation
	}
	return err
}

func (s *Store) SetGuestbookPin(ctx context.Context, owner, entry string, pin bool) error {
	if !pin {
		_, err := s.db.Exec(ctx, `UPDATE guestbook_settings SET pinned_id=NULL WHERE owner_id=$1 AND pinned_id=$2`, owner, entry)
		return err
	}
	result, err := s.db.Exec(ctx, `INSERT INTO guestbook_settings(owner_id,pinned_id)
 SELECT owner_id,id FROM guestbook_entries WHERE owner_id=$1 AND id=$2
 ON CONFLICT(owner_id) DO UPDATE SET pinned_id=excluded.pinned_id`, owner, entry)
	if err == nil && result.RowsAffected() == 0 {
		return ErrForbidden
	}
	return err
}
