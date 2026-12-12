package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const defaultPublicStoryPageSize = 24
const maxPublicStoryPageSize = 50

// PublicStory contains only data intentionally exposed to anonymous readers.
type PublicStory struct {
	ID             string    `json:"id"`
	AuthorID       string    `json:"authorId"`
	Title          string    `json:"title"`
	Description    string    `json:"description"`
	AuthorName     string    `json:"authorName"`
	Category       string    `json:"category"`
	TargetAudience string    `json:"targetAudience"`
	Language       string    `json:"language"`
	Copyright      string    `json:"copyright"`
	CoverImageURL  string    `json:"coverImageUrl"`
	ThumbnailURL   string    `json:"thumbnailUrl"`
	Tags           []string  `json:"tags"`
	ParagraphStyle string    `json:"paragraphStyle"`
	ChapterCount   int       `json:"chapterCount"`
	Views          int64     `json:"views"`
	LikeCount      int64     `json:"likeCount"`
	AverageRating  *float64  `json:"averageRating,omitempty"`
	RatingsCount   int       `json:"ratingsCount"`
	CreatedAt      time.Time `json:"createdAt"`
	// The last change a reader could see, not the author's last draft save.
	UpdatedAt time.Time `json:"updatedAt"`
	// NextChapterOn is omitted once the date has passed; see publicNextChapterOn.
	CompletionStatus      string     `json:"completionStatus"`
	NextChapterOn         string     `json:"nextChapterOn,omitempty"`
	ReaderNote            string     `json:"readerNote,omitempty"`
	ReaderNoteUpdatedAt   *time.Time `json:"readerNoteUpdatedAt,omitempty"`
	ParagraphCommentsOpen bool       `json:"paragraphCommentsOpen"`
}

type PublicChapter struct {
	ID        string    `json:"id"`
	StoryID   string    `json:"storyId"`
	Title     string    `json:"title"`
	Content   string    `json:"content,omitempty"`
	Position  float64   `json:"position"`
	WordCount int       `json:"wordCount"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// When the author released it. Drafts never reach this type.
	PublishedAt time.Time `json:"publishedAt"`
}

type PublicStoryAuthor struct {
	Bio           string `json:"bio,omitempty"`
	PhotoURL      string `json:"photoUrl,omitempty"`
	WalletAddress string `json:"walletAddress,omitempty"`
}

type PublicStoryDetail struct {
	Story    PublicStory       `json:"story"`
	Author   PublicStoryAuthor `json:"author"`
	Chapters []PublicChapter   `json:"chapters"`
}

type PublicStoryPage struct {
	Stories    []PublicStory `json:"stories"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

const publicStoryColumns = `s.id, s.owner_id, s.title, s.description, COALESCE(p.username, s.author_name),
  COALESCE(s.category,''), COALESCE(s.target_audience,''), COALESCE(s.language,''),
  COALESCE(s.copyright,''), COALESCE(s.cover_image_url,''), COALESCE(s.thumbnail_url,''),
  s.views, s.created_at, s.public_updated_at,
  (SELECT count(*) FROM story_likes sl WHERE sl.story_id=s.id),
  (SELECT round(avg(sr.rating)::numeric, 1) FROM story_ratings sr WHERE sr.story_id=s.id),
  (SELECT count(*) FROM story_ratings sr WHERE sr.story_id=s.id),
  COALESCE((SELECT array_agg(st.tag ORDER BY st.tag) FROM story_tags st WHERE st.story_id=s.id), '{}'),
  (SELECT count(*) FROM chapters c WHERE c.story_id=s.id AND c.published_at IS NOT NULL),
  s.paragraph_style,
  s.completion_status, ` + publicNextChapterOn + `, s.reader_note, s.reader_note_updated_at, s.paragraph_comments_open`

const publicStoryFrom = `
FROM stories s
LEFT JOIN public_profiles p ON p.user_id=s.owner_id
`

const publicStorySelect = `SELECT ` + publicStoryColumns + publicStoryFrom

const publicStoryDetailSelect = `SELECT ` + publicStoryColumns + `,
  COALESCE(p.bio,''), COALESCE(p.photo_url,''), COALESCE(p.wallet_address,'')` + publicStoryFrom

type publicStoryCursor struct {
	UpdatedAt time.Time `json:"updatedAt"`
	ID        string    `json:"id"`
}

// PublicStoryFilter narrows the discovery listing. Every field is optional.
type PublicStoryFilter struct {
	Category string
	Search   string
	Tag      string
	AuthorID string
	// Status is a completion status; anything else must be rejected by the caller.
	Status string
}

// TagSlug is the URL form of a tag: lower-cased with spaces as hyphens. It must
// match the expression story_tags_slug_idx is built on (migration 000028).
func TagSlug(tag string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tag)), " ", "-")
}

