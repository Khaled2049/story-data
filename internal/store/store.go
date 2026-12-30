package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("not found")
var ErrForbidden = errors.New("forbidden")
var ErrConflict = errors.New("revision conflict")
var ErrUsernameTaken = errors.New("username already taken")

var ErrLimit = errors.New("limit exceeded")
var ErrRateLimit = errors.New("rate limit exceeded")
var ErrValidation = errors.New("invalid input")

type sentinelError struct {
	sentinel error
	msg      string
}

func (e sentinelError) Error() string { return e.msg }

func (e sentinelError) Is(target error) bool { return target == e.sentinel }

func sentinelErrf(sentinel error, format string, a ...any) error {
	return sentinelError{sentinel: sentinel, msg: fmt.Sprintf(format, a...)}
}

func limitErrf(format string, a ...any) error {
	return sentinelErrf(ErrLimit, format, a...)
}

func conflictErrf(format string, a ...any) error {
	return sentinelErrf(ErrConflict, format, a...)
}

const chapterLimit = 50
const wordLimit = 5000

// KEEP IN SYNC with firestore.rules MAX_STORIES_PER_USER and
// mcp_server/writes.py MAX_STORIES_PER_USER in taleTribe-agents. The rules
// enforced this against a denormalized counter for Firestore-backed stories;
// stories created here bypass the rules entirely, so the ceiling has to be
// re-declared rather than inherited.
const storyLimit = 100

