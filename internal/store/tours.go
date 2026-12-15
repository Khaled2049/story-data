package store

import (
	"context"
	"errors"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// MaxToursPerUser bounds rows per member. Tour ids are a pattern rather than
// an enum so a new tour needs no migration; this keeps them finite anyway.
const MaxToursPerUser = 20

var tourIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

var tourStatuses = map[string]bool{"in_progress": true, "completed": true, "dismissed": true}

type TourProgress struct {
	TourID    string    `json:"tourId"`
	Status    string    `json:"status"`
	StepID    *string   `json:"stepId"`
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type TourProgressInput struct {
	Status  string  `json:"status"`
	StepID  *string `json:"stepId"`
	Version int     `json:"version"`
}

func ValidTourID(id string) bool { return tourIDPattern.MatchString(id) }

func (s *Store) ListTours(ctx context.Context, uid string) ([]TourProgress, error) {
	rows, err := s.db.Query(ctx, `SELECT tour_id, status, step_id, version, updated_at
        FROM user_tours WHERE user_id=$1 ORDER BY tour_id`, uid)
	if err != nil {
		return nil, err
	}
	out := []TourProgress{}
	for rows.Next() {
		var t TourProgress
		if err := rows.Scan(&t.TourID, &t.Status, &t.StepID, &t.Version, &t.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PutTour records a member's progress through one tour. Last write wins: this
// is a bookmark, not content, so there is no revision check.
func (s *Store) PutTour(ctx context.Context, uid, tourID string, in TourProgressInput) (TourProgress, error) {
	if !ValidTourID(tourID) || !tourStatuses[in.Status] || in.Version < 1 || in.Version > 1000 {
		return TourProgress{}, ErrValidation
	}
	if in.StepID != nil {
		if n := utf8.RuneCountInString(*in.StepID); n < 1 || n > 64 {
			return TourProgress{}, ErrValidation
		}
	}
	var out TourProgress
	// The cap counts the member's other tours, so updating an existing row is
	// never refused.
	err := s.db.QueryRow(ctx, `INSERT INTO user_tours (user_id, tour_id, status, step_id, version)
        SELECT $1, $2, $3, $4, $5
        WHERE (SELECT count(*) FROM user_tours WHERE user_id=$1 AND tour_id<>$2) < $6
        ON CONFLICT (user_id, tour_id) DO UPDATE SET
            status=EXCLUDED.status, step_id=EXCLUDED.step_id,
            version=EXCLUDED.version, updated_at=now()
        RETURNING tour_id, status, step_id, version, updated_at`,
		uid, tourID, in.Status, in.StepID, in.Version, MaxToursPerUser,
	).Scan(&out.TourID, &out.Status, &out.StepID, &out.Version, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TourProgress{}, sentinelErrf(ErrLimit, "at most %d tours per member", MaxToursPerUser)
	}
	return out, err
}

// DeleteTour forgets a member's progress, so the tour starts afresh. Deleting
// a tour with no record is not an error.
func (s *Store) DeleteTour(ctx context.Context, uid, tourID string) error {
	if !ValidTourID(tourID) {
		return ErrValidation
	}
	_, err := s.db.Exec(ctx, `DELETE FROM user_tours WHERE user_id=$1 AND tour_id=$2`, uid, tourID)
	return err
}
