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

const guestbookPageSize = 10

type GuestbookStory struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Author string `json:"author"`
	Cover  string `json:"cover,omitempty"`
}

// Never snapshot public metadata in a note. Unpublishing hides the entire reference.
const guestbookBookJSON = `jsonb_build_object(
 'id',s.id,'title',s.title,'author',COALESCE(p.username,s.author_name),
 'cover',COALESCE(NULLIF(s.thumbnail_url,''),s.cover_image_url,''))`
const visibleReview = ` AND (e.review_id IS NULL OR EXISTS(SELECT 1 FROM stories visible WHERE visible.id=e.story_id AND visible.is_published))`
const guestbookAttachment = `CASE WHEN e.review_id IS NOT NULL THEN (` + reviewSelect + reviewFrom + ` WHERE r.id=e.review_id) END,e.kind,e.thanked,e.spoiler, (SELECT ` + guestbookBookJSON + publicStoryFrom + ` WHERE s.id=e.story_id AND s.is_published)`

type GuestbookEntry struct {
	Discovery      json.RawMessage `json:"discovery,omitempty"`
	Review         json.RawMessage `json:"review,omitempty"`
	Kind           string          `json:"kind"`
	Thanked        bool            `json:"thanked,omitempty"`
	Story          *GuestbookStory `json:"story,omitempty"`
	Spoiler        bool            `json:"spoiler,omitempty"`
	ID             string          `json:"id"`
	OwnerID        string          `json:"ownerId"`
	AuthorID       string          `json:"authorId"`
	AuthorUsername string          `json:"authorUsername"`
	Content        string          `json:"content"`
	CreatedAt      time.Time       `json:"createdAt"`
	CommentCount   int             `json:"commentCount"`
	UpvoteCount    int             `json:"upvoteCount"`
	DownvoteCount  int             `json:"downvoteCount"`
	UserVote       string          `json:"userVote,omitempty"`
}
type GuestbookReply struct {
	ID             string    `json:"id"`
	EntryID        string    `json:"entryId"`
	ParentID       *string   `json:"parentId"`
	AuthorID       string    `json:"authorId"`
	AuthorUsername string    `json:"authorUsername"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	UpvoteCount    int       `json:"upvoteCount"`
	DownvoteCount  int       `json:"downvoteCount"`
	UserVote       string    `json:"userVote,omitempty"`
}
type GuestbookPage struct {
	Pinned        *GuestbookEntry  `json:"pinned,omitempty"`
	ViewerBlocked bool             `json:"viewerBlocked,omitempty"`
	Entries       []GuestbookEntry `json:"entries"`
	NextCursor    string           `json:"nextCursor,omitempty"`
	TotalCount    int              `json:"totalCount"`
}
type GuestbookReplyPage struct {
	Replies    []GuestbookReply `json:"replies"`
	NextCursor string           `json:"nextCursor,omitempty"`
	TotalCount int              `json:"totalCount"`
}
type GuestbookActivityEntry struct {
	GuestbookEntry
	OwnerUsername string `json:"ownerUsername"`
	// Whether the viewer may reply on the wall this entry sits on. The feed
	// mixes walls with different policies, and "following" depends on the
	// owner's follow list, which a client cannot read.
	ViewerCanPost bool `json:"viewerCanPost"`
}
type GuestbookActivityPage struct {
	Entries    []GuestbookActivityEntry `json:"entries"`
	NextCursor string                   `json:"nextCursor,omitempty"`
}
type guestbookCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
}

func (s *Store) ListGuestbookEntries(ctx context.Context, ownerID, viewerID, cursor string, limit int, kind string) (GuestbookPage, error) {
	if kind != "" && !validGuestbookKind(kind) {
		return GuestbookPage{}, ErrValidation
	}
	if limit <= 0 {
		limit = guestbookPageSize
	}
	if limit > 50 {
		limit = 50
	}
	args := []any{ownerID, viewerID}
	where := "WHERE e.owner_id=$1" + visibleReview
	if cursor != "" {
		c, err := decodeGuestbookCursor(cursor)
		if err != nil {
			return GuestbookPage{}, ErrValidation
		}
		args = append(args, c.CreatedAt, c.ID)
		where += " AND (e.created_at,e.id) < ($3,$4)"
	}
	if kind != "" {
		args = append(args, kind)
		where += " AND e.kind=$" + strconvArg(len(args))
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, `SELECT e.id,e.owner_id,e.author_id,COALESCE(p.username,'unknown'),e.content,e.created_at,`+discoveryColumns("$2")+","+guestbookAttachment+`,
 (SELECT count(*) FROM guestbook_replies r WHERE r.entry_id=e.id),
 (SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='up'),
 (SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='down'),
 COALESCE((SELECT v.vote FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.user_id=$2),'')
 FROM guestbook_entries e LEFT JOIN public_profiles p ON p.user_id=e.author_id `+where+` ORDER BY e.created_at DESC,e.id DESC LIMIT $`+strconvArg(len(args)), args...)
	if err != nil {
		return GuestbookPage{}, err
	}
	defer rows.Close()
	items := []GuestbookEntry{}
	for rows.Next() {
		x, err := scanGuestbookEntry(rows)
		if err != nil {
			return GuestbookPage{}, err
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return GuestbookPage{}, err
	}
	page := GuestbookPage{Entries: items}
	if len(items) > limit {
		page.Entries = items[:limit]
		page.NextCursor, _ = encodeGuestbookCursor(page.Entries[limit-1])
	}
	var pin *uuid.UUID
	if err := s.db.QueryRow(ctx, `SELECT count(*), (SELECT pinned_id FROM guestbook_settings WHERE owner_id=$1), EXISTS(SELECT 1 FROM guestbook_blocks WHERE owner_id=$1 AND user_id=$2) FROM guestbook_entries e WHERE e.owner_id=$1`+visibleReview, ownerID, viewerID).Scan(&page.TotalCount, &pin, &page.ViewerBlocked); err != nil {
		return GuestbookPage{}, err
	}
	// The pin is separate so older clients and chronological cursors remain unchanged.
	if cursor == "" && pin != nil {
		entry, err := s.guestbookEntry(ctx, pin.String(), viewerID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return GuestbookPage{}, err
		}
		if err == nil && entry.OwnerID == ownerID && (kind == "" || entry.Kind == kind) {
			page.Pinned = &entry
		}
	}
	return page, nil
}

func (s *Store) ListPersonalWall(ctx context.Context, viewerID, filter, cursor string, limit int, kind string) (GuestbookActivityPage, error) {
	if limit <= 0 {
		limit = guestbookPageSize
	}
	if limit > 50 {
		limit = 50
	}
	args := []any{viewerID}
	before := ""
	if cursor != "" {
		c, err := decodeGuestbookCursor(cursor)
		if err != nil {
			return GuestbookActivityPage{}, ErrValidation
		}
		args = append(args, c.CreatedAt, c.ID)
		before = " AND (e.created_at,e.id) < ($2,$3)"
	}
	if kind != "" {
		if !validGuestbookKind(kind) {
			return GuestbookActivityPage{}, ErrValidation
		}
		args = append(args, kind)
		before += " AND e.kind=$" + strconvArg(len(args))
	}
	args = append(args, limit+1)
	top := " ORDER BY e.created_at DESC,e.id DESC LIMIT $" + strconvArg(len(args))
	newest := before + visibleReview + top

	// Each branch reads its own newest page through an index that is already
	// in feed order, and the page is the newest rows of their union. Filtering
	// one scan by `owner OR author OR author IN (follows)` cannot do that: it
	// either reads every entry and sorts, or walks a time index past every
	// entry that is not the viewer's — which for a quiet account is all of them.
	own := "(SELECT e.id,e.created_at FROM guestbook_entries e WHERE e.owner_id=$1" + newest + ")"
	authored := "(SELECT e.id,e.created_at FROM guestbook_entries e WHERE e.author_id=$1" + newest + ")"
	// A page of the followed feed can only hold an author's newest rows, so a
	// page per author is enough and the cost scales with the follow count.
	followed := `(SELECT x.id,x.created_at FROM user_follows f CROSS JOIN LATERAL
  (SELECT e.id,e.created_at FROM guestbook_entries e WHERE e.author_id=f.followed_id` + discoveryAllowed + newest + `) x
  WHERE f.follower_id=$1)`
	var candidates string
	switch filter {
	case "", "all":
		// UNION, not UNION ALL: a post on your own wall is in two branches.
		candidates = own + " UNION " + authored + " UNION " + followed
	case "following":
		candidates = followed
	case "mine":
		candidates = own
	case "community":
		candidates = "SELECT e.id,e.created_at FROM guestbook_entries e WHERE e.community" + discoveryAllowed + newest
	default:
		return GuestbookActivityPage{}, ErrValidation
	}
	rows, err := s.db.Query(ctx, `WITH candidates AS (`+candidates+`),
 page AS (SELECT id FROM candidates e`+top+`)
 SELECT e.id,e.owner_id,COALESCE(po.username,'unknown'),e.author_id,COALESCE(pa.username,'unknown'),e.content,e.created_at,`+discoveryColumns("$1")+","+guestbookAttachment+`,
 (SELECT count(*) FROM guestbook_replies r WHERE r.entry_id=e.id),
 (SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='up'),
 (SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='down'),
 COALESCE((SELECT v.vote FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.user_id=$1),''),
 `+guestbookCanPostSQL("e.owner_id", "$1")+`
 FROM page JOIN guestbook_entries e ON e.id=page.id
 LEFT JOIN public_profiles po ON po.user_id=e.owner_id
 LEFT JOIN public_profiles pa ON pa.user_id=e.author_id
 ORDER BY e.created_at DESC,e.id DESC`, args...)
	if err != nil {
		return GuestbookActivityPage{}, err
	}
	defer rows.Close()
	items := []GuestbookActivityEntry{}
	for rows.Next() {
		x, err := scanGuestbookActivityEntry(rows)
		if err != nil {
			return GuestbookActivityPage{}, err
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return GuestbookActivityPage{}, err
	}
	page := GuestbookActivityPage{Entries: items}
	if len(items) > limit {
		page.Entries = items[:limit]
		page.NextCursor, _ = encodeGuestbookCursor(page.Entries[limit-1].GuestbookEntry)
	}
	return page, nil
}

const guestbookReplyColumns = `r.id,r.entry_id,r.parent_id,r.author_id,COALESCE(p.username,'unknown'),r.content,r.created_at,r.updated_at,
 (SELECT count(*) FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.vote='up'),
 (SELECT count(*) FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.vote='down'),
 COALESCE((SELECT v.vote FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.user_id=$2),'')`

func collectGuestbookReplies(rows pgx.Rows) ([]GuestbookReply, error) {
	defer rows.Close()
	out := []GuestbookReply{}
	for rows.Next() {
		x, e := scanGuestbookReply(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ListGuestbookReplies returns the whole thread. Clients that predate paging
// call it; ListGuestbookReplyPage is the bounded read.
func (s *Store) ListGuestbookReplies(ctx context.Context, ownerID, entryID, viewerID string) ([]GuestbookReply, error) {
	if err := s.entryForOwner(ctx, ownerID, entryID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+guestbookReplyColumns+`
 FROM guestbook_replies r LEFT JOIN public_profiles p ON p.user_id=r.author_id WHERE r.entry_id=$1 ORDER BY r.created_at DESC,r.id DESC`, entryID, viewerID)
	if err != nil {
		return nil, err
	}
	return collectGuestbookReplies(rows)
}

// ListGuestbookReplyPage pages a thread by its top-level replies, newest
// first, and returns each one with every descendant. A page is therefore a
// set of complete subtrees: no reply arrives without its parent, which a page
// cut across the flat list could not promise. `limit` bounds the top-level
// replies, not the rows returned.
func (s *Store) ListGuestbookReplyPage(ctx context.Context, ownerID, entryID, viewerID, cursor string, limit int) (GuestbookReplyPage, error) {
	if err := s.entryForOwner(ctx, ownerID, entryID); err != nil {
		return GuestbookReplyPage{}, err
	}
	args := []any{entryID}
	before := ""
	if cursor != "" {
		c, err := decodeGuestbookCursor(cursor)
		if err != nil {
			return GuestbookReplyPage{}, ErrValidation
		}
		args = append(args, c.CreatedAt, c.ID)
		before = " AND (created_at,id) < ($2,$3)"
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, `SELECT id,created_at FROM guestbook_replies WHERE entry_id=$1 AND parent_id IS NULL`+before+
		` ORDER BY created_at DESC,id DESC LIMIT $`+strconvArg(len(args)), args...)
	if err != nil {
		return GuestbookReplyPage{}, err
	}
	roots := []uuid.UUID{}
	var last guestbookCursor
	more := false
	for rows.Next() {
		var id uuid.UUID
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return GuestbookReplyPage{}, err
		}
		if len(roots) == limit {
			more = true
			break
		}
		roots = append(roots, id)
		last = guestbookCursor{CreatedAt: at, ID: id.String()}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return GuestbookReplyPage{}, err
	}
	page := GuestbookReplyPage{Replies: []GuestbookReply{}}
	if more {
		b, _ := json.Marshal(last)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM guestbook_replies WHERE entry_id=$1`, entryID).Scan(&page.TotalCount); err != nil {
		return GuestbookReplyPage{}, err
	}
	if len(roots) == 0 {
		return page, nil
	}
	thread, err := s.db.Query(ctx, `WITH RECURSIVE thread AS (
  SELECT id FROM guestbook_replies WHERE id = ANY($1::uuid[])
  UNION ALL
  SELECT c.id FROM guestbook_replies c JOIN thread t ON c.parent_id=t.id)
 SELECT `+guestbookReplyColumns+`
 FROM thread t JOIN guestbook_replies r ON r.id=t.id LEFT JOIN public_profiles p ON p.user_id=r.author_id
 ORDER BY r.created_at DESC,r.id DESC`, roots, viewerID)
	if err != nil {
		return GuestbookReplyPage{}, err
	}
	page.Replies, err = collectGuestbookReplies(thread)
	return page, err
}