type Story struct {
	ID             string    `json:"id"`
	OwnerID        string    `json:"ownerId"`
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
	Published      bool      `json:"published"`
	Revision       int64     `json:"revision"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	// Set through PutReaderUpdate only; a story PATCH never touches them.
	CompletionStatus    string     `json:"completionStatus"`
	NextChapterOn       string     `json:"nextChapterOn,omitempty"`
	ReaderNote          string     `json:"readerNote"`
	ReaderNoteUpdatedAt *time.Time `json:"readerNoteUpdatedAt,omitempty"`
	// Closed stops new paragraph comments; existing ones stay readable.
	ParagraphCommentsOpen bool `json:"paragraphCommentsOpen"`
}

// StoryListItem is a story plus the aggregates the owner's shelf renders.
// The counts are derived per request rather than stored on `stories`, so they
// are only populated by ListStories — a bare Story from Get/Create/Update
// deliberately carries no stats rather than zeros that look like real ones.
type StoryListItem struct {
	Story
	ChapterCount  int      `json:"chapterCount"`
	WordCount     int      `json:"wordCount"`
	Views         int64    `json:"views"`
	LikeCount     int64    `json:"likeCount"`
	AverageRating *float64 `json:"averageRating,omitempty"`
	RatingsCount  int      `json:"ratingsCount"`
}

type StoryListPage struct {
	Stories    []StoryShelfItem `json:"stories"`
	Summary    StoryListSummary `json:"summary"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

// StoryShelfItem contains fields used before opening a shelf action. Editing
// reads the full story by id, including tags, revision, and optional metadata.
type StoryShelfItem struct {
	ID               string    `json:"id"`
	OwnerID          string    `json:"ownerId"`
	Title            string    `json:"title"`
	Description      string    `json:"description"`
	AuthorName       string    `json:"authorName"`
	Published        bool      `json:"published"`
	CompletionStatus string    `json:"completionStatus"`
	Category         string    `json:"category"`
	CoverImageURL    string    `json:"coverImageUrl"`
	ThumbnailURL     string    `json:"thumbnailUrl"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	ChapterCount     int       `json:"chapterCount"`
	WordCount        int       `json:"wordCount"`
	Views            int64     `json:"views"`
	LikeCount        int64     `json:"likeCount"`
	AverageRating    *float64  `json:"averageRating,omitempty"`
	RatingsCount     int       `json:"ratingsCount"`
}

type StoryListSummary struct {
	TotalStories   int   `json:"totalStories"`
	PublishedCount int   `json:"publishedCount"`
	TotalViews     int64 `json:"totalViews"`
}

type Chapter struct {
	ID        string    `json:"id"`
	StoryID   string    `json:"storyId"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	Position  float64   `json:"position"`
	WordCount int       `json:"wordCount"`
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Nil while the chapter is a draft only its author can read.
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
	Summary     string     `json:"summary,omitempty"`
}
type ChapterSummaryInput struct {
	Summary string `json:"summary"`
}
type StoryInput struct {
	Title          string   `json:"title"`
	Description    string   `json:"description"`
	AuthorName     string   `json:"authorName"`
	Category       string   `json:"category"`
	TargetAudience string   `json:"targetAudience"`
	Language       string   `json:"language"`
	Copyright      string   `json:"copyright"`
	CoverImageURL  string   `json:"coverImageUrl"`
	ThumbnailURL   string   `json:"thumbnailUrl"`
	Tags           []string `json:"tags"`
	// Empty means "unspecified": a create takes the default and an update keeps
	// the stored value, so a client that predates the field cannot reset it.
	ParagraphStyle string `json:"paragraphStyle"`
	Published      bool   `json:"published"`
	// Nil keeps the stored value, for the same reason as ParagraphStyle.
	ParagraphCommentsOpen *bool `json:"paragraphCommentsOpen,omitempty"`
}
type ChapterInput struct {
	Title    string  `json:"title"`
	Content  string  `json:"content"`
	Position float64 `json:"position"`
}
type Context struct {
	Story    Story
	Chapters []Chapter
}

// DefaultVoterMinProfileAge is how long a public profile must have existed
// before its owner may cast a competition ballot. Long enough that a slate of
// accounts registered for one competition cannot vote in it, short enough that
// a real reader who joins a platform to follow a contest is not shut out.
const DefaultVoterMinProfileAge = 24 * time.Hour

type Store struct {
	db *pgxpool.Pool
	// VoterMinProfileAge gates competition ballots on account standing. Set it
	// to 0 for local development and tests, where every account is minutes old.
	VoterMinProfileAge time.Duration
}

func New(db *pgxpool.Pool) *Store {
	return &Store{db: db, VoterMinProfileAge: DefaultVoterMinProfileAge}
}

func (s *Store) CreateStory(ctx context.Context, owner string, in StoryInput) (Story, error) {
	if !validStoryInput(in) {
		return Story{}, ErrValidation
	}
	if err := s.RequireWriterAgreement(ctx, owner); err != nil {
		return Story{}, err
	}
	id := uuid.New()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Story{}, err
	}
	defer tx.Rollback(ctx)
	// There is no owner row to lock when a user has no stories yet, so serialize
	// the count-and-insert section with a transaction-scoped advisory lock. The
	// key is namespaced to this invariant; unrelated users still create in
	// parallel, while concurrent creates for one owner cannot both observe 99.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "story-limit:"+owner); err != nil {
		return Story{}, err
	}
	var owned int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM stories WHERE owner_id=$1`, owner).Scan(&owned); err != nil {
		return Story{}, err
	}
	if owned >= storyLimit {
		return Story{}, limitErrf("you have reached the limit of %d stories", storyLimit)
	}
	row := tx.QueryRow(ctx, `INSERT INTO stories (id, owner_id, title, description, author_name, is_published, category, target_audience, language, copyright, cover_image_url, thumbnail_url, paragraph_style)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,COALESCE(NULLIF($13,''),'spaced')) RETURNING id, owner_id, title, description, author_name, is_published, COALESCE(category,''), COALESCE(target_audience,''), COALESCE(language,''), COALESCE(copyright,''), COALESCE(cover_image_url,''), COALESCE(thumbnail_url,''), paragraph_style, revision, created_at, updated_at`+readerUpdateColumns, id, owner, in.Title, in.Description, in.AuthorName, in.Published, emptyToNull(in.Category), emptyToNull(in.TargetAudience), emptyToNull(in.Language), emptyToNull(in.Copyright), emptyToNull(in.CoverImageURL), emptyToNull(in.ThumbnailURL), in.ParagraphStyle)
	story, err := scanStory(row)
	if err != nil {
		return Story{}, err
	}
	if err := replaceTags(ctx, tx, id, in.Tags); err != nil {
		return Story{}, err
	}
	story.Tags = in.Tags
	chapterID := uuid.New()
	if _, err = tx.Exec(ctx, `INSERT INTO chapters (id, story_id, title, content, position, word_count) VALUES ($1,$2,'Chapter 1','',0,0)`, chapterID, id); err != nil {
		return Story{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Story{}, err
	}
	return story, nil
}

func (s *Store) ListStories(ctx context.Context, owner string) ([]StoryListItem, error) {
	return s.listStories(ctx, owner, "", 0, true)
}

// ListStoriesPage bounds the owner's shelf response. A stable (updated_at,id)
// cursor keeps stories with identical timestamps from being skipped.
func (s *Store) ListStoriesPage(ctx context.Context, owner, cursor string, pageSize int) (StoryListPage, error) {
	if pageSize <= 0 {
		pageSize = 24
	}
	if pageSize > 50 {
		pageSize = 50
	}
	stories, err := s.listStories(ctx, owner, cursor, pageSize+1, false)
	if err != nil {
		return StoryListPage{}, err
	}
	page := StoryListPage{Stories: []StoryShelfItem{}}
	if err := s.db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE is_published), COALESCE(sum(views),0) FROM stories WHERE owner_id=$1`, owner).
		Scan(&page.Summary.TotalStories, &page.Summary.PublishedCount, &page.Summary.TotalViews); err != nil {
		return StoryListPage{}, err
	}
	if len(stories) > pageSize {
		last := stories[pageSize-1]
		page.NextCursor, err = encodeStoryListCursor(last.UpdatedAt, last.ID)
		stories = stories[:pageSize]
	}
	for _, story := range stories {
		page.Stories = append(page.Stories, StoryShelfItem{
			ID: story.ID, OwnerID: story.OwnerID, Title: story.Title,
			Description: story.Description, AuthorName: story.AuthorName,
			Published: story.Published, CompletionStatus: story.CompletionStatus, Category: story.Category,
			CoverImageURL: story.CoverImageURL, ThumbnailURL: story.ThumbnailURL,
			CreatedAt: story.CreatedAt, UpdatedAt: story.UpdatedAt,
			ChapterCount: story.ChapterCount, WordCount: story.WordCount,
			Views: story.Views, LikeCount: story.LikeCount,
			AverageRating: story.AverageRating, RatingsCount: story.RatingsCount,
		})
	}
	return page, err
}

