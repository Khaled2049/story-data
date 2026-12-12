package store

import (
	"context"
	"github.com/jackc/pgx/v5"
)

type FollowedStory struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Author   string `json:"author"`
	Chapters int    `json:"chapters"`
}

func (s *Store) FollowedStories(ctx context.Context, user string) ([]FollowedStory, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id::text,s.title,COALESCE(p.username,s.author_name),
 (SELECT count(*) FROM chapters c WHERE c.story_id=s.id AND c.published_at IS NOT NULL)
 `+publicStoryFrom+` JOIN story_follows f ON f.story_id=s.id
 WHERE f.user_id=$1 AND s.is_published ORDER BY s.public_updated_at DESC,s.id`, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[FollowedStory])
}

func (s *Store) SetStoryFollow(ctx context.Context, user, id string, follow bool) error {
	if !follow {
		_, err := s.db.Exec(ctx, `DELETE FROM story_follows WHERE user_id=$1 AND story_id=$2`, user, id)
		return err
	}
	result, err := s.db.Exec(ctx, `INSERT INTO story_follows(user_id,story_id)
 SELECT $1,id FROM stories WHERE id=$2 AND is_published AND owner_id<>$1
 ON CONFLICT(user_id,story_id) DO UPDATE SET user_id=excluded.user_id`, user, id)
	if err == nil && result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