func (s *Store) CreateGuestbookEntry(ctx context.Context, ownerID, authorID, content, storyID string, spoiler bool, readerRequest *uuid.UUID, kind string, extra DiscoveryInput) (GuestbookEntry, error) {
	if kind == "" {
		kind = "note"
	}
	if !validGuestbookKind(kind) || kind == "review" {
		return GuestbookEntry{}, ErrValidation
	}
	if err := s.canPostGuestbook(ctx, ownerID, authorID); err != nil {
		return GuestbookEntry{}, err
	}
	content = strings.TrimSpace(content)
	if len(content) == 0 || len(content) > 10000 {
		return GuestbookEntry{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return GuestbookEntry{}, err
	}
	defer tx.Rollback(ctx)
	var story *uuid.UUID
	if storyID != "" {
		parsed, err := uuid.Parse(storyID)
		if err != nil {
			return GuestbookEntry{}, ErrValidation
		}
		story = &parsed
	}
	if readerRequest != nil && (extra.Community || extra.ChapterID != nil || extra.ClubID != nil || len(extra.Books) > 0 || extra.Stamp != "" || extra.Signature != "") {
		return GuestbookEntry{}, ErrValidation
	}
	rev, err := extra.validate(ctx, tx, kind, ownerID == authorID, story)
	if err != nil {
		return GuestbookEntry{}, err
	}
	id := uuid.New()
	result, err := tx.Exec(ctx, `INSERT INTO guestbook_entries(id,owner_id,author_id,content,story_id,spoiler,reader_request_id,kind,
 community,chapter_id,quote_revision,quotation,club_id,list_books,signature,stamp)
 SELECT $1,$2,$3,$4,$5::uuid,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16 WHERE $5::uuid IS NULL OR EXISTS
 (SELECT 1 FROM stories WHERE id=$5 AND is_published) ON CONFLICT(author_id,reader_request_id) DO NOTHING`, id, ownerID, authorID, content, story, spoiler, readerRequest, kind,
		extra.Community, extra.ChapterID, rev, extra.Quote, extra.ClubID, extra.Books, extra.Signature, extra.Stamp)
	if err != nil {
		return GuestbookEntry{}, err
	}
	if result.RowsAffected() == 0 {
		// A retry after a lost response returns the first note without a second quota charge.
		if readerRequest == nil {
			return GuestbookEntry{}, ErrValidation
		}
		err = tx.QueryRow(ctx, `SELECT id FROM guestbook_entries WHERE author_id=$1 AND reader_request_id=$2 AND owner_id=$3 AND content=$4 AND story_id IS NOT DISTINCT FROM $5 AND spoiler=$6 AND kind=$7`, authorID, readerRequest, ownerID, content, story, spoiler, kind).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return GuestbookEntry{}, ErrValidation
		}
		if err != nil {
			return GuestbookEntry{}, err
		}
	} else {
		if err = s.consumeGuestbookQuota(ctx, tx, authorID, "entry_count", 10); err != nil {
			return GuestbookEntry{}, err
		}

		if kind == "note" || kind == "appreciation" || kind == "question" {
			if _, err = tx.Exec(ctx, `INSERT INTO guestbook_daily_events(event)
 SELECT 'first-note' WHERE NOT EXISTS(SELECT 1 FROM guestbook_entries WHERE author_id=$1 AND id<>$2 AND kind IN ('note','question','appreciation'))
 ON CONFLICT(day,event) DO UPDATE SET total=guestbook_daily_events.total+1`, authorID, id); err != nil {
				return GuestbookEntry{}, err
			}
		}
		if readerRequest != nil {
			if _, err = tx.Exec(ctx, countGuestbookEvent, "note"); err != nil {
				return GuestbookEntry{}, err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return GuestbookEntry{}, err
	}
	return s.guestbookEntry(ctx, id.String(), authorID)
}
func (s *Store) DeleteGuestbookEntry(ctx context.Context, ownerID, entryID, callerID string) error {
	cmd, err := s.db.Exec(ctx, `DELETE FROM guestbook_entries WHERE id=$1 AND owner_id=$2 AND (author_id=$3 OR owner_id=$3)`, entryID, ownerID, callerID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrForbidden
	}
	return nil
}
func (s *Store) CreateGuestbookReply(ctx context.Context, ownerID, entryID, authorID, parentID, content string) (GuestbookReply, error) {
	if err := s.canPostGuestbook(ctx, ownerID, authorID); err != nil {
		return GuestbookReply{}, err
	}
	content = strings.TrimSpace(content)
	if len(content) == 0 || len(content) > 10000 {
		return GuestbookReply{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return GuestbookReply{}, err
	}
	defer tx.Rollback(ctx)
	if err = s.consumeGuestbookQuota(ctx, tx, authorID, "reply_count", 10); err != nil {
		return GuestbookReply{}, err
	}
	id := uuid.New()
	var parent any = nil
	if parentID != "" {
		parent = parentID
	}
	cmd, err := tx.Exec(ctx, `INSERT INTO guestbook_replies(id,entry_id,parent_id,author_id,content) SELECT $1,$2,$3,$4,$5 WHERE EXISTS(SELECT 1 FROM guestbook_entries WHERE id=$2 AND owner_id=$6 AND review_id IS NULL) AND ($3::uuid IS NULL OR EXISTS(SELECT 1 FROM guestbook_replies WHERE id=$3 AND entry_id=$2))`, id, entryID, parent, authorID, content, ownerID)
	if err != nil {
		return GuestbookReply{}, err
	}
	if cmd.RowsAffected() == 0 {
		return GuestbookReply{}, ErrNotFound
	}
	if err = tx.Commit(ctx); err != nil {
		return GuestbookReply{}, err
	}
	return s.guestbookReply(ctx, id.String(), authorID)
}
func (s *Store) UpdateGuestbookReply(ctx context.Context, ownerID, entryID, replyID, callerID, content string) (GuestbookReply, error) {
	content = strings.TrimSpace(content)
	if len(content) == 0 || len(content) > 10000 {
		return GuestbookReply{}, ErrValidation
	}
	cmd, err := s.db.Exec(ctx, `UPDATE guestbook_replies r SET content=$1,updated_at=now() FROM guestbook_entries e WHERE r.id=$2 AND r.entry_id=$3 AND e.id=r.entry_id AND e.owner_id=$4 AND r.author_id=$5`, content, replyID, entryID, ownerID, callerID)
	if err != nil {
		return GuestbookReply{}, err
	}
	if cmd.RowsAffected() == 0 {
		return GuestbookReply{}, ErrForbidden
	}
	return s.guestbookReply(ctx, replyID, callerID)
}
func (s *Store) DeleteGuestbookReply(ctx context.Context, ownerID, entryID, replyID, callerID string) error {
	cmd, err := s.db.Exec(ctx, `DELETE FROM guestbook_replies r USING guestbook_entries e WHERE r.id=$1 AND r.entry_id=$2 AND e.id=r.entry_id AND e.owner_id=$3 AND (r.author_id=$4 OR e.owner_id=$4 OR e.author_id=$4)`, replyID, entryID, ownerID, callerID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrForbidden
	}
	return nil
}
func (s *Store) SetGuestbookVote(ctx context.Context, ownerID, entryID, replyID, callerID, vote string) error {
	if vote != "" && vote != "up" && vote != "down" {
		return ErrValidation
	}
	if replyID == "" {
		if err := s.entryForOwner(ctx, ownerID, entryID); err != nil {
			return err
		}
		if vote == "" {
			_, e := s.db.Exec(ctx, `DELETE FROM guestbook_entry_votes WHERE entry_id=$1 AND user_id=$2`, entryID, callerID)
			return e
		}
		_, e := s.db.Exec(ctx, `INSERT INTO guestbook_entry_votes(entry_id,user_id,vote) VALUES($1,$2,$3) ON CONFLICT(entry_id,user_id) DO UPDATE SET vote=EXCLUDED.vote,updated_at=now()`, entryID, callerID, vote)
		return e
	}
	if err := s.replyForOwner(ctx, ownerID, entryID, replyID); err != nil {
		return err
	}
	if vote == "" {
		_, e := s.db.Exec(ctx, `DELETE FROM guestbook_reply_votes WHERE reply_id=$1 AND user_id=$2`, replyID, callerID)
		return e
	}
	_, e := s.db.Exec(ctx, `INSERT INTO guestbook_reply_votes(reply_id,user_id,vote) VALUES($1,$2,$3) ON CONFLICT(reply_id,user_id) DO UPDATE SET vote=EXCLUDED.vote,updated_at=now()`, replyID, callerID, vote)
	return e
}

func (s *Store) Follow(ctx context.Context, follower, followed string, follow bool) error {
	if follower == followed {
		return ErrValidation
	}
	if follow {
		_, e := s.db.Exec(ctx, `INSERT INTO user_follows(follower_id,followed_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, follower, followed)
		return e
	}
	_, e := s.db.Exec(ctx, `DELETE FROM user_follows WHERE follower_id=$1 AND followed_id=$2`, follower, followed)
	return e
}
func (s *Store) ListFollowing(ctx context.Context, user string) ([]string, error) {
	rows, e := s.db.Query(ctx, `SELECT followed_id FROM user_follows WHERE follower_id=$1 ORDER BY followed_id`, user)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
func (s *Store) ListFollowers(ctx context.Context, user string) ([]string, error) {
	rows, e := s.db.Query(ctx, `SELECT follower_id FROM user_follows WHERE followed_id=$1 ORDER BY follower_id`, user)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// guestbookCanPostSQL is the wall policy as a boolean SQL expression over an
// owner and a caller, each given as a column or a parameter. It is the only
// copy of the matrix: the write gate and the feed's viewerCanPost flag both
// evaluate it, so the flag cannot promise a reply the gate would refuse.
// A profile that predates the setting has no row and reads as 'everyone'.
func guestbookCanPostSQL(owner, caller string) string {
	followsOwner := `EXISTS(SELECT 1 FROM user_follows WHERE follower_id=` + caller + ` AND followed_id=` + owner + `)`
	ownerFollows := `EXISTS(SELECT 1 FROM user_follows WHERE follower_id=` + owner + ` AND followed_id=` + caller + `)`
	return `(` + owner + `=` + caller + ` OR NOT EXISTS(SELECT 1 FROM guestbook_blocks b WHERE b.owner_id=` + owner + ` AND b.user_id=` + caller + `) AND CASE COALESCE((SELECT guestbook_policy FROM public_profiles WHERE user_id=` + owner + `),'everyone')
  WHEN 'everyone' THEN true
  WHEN 'followers' THEN ` + followsOwner + `
  WHEN 'following' THEN ` + ownerFollows + `
  WHEN 'mutuals' THEN ` + followsOwner + ` AND ` + ownerFollows + `
  ELSE false END)`
}

func (s *Store) GuestbookAccess(ctx context.Context, owner, caller string) (bool, error) {
	var allowed bool
	err := s.db.QueryRow(ctx, `SELECT `+guestbookCanPostSQL("$1::text", "$2::text"), owner, caller).Scan(&allowed)
	return allowed, err
}

func (s *Store) canPostGuestbook(ctx context.Context, owner, caller string) error {
	allowed, err := s.GuestbookAccess(ctx, owner, caller)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}
func (s *Store) consumeGuestbookQuota(ctx context.Context, tx pgx.Tx, user, column string, max int) error {
	q := `INSERT INTO guestbook_daily_usage(user_id,day,` + column + `) VALUES($1,current_date,1) ON CONFLICT(user_id,day) DO UPDATE SET ` + column + `=guestbook_daily_usage.` + column + `+1 WHERE guestbook_daily_usage.` + column + ` < $2 RETURNING ` + column
	var n int
	e := tx.QueryRow(ctx, q, user, max).Scan(&n)
	if errors.Is(e, pgx.ErrNoRows) {
		return ErrRateLimit
	}
	return e
}
func (s *Store) entryForOwner(ctx context.Context, owner, id string) error {
	var ok bool
	e := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM guestbook_entries WHERE id=$1 AND owner_id=$2)`, id, owner).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}
func (s *Store) replyForOwner(ctx context.Context, owner, entry, reply string) error {
	var ok bool
	e := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM guestbook_replies r JOIN guestbook_entries e ON e.id=r.entry_id WHERE r.id=$1 AND r.entry_id=$2 AND e.owner_id=$3)`, reply, entry, owner).Scan(&ok)
	if e != nil {
		return e
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}
func (s *Store) guestbookEntry(ctx context.Context, id, viewer string) (GuestbookEntry, error) {
	x, e := scanGuestbookEntry(s.db.QueryRow(ctx, `SELECT e.id,e.owner_id,e.author_id,COALESCE(p.username,'unknown'),e.content,e.created_at,`+discoveryColumns("$2")+","+guestbookAttachment+`,(SELECT count(*) FROM guestbook_replies r WHERE r.entry_id=e.id),(SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='up'),(SELECT count(*) FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.vote='down'),COALESCE((SELECT v.vote FROM guestbook_entry_votes v WHERE v.entry_id=e.id AND v.user_id=$2),'') FROM guestbook_entries e LEFT JOIN public_profiles p ON p.user_id=e.author_id WHERE e.id=$1`+visibleReview, id, viewer))
	if errors.Is(e, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	return x, e
}
func (s *Store) guestbookReply(ctx context.Context, id, viewer string) (GuestbookReply, error) {
	var x GuestbookReply
	var uid, entry uuid.UUID
	var parent *uuid.UUID
	e := s.db.QueryRow(ctx, `SELECT r.id,r.entry_id,r.parent_id,r.author_id,COALESCE(p.username,'unknown'),r.content,r.created_at,r.updated_at,(SELECT count(*) FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.vote='up'),(SELECT count(*) FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.vote='down'),COALESCE((SELECT v.vote FROM guestbook_reply_votes v WHERE v.reply_id=r.id AND v.user_id=$2),'') FROM guestbook_replies r LEFT JOIN public_profiles p ON p.user_id=r.author_id WHERE r.id=$1`, id, viewer).Scan(&uid, &entry, &parent, &x.AuthorID, &x.AuthorUsername, &x.Content, &x.CreatedAt, &x.UpdatedAt, &x.UpvoteCount, &x.DownvoteCount, &x.UserVote)
	if parent != nil {
		v := parent.String()
		x.ParentID = &v
	}
	x.ID, x.EntryID = uid.String(), entry.String()
	if errors.Is(e, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	return x, e
}
func scanGuestbookEntry(row pgx.Row) (GuestbookEntry, error) {
	var x GuestbookEntry
	var id uuid.UUID
	e := row.Scan(&id, &x.OwnerID, &x.AuthorID, &x.AuthorUsername, &x.Content, &x.CreatedAt, &x.Discovery, &x.Review, &x.Kind, &x.Thanked, &x.Spoiler, &x.Story, &x.CommentCount, &x.UpvoteCount, &x.DownvoteCount, &x.UserVote)
	x.ID = id.String()
	return x, e
}
func scanGuestbookActivityEntry(row pgx.Row) (GuestbookActivityEntry, error) {
	var x GuestbookActivityEntry
	var id uuid.UUID
	e := row.Scan(&id, &x.OwnerID, &x.OwnerUsername, &x.AuthorID, &x.AuthorUsername, &x.Content, &x.CreatedAt, &x.Discovery, &x.Review, &x.Kind, &x.Thanked, &x.Spoiler, &x.Story, &x.CommentCount, &x.UpvoteCount, &x.DownvoteCount, &x.UserVote, &x.ViewerCanPost)
	x.ID = id.String()
	return x, e
}
func scanGuestbookReply(row pgx.Row) (GuestbookReply, error) {
	var x GuestbookReply
	var id, entry uuid.UUID
	var parent *uuid.UUID
	e := row.Scan(&id, &entry, &parent, &x.AuthorID, &x.AuthorUsername, &x.Content, &x.CreatedAt, &x.UpdatedAt, &x.UpvoteCount, &x.DownvoteCount, &x.UserVote)
	if parent != nil {
		v := parent.String()
		x.ParentID = &v
	}
	x.ID, x.EntryID = id.String(), entry.String()
	return x, e
}
func encodeGuestbookCursor(x GuestbookEntry) (string, error) {
	b, e := json.Marshal(guestbookCursor{CreatedAt: x.CreatedAt, ID: x.ID})
	return base64.RawURLEncoding.EncodeToString(b), e
}
func decodeGuestbookCursor(v string) (guestbookCursor, error) {
	var x guestbookCursor
	b, e := base64.RawURLEncoding.DecodeString(v)
	if e != nil {
		return x, e
	}
	e = json.Unmarshal(b, &x)
	if e != nil || x.ID == "" {
		return x, ErrValidation
	}
	// The id goes into a uuid-typed comparison. Without this a cursor that is
	// well-formed base64 and well-formed JSON but carries a non-uuid id
	// reached PostgreSQL and came back as a 500, which is a client error
	// dressed as a server fault.
	if _, e = uuid.Parse(x.ID); e != nil {
		return guestbookCursor{}, ErrValidation
	}
	return x, nil
}
func strconvArg(n int) string { return fmt.Sprint(n) }

type GuestbookBlock struct {
	UserID   string `json:"userId"`
	Username string `json:"username"`
}

func (s *Store) GuestbookBlocks(ctx context.Context, owner string) ([]GuestbookBlock, error) {
	rows, err := s.db.Query(ctx, `SELECT b.user_id,COALESCE(p.username,b.user_id) FROM guestbook_blocks b
 LEFT JOIN public_profiles p ON p.user_id=b.user_id WHERE b.owner_id=$1 ORDER BY 2`, owner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GuestbookBlock])
}

func (s *Store) SetGuestbookBlock(ctx context.Context, owner, user string, block bool) error {
	if owner == user || user == "" || len(user) > 128 {
		return ErrValidation
	}
	query := `DELETE FROM guestbook_blocks WHERE owner_id=$1 AND user_id=$2`
	if block {
		query = `INSERT INTO guestbook_blocks(owner_id,user_id) VALUES($1,$2) ON CONFLICT DO NOTHING`
	}
	_, err := s.db.Exec(ctx, query, owner, user)
	return err
}

func (s *Store) ThankGuestbookEntry(ctx context.Context, owner, entry, caller string, thanked bool) error {
	if owner != caller {
		return ErrForbidden
	}
	result, err := s.db.Exec(ctx, `UPDATE guestbook_entries SET thanked=$3 WHERE id=$1 AND owner_id=$2 AND author_id<>owner_id`, entry, owner, thanked)
	if err == nil && result.RowsAffected() == 0 {
		return ErrForbidden
	}
	return err
}

const countGuestbookEvent = `INSERT INTO guestbook_daily_events(event) VALUES($1)
 ON CONFLICT(day,event) DO UPDATE SET total=guestbook_daily_events.total+1`

func (s *Store) RecordGuestbookEvent(ctx context.Context, event string) error {
	if event != "invitation" && event != "story-open" && event != "continue" && event != "report-click" {
		return ErrValidation
	}
	_, err := s.db.Exec(ctx, countGuestbookEvent, event)
	return err
}