func (s *Store) ListPublicStories(ctx context.Context, f PublicStoryFilter, cursor string, pageSize int) (PublicStoryPage, error) {
	category, search := f.Category, f.Search
	if pageSize <= 0 {
		pageSize = defaultPublicStoryPageSize
	}
	if pageSize > maxPublicStoryPageSize {
		pageSize = maxPublicStoryPageSize
	}
	var after *publicStoryCursor
	if cursor != "" {
		parsed, err := decodePublicStoryCursor(cursor)
		if err != nil {
			return PublicStoryPage{}, ErrValidation
		}
		after = &parsed
	}

	args := []any{}
	where := "WHERE s.is_published"
	if category = strings.TrimSpace(category); category != "" {
		args = append(args, category)
		where += fmt.Sprintf(" AND s.category=$%d", len(args))
	}
	// Matched against the same concatenation the trigram index is built on
	// (migration 000018) so the index can actually serve it. A term shorter
	// than a trigram falls back to a scan, which is why the caller keeps a
	// minimum length rather than searching on every keystroke.
	if search = strings.TrimSpace(search); search != "" {
		args = append(args, likeContains(search))
		where += fmt.Sprintf(" AND (s.title || ' ' || s.author_name) ILIKE $%d ESCAPE '\\'", len(args))
	}
	if tag := TagSlug(f.Tag); tag != "" {
		args = append(args, tag)
		where += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM story_tags ft WHERE ft.story_id=s.id AND replace(lower(ft.tag), ' ', '-')=$%d)", len(args))
	}
	if author := strings.TrimSpace(f.AuthorID); author != "" {
		args = append(args, author)
		where += fmt.Sprintf(" AND s.owner_id=$%d", len(args))
	}
	if f.Status != "" {
		if !ValidCompletionStatus(f.Status) {
			return PublicStoryPage{}, ErrValidation
		}
		args = append(args, f.Status)
		where += fmt.Sprintf(" AND s.completion_status=$%d", len(args))
	}
	if after != nil {
		args = append(args, after.UpdatedAt, mustUUID(after.ID))
		where += fmt.Sprintf(" AND (s.public_updated_at, s.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, pageSize+1)
	query := publicStorySelect + where + `
ORDER BY s.public_updated_at DESC, s.id DESC
LIMIT $` + fmt.Sprint(len(args))
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return PublicStoryPage{}, err
	}
	defer rows.Close()
	stories := []PublicStory{}
	for rows.Next() {
		story, err := scanPublicStory(rows)
		if err != nil {
			return PublicStoryPage{}, err
		}
		stories = append(stories, story)
	}
	if err := rows.Err(); err != nil {
		return PublicStoryPage{}, err
	}
	page := PublicStoryPage{Stories: stories}
	if len(stories) > pageSize {
		stories = stories[:pageSize]
		page.Stories = stories
		page.NextCursor, _ = encodePublicStoryCursor(stories[len(stories)-1])
	}
	return page, nil
}

const publicSitemapPageSize = 1000