func (s *Store) listStories(ctx context.Context, owner, cursor string, limit int, includeTags bool) ([]StoryListItem, error) {
	var after *publicStoryCursor
	if cursor != "" {
		parsed, err := decodePublicStoryCursor(cursor)
		if err != nil {
			return nil, ErrValidation
		}
		after = &parsed
	}
	// The aggregates are scalar subqueries rather than joins: joining chapters
	// and story_tags in one statement multiplies the rows, which DISTINCT can
	// hide for a count but silently inflates sum(word_count).
	query := `SELECT s.id, s.owner_id, s.title, s.description, s.author_name, s.is_published,
  COALESCE(s.category,''), COALESCE(s.target_audience,''), COALESCE(s.language,''), COALESCE(s.copyright,''),
  COALESCE(s.cover_image_url,''), COALESCE(s.thumbnail_url,''), s.paragraph_style, s.revision, s.created_at, s.updated_at` + readerUpdateColumns + `,
  (SELECT count(*) FROM chapters c WHERE c.story_id=s.id),
  (SELECT COALESCE(sum(c.word_count),0) FROM chapters c WHERE c.story_id=s.id),
  s.views,
  (SELECT count(*) FROM story_likes sl WHERE sl.story_id=s.id),
  (SELECT round(avg(sr.rating)::numeric, 1) FROM story_ratings sr WHERE sr.story_id=s.id),
  (SELECT count(*) FROM story_ratings sr WHERE sr.story_id=s.id)
FROM stories s WHERE s.owner_id=$1`
	args := []any{owner}
	if after != nil {
		query += ` AND (s.updated_at, s.id) < ($2, $3)`
		args = append(args, after.UpdatedAt, mustUUID(after.ID))
	}
	query += ` ORDER BY s.updated_at DESC, s.id DESC`
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, limit)
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Non-nil so an empty result serializes as [] rather than null.
	stories := []StoryListItem{}
	for rows.Next() {
		var x StoryListItem
		var id uuid.UUID
		if err := rows.Scan(&id, &x.OwnerID, &x.Title, &x.Description, &x.AuthorName, &x.Published,
			&x.Category, &x.TargetAudience, &x.Language, &x.Copyright, &x.CoverImageURL, &x.ThumbnailURL,
			&x.ParagraphStyle, &x.Revision, &x.CreatedAt, &x.UpdatedAt,
			&x.CompletionStatus, &x.NextChapterOn, &x.ReaderNote, &x.ReaderNoteUpdatedAt, &x.ParagraphCommentsOpen,
			&x.ChapterCount, &x.WordCount, &x.Views, &x.LikeCount, &x.AverageRating, &x.RatingsCount); err != nil {
			return nil, err
		}
		x.ID = id.String()
		stories = append(stories, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if !includeTags || len(stories) == 0 {
		return stories, nil
	}
	ids := make([]uuid.UUID, len(stories))
	byID := make(map[string]int, len(stories))
	for i := range stories {
		ids[i] = mustUUID(stories[i].ID)
		byID[stories[i].ID] = i
		stories[i].Tags = []string{}
	}
	tags, err := s.db.Query(ctx, `SELECT story_id, tag FROM story_tags WHERE story_id = ANY($1::uuid[]) ORDER BY story_id, tag`, ids)
	if err != nil {
		return nil, err
	}
	defer tags.Close()
	for tags.Next() {
		var id uuid.UUID
		var tag string
		if err := tags.Scan(&id, &tag); err != nil {
			return nil, err
		}
		stories[byID[id.String()]].Tags = append(stories[byID[id.String()]].Tags, tag)
	}
	return stories, tags.Err()
}

func (s *Store) GetStory(ctx context.Context, id, caller string) (Story, error) {
	row := s.db.QueryRow(ctx, `SELECT id, owner_id, title, description, author_name, is_published, COALESCE(category,''), COALESCE(target_audience,''), COALESCE(language,''), COALESCE(copyright,''), COALESCE(cover_image_url,''), COALESCE(thumbnail_url,''), paragraph_style, revision, created_at, updated_at`+readerUpdateColumns+` FROM stories WHERE id=$1`, id)
	story, err := scanStory(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Story{}, ErrNotFound
	}
	if err != nil {
		return Story{}, err
	}
	if story.OwnerID != caller && !story.Published {
		return Story{}, ErrForbidden
	}
	if err := s.hydrateTags(ctx, &story); err != nil {
		return Story{}, err
	}
	return story, nil
}
func (s *Store) hydrateTags(ctx context.Context, story *Story) error {
	rows, err := s.db.Query(ctx, `SELECT tag FROM story_tags WHERE story_id=$1 ORDER BY tag`, story.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	story.Tags = []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return err
		}
		story.Tags = append(story.Tags, tag)
	}
	return rows.Err()
}