// PublicSitemapEntry is the least a sitemap needs to build a story URL.
type PublicSitemapEntry struct {
	ID        string    `json:"id"`
	AuthorID  string    `json:"authorId"`
	Title     string    `json:"title"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type PublicSitemapPage struct {
	Stories    []PublicSitemapEntry `json:"stories"`
	NextCursor string               `json:"nextCursor,omitempty"`
}

// ListPublicSitemap pages every published story in the same order, and with
// the same cursor, as the discovery listing, but without the per-row counters
// that make that listing too expensive to walk end to end.
func (s *Store) ListPublicSitemap(ctx context.Context, cursor string, pageSize int) (PublicSitemapPage, error) {
	if pageSize <= 0 || pageSize > publicSitemapPageSize {
		pageSize = publicSitemapPageSize
	}
	args := []any{}
	where := "WHERE is_published"
	if cursor != "" {
		after, err := decodePublicStoryCursor(cursor)
		if err != nil {
			return PublicSitemapPage{}, ErrValidation
		}
		args = append(args, after.UpdatedAt, mustUUID(after.ID))
		where += " AND (public_updated_at, id) < ($1, $2)"
	}
	args = append(args, pageSize+1)
	rows, err := s.db.Query(ctx, `SELECT id, owner_id, title, public_updated_at FROM stories `+where+`
ORDER BY public_updated_at DESC, id DESC
LIMIT $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return PublicSitemapPage{}, err
	}
	defer rows.Close()
	entries := []PublicSitemapEntry{}
	for rows.Next() {
		var x PublicSitemapEntry
		var id uuid.UUID
		if err := rows.Scan(&id, &x.AuthorID, &x.Title, &x.UpdatedAt); err != nil {
			return PublicSitemapPage{}, err
		}
		x.ID = id.String()
		entries = append(entries, x)
	}
	if err := rows.Err(); err != nil {
		return PublicSitemapPage{}, err
	}
	page := PublicSitemapPage{Stories: entries}
	if len(entries) > pageSize {
		page.Stories = entries[:pageSize]
		last := page.Stories[pageSize-1]
		page.NextCursor, _ = encodeStoryListCursor(last.UpdatedAt, last.ID)
	}
	return page, nil
}

func (s *Store) GetPublicStory(ctx context.Context, storyID string) (PublicStoryDetail, error) {
	story, author, err := s.publicStory(ctx, storyID)
	if err != nil {
		return PublicStoryDetail{}, err
	}
	chapters, err := s.publicChapters(ctx, storyID, false)
	if err != nil {
		return PublicStoryDetail{}, err
	}
	return PublicStoryDetail{Story: story, Author: author, Chapters: chapters}, nil
}

func (s *Store) GetPublicChapter(ctx context.Context, storyID, chapterID string) (PublicChapter, error) {
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return PublicChapter{}, err
	}
	row := s.db.QueryRow(ctx, `SELECT id, story_id, title, content, position, word_count, created_at, updated_at, published_at FROM chapters WHERE story_id=$1 AND id=$2 AND published_at IS NOT NULL`, storyID, chapterID)
	chapter, err := scanPublicChapter(row, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return PublicChapter{}, ErrNotFound
	}
	return chapter, err
}

func (s *Store) publicStoryExists(ctx context.Context, storyID string) error {
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM stories WHERE id=$1 AND is_published)`, storyID).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return nil
}

// IncrementPublicStoryViews counts one reader once a day. viewerKey identifies
// the reader — a uid when signed in, a salted hash of their address otherwise
// — and the insert is what decides whether the counter moves: repeats collide
// on the primary key and are no-ops. Views drive discovery ranking, and this
// endpoint takes no credential, so an uncounted duplicate is the entire point
// rather than an optimization.
//
// A story that exists but has already been counted for this reader still
// returns nil: the caller asked for their view to be recorded, and it is.
func (s *Store) IncrementPublicStoryViews(ctx context.Context, storyID, viewerKey string) error {
	if viewerKey == "" {
		return ErrValidation
	}
	if err := s.publicStoryExists(ctx, storyID); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	hit, err := tx.Exec(ctx, `INSERT INTO public_story_view_hits(story_id,viewer_key,day)