func (s *Store) UpdateStory(ctx context.Context, id, owner string, rev int64, in StoryInput) (Story, error) {
	if !validStoryInput(in) {
		return Story{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Story{}, err
	}
	defer tx.Rollback(ctx)
	// A missing or foreign story leaves this false and is classified by the UPDATE.
	var wasPublished bool
	if err = tx.QueryRow(ctx, `SELECT is_published FROM stories WHERE id=$1 AND owner_id=$2 FOR UPDATE`, id, owner).Scan(&wasPublished); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Story{}, err
	}
	row := tx.QueryRow(ctx, `UPDATE stories SET title=$1, description=$2, author_name=$3, is_published=$4, category=$5, target_audience=$6, language=$7, copyright=$8, cover_image_url=$9, thumbnail_url=$10, paragraph_style=COALESCE(NULLIF($14,''),paragraph_style), paragraph_comments_open=COALESCE($15, paragraph_comments_open), revision=revision+1, updated_at=now(), public_updated_at=now() WHERE id=$11 AND owner_id=$12 AND revision=$13 RETURNING id, owner_id, title, description, author_name, is_published, COALESCE(category,''), COALESCE(target_audience,''), COALESCE(language,''), COALESCE(copyright,''), COALESCE(cover_image_url,''), COALESCE(thumbnail_url,''), paragraph_style, revision, created_at, updated_at`+readerUpdateColumns, in.Title, in.Description, in.AuthorName, in.Published, emptyToNull(in.Category), emptyToNull(in.TargetAudience), emptyToNull(in.Language), emptyToNull(in.Copyright), emptyToNull(in.CoverImageURL), emptyToNull(in.ThumbnailURL), id, owner, rev, in.ParagraphStyle, in.ParagraphCommentsOpen)
	story, err := scanStory(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Story{}, s.classifyWrite(ctx, "stories", id, owner)
	}
	if err != nil {
		return Story{}, err
	}
	if err = replaceTags(ctx, tx, mustUUID(id), in.Tags); err != nil {
		return Story{}, err
	}
	story.Tags = in.Tags
	if in.Published && !wasPublished {
		if err = releaseWrittenChapters(ctx, tx, id); err != nil {
			return Story{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return Story{}, err
	}
	return story, nil
}

func (s *Store) DeleteStory(ctx context.Context, id, owner string, rev int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.deleteStory(ctx, tx, id, owner, rev); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) deleteStory(ctx context.Context, tx pgx.Tx, id, owner string, rev int64) error {
	var live string
	err := tx.QueryRow(ctx, `SELECT c.title FROM competition_submissions s JOIN competitions c ON c.id=s.competition_id WHERE s.story_id=$1 AND s.status='submitted' AND c.phase IN ('draft','scheduled','open','voting','settling') LIMIT 1`, id).Scan(&live)
	if err == nil {
		return sentinelErrf(ErrConflict, "this story is entered in %q; withdraw the entry before deleting it", live)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	cmd, err := tx.Exec(ctx, `DELETE FROM stories WHERE id=$1 AND owner_id=$2 AND revision=$3`, id, owner, rev)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return s.classifyWrite(ctx, "stories", id, owner)
	}
	return nil
}

func (s *Store) ListChapters(ctx context.Context, storyID, caller string) ([]Chapter, error) {
	story, err := s.GetStory(ctx, storyID, caller)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT id, story_id, title, content, position, word_count, revision, created_at, updated_at, published_at FROM chapters WHERE story_id=$1`+draftFilter(story, caller)+` ORDER BY position`, storyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectChapters(rows)
}

// ListChapterIndex is ListChapters without chapter bodies, for callers that
// only need the running order. Listing a 50-chapter book to read its titles
// otherwise transfers every word of it.
func (s *Store) ListChapterIndex(ctx context.Context, storyID, caller string) ([]Chapter, error) {
	story, err := s.GetStory(ctx, storyID, caller)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT id, story_id, title, '' AS content, position, word_count, revision, created_at, updated_at, published_at FROM chapters WHERE story_id=$1`+draftFilter(story, caller)+` ORDER BY position`, storyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectChapters(rows)
}
func (s *Store) GetChapter(ctx context.Context, storyID, id, caller string) (Chapter, error) {
	story, err := s.GetStory(ctx, storyID, caller)
	if err != nil {
		return Chapter{}, err
	}
	row := s.db.QueryRow(ctx, `SELECT c.id,c.story_id,c.title,c.content,c.position,c.word_count,c.revision,c.created_at,c.updated_at,c.published_at,COALESCE(cs.summary,'') FROM chapters c LEFT JOIN chapter_summaries cs ON cs.chapter_id=c.id WHERE c.story_id=$1 AND c.id=$2`+draftFilter(story, caller), storyID, id)
	chapter, err := scanChapterWithSummary(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Chapter{}, ErrNotFound
	}
	return chapter, err
}
func (s *Store) PutChapterSummary(ctx context.Context, storyID, id, owner string, sourceRevision int64, in ChapterSummaryInput) (Chapter, error) {
	if !validText(in.Summary, maxChapterSummaryChars) {
		return Chapter{}, sentinelErrf(ErrValidation, "a chapter summary can hold at most %d characters", maxChapterSummaryChars)
	}
	if err := s.owner(ctx, storyID, owner); err != nil {
		return Chapter{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Chapter{}, err
	}
	defer tx.Rollback(ctx)
	var actual int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM chapters WHERE id=$1 AND story_id=$2`, id, storyID).Scan(&actual); errors.Is(err, pgx.ErrNoRows) {
		return Chapter{}, ErrNotFound
	} else if err != nil {
		return Chapter{}, err
	}
	if actual != sourceRevision {
		return Chapter{}, ErrConflict
	}
	if _, err = tx.Exec(ctx, `INSERT INTO chapter_summaries(chapter_id,source_revision,summary) VALUES($1,$2,$3) ON CONFLICT(chapter_id) DO UPDATE SET source_revision=EXCLUDED.source_revision,summary=EXCLUDED.summary,updated_at=now()`, id, sourceRevision, in.Summary); err != nil {
		return Chapter{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Chapter{}, err
	}
	return s.GetChapter(ctx, storyID, id, owner)
}

// validChapterText bounds a chapter by words and by characters: markup and
// text without spaces count for few or no words.
func validChapterText(in ChapterInput) error {
	if wordCount(in.Content) > wordLimit {
		return limitErrf("a chapter can hold at most %d words; split this into another chapter to keep writing", wordLimit)
	}
	if !validText(in.Content, maxChapterContentChars) {
		return limitErrf("a chapter can hold at most %d characters, including its formatting; split this into another chapter to keep writing", maxChapterContentChars)
	}
	return nil
}

func (s *Store) CreateChapter(ctx context.Context, storyID, owner string, in ChapterInput) (Chapter, error) {
	if err := validChapterText(in); err != nil {
		return Chapter{}, err
	}
	id := uuid.New()
	words := wordCount(in.Content)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Chapter{}, err
	}
	defer tx.Rollback(ctx)
	// Locking the parent serializes the count-and-insert section for this story.
	// A count outside the transaction lets two concurrent creates at 49 both
	// pass and leave 51 chapters.
	if err = lockOwnedStory(ctx, tx, storyID, owner); err != nil {
		return Chapter{}, err
	}
	var count int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM chapters WHERE story_id=$1`, storyID).Scan(&count); err != nil {
		return Chapter{}, err
	}
	if count >= chapterLimit {
		return Chapter{}, limitErrf("this story has reached the limit of %d chapters", chapterLimit)
	}
	row := tx.QueryRow(ctx, `INSERT INTO chapters (id, story_id, title, content, position, word_count) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id, story_id, title, content, position, word_count, revision, created_at, updated_at, published_at`, id, storyID, in.Title, in.Content, in.Position, words)
	chapter, err := scanChapter(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Chapter{}, conflictErrf("a chapter already occupies position %v in this story", in.Position)
		}
		return Chapter{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO indexing_outbox (id, aggregate_type, aggregate_id, story_id, operation, revision) VALUES ($1,'chapter',$2,$3,'upsert',$4)`, uuid.New(), id, storyID, chapter.Revision)
	if err != nil {
		return Chapter{}, err
	}
	// A new chapter is a draft, so readers have nothing new to see yet.
	if err = touchStory(ctx, tx, storyID, false); err != nil {
		return Chapter{}, err
	}
	if err = chapterBudget.within(ctx, tx, storyID); err != nil {
		return Chapter{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Chapter{}, err
	}
	return chapter, nil
}

func (s *Store) UpdateChapter(ctx context.Context, storyID, id, owner string, rev int64, in ChapterInput) (Chapter, error) {
	if err := validChapterText(in); err != nil {
		return Chapter{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Chapter{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockOwnedStory(ctx, tx, storyID, owner); err != nil {
		return Chapter{}, err
	}
	row := tx.QueryRow(ctx, `UPDATE chapters c SET title=$1, content=$2, position=$3, word_count=$4, revision=c.revision+1, updated_at=now() FROM stories s WHERE c.id=$5 AND c.story_id=$6 AND c.story_id=s.id AND s.owner_id=$7 AND c.revision=$8 RETURNING c.id, c.story_id, c.title, c.content, c.position, c.word_count, c.revision, c.created_at, c.updated_at, c.published_at`, in.Title, in.Content, in.Position, wordCount(in.Content), id, storyID, owner, rev)
	chapter, err := scanChapter(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Chapter{}, s.classifyChapterWrite(ctx, storyID, id, owner)
	}
	if err != nil {
		return Chapter{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO indexing_outbox (id, aggregate_type, aggregate_id, story_id, operation, revision) VALUES ($1,'chapter',$2,$3,'upsert',$4)`, uuid.New(), id, storyID, chapter.Revision)
	if err != nil {
		return Chapter{}, err
	}
	if err = touchStory(ctx, tx, storyID, chapter.PublishedAt != nil); err != nil {
		return Chapter{}, err
	}
	if err = chapterBudget.within(ctx, tx, storyID); err != nil {
		return Chapter{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Chapter{}, err
	}
	return chapter, nil
}

func (s *Store) DeleteChapter(ctx context.Context, storyID, id, owner string, rev int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockOwnedStory(ctx, tx, storyID, owner); err != nil {
		return err
	}
	// Planned events become unassigned. The revision bump means a client still
	// holding the old chapterId gets a 409 instead of re-sending it.
	if _, err = tx.Exec(ctx, `UPDATE plot_events SET chapter_id=NULL,chapter_position=NULL,revision=revision+1,updated_at=now() WHERE chapter_id=$1 AND plot_line_id IN (SELECT id FROM plot_lines WHERE story_id=$2)`, id, storyID); err != nil {
		return err
	}
	row := tx.QueryRow(ctx, `DELETE FROM chapters c USING stories s WHERE c.id=$1 AND c.story_id=$2 AND c.story_id=s.id AND s.owner_id=$3 AND c.revision=$4 RETURNING c.id, c.published_at`, id, storyID, owner, rev)
	var deleted string
	var wasPublished *time.Time
	if err := row.Scan(&deleted, &wasPublished); errors.Is(err, pgx.ErrNoRows) {
		return s.classifyChapterWrite(ctx, storyID, id, owner)
	} else if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO indexing_outbox (id, aggregate_type, aggregate_id, story_id, operation, revision) VALUES ($1,'chapter',$2,$3,'delete',$4)`, uuid.New(), id, storyID, rev)
	if err != nil {
		return err
	}
	if err = touchStory(ctx, tx, storyID, wasPublished != nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// touchStory records a chapter write on its story. updated_at always moves;
// public_updated_at, which orders discovery, only when readers can see the change.
func touchStory(ctx context.Context, tx pgx.Tx, storyID string, readerVisible bool) error {
	_, err := tx.Exec(ctx, `UPDATE stories SET updated_at=now(), public_updated_at=CASE WHEN $2::boolean THEN now() ELSE public_updated_at END WHERE id=$1`, storyID, readerVisible)
	return err
}

// draftFilter hides unreleased chapters from everyone but the story's owner.
// GetStory lets any caller through for a published story, so each chapter read
// has to apply this itself.
func draftFilter(story Story, caller string) string {
	if story.OwnerID == caller {
		return ""
	}
	return " AND published_at IS NOT NULL"
}

// lockOwnedStory is the common first lock for chapter mutations. Besides
// enforcing ownership without exposing a private story, the row lock gives
// CreateChapter a per-story serialization point for its hard chapter limit.
func lockOwnedStory(ctx context.Context, tx pgx.Tx, storyID, owner string) error {
	var actualOwner string
	err := tx.QueryRow(ctx, `SELECT owner_id FROM stories WHERE id=$1 FOR UPDATE`, storyID).Scan(&actualOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if actualOwner != owner {
		return ErrForbidden
	}
	return nil
}

func (s *Store) StoryContext(ctx context.Context, id, caller string) (Context, error) {
	st, err := s.GetStory(ctx, id, caller)
	if err != nil {
		return Context{}, err
	}
	ch, err := s.ListChapters(ctx, id, caller)
	return Context{Story: st, Chapters: ch}, err
}
func (s *Store) classifyWrite(ctx context.Context, table, id, owner string) error {
	var actualOwner string
	err := s.db.QueryRow(ctx, `SELECT owner_id FROM `+table+` WHERE id=$1`, id).Scan(&actualOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if actualOwner != owner {
		return ErrForbidden
	}
	return ErrConflict
}
func (s *Store) classifyChapterWrite(ctx context.Context, storyID, id, owner string) error {
	var actualOwner string
	err := s.db.QueryRow(ctx, `SELECT s.owner_id FROM chapters c JOIN stories s ON s.id=c.story_id WHERE c.id=$1 AND c.story_id=$2`, id, storyID).Scan(&actualOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if actualOwner != owner {
		return ErrForbidden
	}
	return ErrConflict
}
func scanStory(row pgx.Row) (Story, error) {
	var x Story
	var id uuid.UUID
	err := row.Scan(&id, &x.OwnerID, &x.Title, &x.Description, &x.AuthorName, &x.Published, &x.Category, &x.TargetAudience, &x.Language, &x.Copyright, &x.CoverImageURL, &x.ThumbnailURL, &x.ParagraphStyle, &x.Revision, &x.CreatedAt, &x.UpdatedAt, &x.CompletionStatus, &x.NextChapterOn, &x.ReaderNote, &x.ReaderNoteUpdatedAt, &x.ParagraphCommentsOpen)
	x.ID = id.String()
	return x, err
}
func emptyToNull(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func mustUUID(v string) uuid.UUID { id, _ := uuid.Parse(v); return id }
func replaceTags(ctx context.Context, tx pgx.Tx, storyID uuid.UUID, tags []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM story_tags WHERE story_id=$1`, storyID); err != nil {
		return err
	}
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO story_tags (story_id,tag) VALUES ($1,$2) ON CONFLICT DO NOTHING`, storyID, tag); err != nil {
			return err
		}
	}
	return nil
}
func scanChapter(row pgx.Row) (Chapter, error) {
	var x Chapter
	var id, sid uuid.UUID
	err := row.Scan(&id, &sid, &x.Title, &x.Content, &x.Position, &x.WordCount, &x.Revision, &x.CreatedAt, &x.UpdatedAt, &x.PublishedAt)
	x.ID = id.String()
	x.StoryID = sid.String()
	return x, err
}
func scanChapterWithSummary(row pgx.Row) (Chapter, error) {
	var x Chapter
	var id, sid uuid.UUID
	err := row.Scan(&id, &sid, &x.Title, &x.Content, &x.Position, &x.WordCount, &x.Revision, &x.CreatedAt, &x.UpdatedAt, &x.PublishedAt, &x.Summary)
	x.ID = id.String()
	x.StoryID = sid.String()
	return x, err
}
func collectChapters(rows pgx.Rows) ([]Chapter, error) {
	out := []Chapter{}
	for rows.Next() {
		x, err := scanChapter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func wordCount(s string) int {
	n := 0
	in := false
	for _, r := range s {
		if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
			in = false
		} else if !in {
			n++
			in = true
		}
	}
	return n
}