VALUES($1,$2,current_date) ON CONFLICT DO NOTHING`, storyID, viewerKey)
	if err != nil {
		return err
	}
	if hit.RowsAffected() == 0 {
		return nil
	}
	if _, err = tx.Exec(ctx, `UPDATE stories SET views=views+1 WHERE id=$1 AND is_published`, storyID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) publicStory(ctx context.Context, storyID string) (PublicStory, PublicStoryAuthor, error) {
	var author PublicStoryAuthor
	row := s.db.QueryRow(ctx, publicStoryDetailSelect+`WHERE s.id=$1 AND s.is_published`, storyID)
	story, err := scanPublicStory(row, &author.Bio, &author.PhotoURL, &author.WalletAddress)
	if errors.Is(err, pgx.ErrNoRows) {
		return PublicStory{}, PublicStoryAuthor{}, ErrNotFound
	}
	return story, author, err
}

func (s *Store) publicChapters(ctx context.Context, storyID string, content bool) ([]PublicChapter, error) {
	selectContent := "''"
	if content {
		selectContent = "content"
	}
	rows, err := s.db.Query(ctx, `SELECT id, story_id, title, `+selectContent+`, position, word_count, created_at, updated_at, published_at FROM chapters WHERE story_id=$1 AND published_at IS NOT NULL ORDER BY position`, storyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	chapters := []PublicChapter{}
	for rows.Next() {
		chapter, err := scanPublicChapter(rows, content)
		if err != nil {
			return nil, err
		}
		chapters = append(chapters, chapter)
	}
	return chapters, rows.Err()
}

func scanPublicStory(row pgx.Row, extra ...any) (PublicStory, error) {
	var x PublicStory
	var id uuid.UUID
	dest := []any{&id, &x.AuthorID, &x.Title, &x.Description, &x.AuthorName, &x.Category, &x.TargetAudience, &x.Language, &x.Copyright, &x.CoverImageURL, &x.ThumbnailURL, &x.Views, &x.CreatedAt, &x.UpdatedAt, &x.LikeCount, &x.AverageRating, &x.RatingsCount, &x.Tags, &x.ChapterCount, &x.ParagraphStyle, &x.CompletionStatus, &x.NextChapterOn, &x.ReaderNote, &x.ReaderNoteUpdatedAt, &x.ParagraphCommentsOpen}
	err := row.Scan(append(dest, extra...)...)
	x.ID = id.String()
	return x, err
}

func scanPublicChapter(row pgx.Row, includeContent bool) (PublicChapter, error) {
	var x PublicChapter
	var id, storyID uuid.UUID
	err := row.Scan(&id, &storyID, &x.Title, &x.Content, &x.Position, &x.WordCount, &x.CreatedAt, &x.UpdatedAt, &x.PublishedAt)
	x.ID, x.StoryID = id.String(), storyID.String()
	if !includeContent {
		x.Content = ""
	}
	return x, err
}

func encodePublicStoryCursor(story PublicStory) (string, error) {
	return encodeStoryListCursor(story.UpdatedAt, story.ID)
}

func encodeStoryListCursor(updatedAt time.Time, id string) (string, error) {
	bytes, err := json.Marshal(publicStoryCursor{UpdatedAt: updatedAt, ID: id})
	return base64.RawURLEncoding.EncodeToString(bytes), err
}

func decodePublicStoryCursor(value string) (publicStoryCursor, error) {
	bytes, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return publicStoryCursor{}, err
	}
	var cursor publicStoryCursor
	if err := json.Unmarshal(bytes, &cursor); err != nil || cursor.UpdatedAt.IsZero() {
		return publicStoryCursor{}, ErrValidation
	}
	if _, err := uuid.Parse(cursor.ID); err != nil {
		return publicStoryCursor{}, err
	}
	return cursor, nil
}
