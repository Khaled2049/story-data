package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Per-field ceilings bound one record. These bound what a whole collection can
// add up to. The owner's lists return a story's records in one response, so a
// collection's size is also the memory one request can make an instance hold.
const (
	maxListBytes = 4 << 20
	// Whole chapters are bigger than notes, and CJK text takes three bytes a
	// character, so a story's chapters get more room.
	maxChapterBytesPerStory = 8 << 20

	maxChapterContentChars = 100_000
	maxChapterSummaryChars = 8000
	maxEventsPerStory      = 1000

	maxAssistantThreadsPerStory      = 100
	maxAssistantMessagesPerThread    = 2000
	maxAssistantCheckpointsPerThread = 200
	// Measured compressed, as stored, so appending never decompresses a thread.
	maxAssistantMessageBytesPerThread = 20 << 20
)

// collectionBudget is the most rows and bytes one parent may hold. query takes
// the parent's id and returns both. Rows that carry little text of their own
// still cost a JSON object each, which the constants added in it stand for.
type collectionBudget struct {
	what     string
	query    string
	maxRows  int64
	maxBytes int64
}

var (
	characterBudget = collectionBudget{"characters", `SELECT
  (SELECT count(*) FROM characters WHERE story_id=$1),
  (SELECT COALESCE(sum(octet_length(c::text)),0) FROM characters c WHERE c.story_id=$1) +
  (SELECT COALESCE(sum(octet_length(r::text)+octet_length(o.name)+100),0) FROM character_relationships r
     JOIN characters c ON c.id=r.character_id JOIN characters o ON o.id=r.related_character_id WHERE c.story_id=$1)`,
		maxEntitiesPerStory, maxListBytes}
	placeBudget = collectionBudget{"places", `SELECT count(*), COALESCE(sum(octet_length(p::text)),0)
  FROM places p WHERE p.story_id=$1`,
		maxEntitiesPerStory, maxListBytes}
	plotBudget = collectionBudget{"plot lines", `SELECT
  (SELECT count(*) FROM plot_lines WHERE story_id=$1),
  (SELECT COALESCE(sum(octet_length(l::text)),0) FROM plot_lines l WHERE l.story_id=$1)`,
		maxEntitiesPerStory, maxListBytes}
	eventBudget = collectionBudget{"plot events", `SELECT
  (SELECT count(*) FROM plot_events e JOIN plot_lines l ON l.id=e.plot_line_id WHERE l.story_id=$1),
  (SELECT COALESCE(sum(octet_length(e::text)+200),0) FROM plot_events e JOIN plot_lines l ON l.id=e.plot_line_id WHERE l.story_id=$1) +
  (SELECT count(*)*40 FROM plot_event_characters pc JOIN plot_events e ON e.id=pc.plot_event_id
     JOIN plot_lines l ON l.id=e.plot_line_id WHERE l.story_id=$1)`,
		maxEventsPerStory, maxListBytes}
	chapterBudget = collectionBudget{"chapters", `SELECT count(*), COALESCE(sum(octet_length(content)),0)
  FROM chapters WHERE story_id=$1`,
		chapterLimit, maxChapterBytesPerStory}
	threadBudget = collectionBudget{"assistant conversations", `SELECT count(*), 0::bigint
  FROM assistant_threads WHERE story_id=$1`,
		maxAssistantThreadsPerStory, 0}
	messageBudget = collectionBudget{"messages", `SELECT count(*), COALESCE(sum(pg_column_size(parts)+pg_column_size(metadata)),0)::bigint
  FROM assistant_messages WHERE thread_id=$1`,
		maxAssistantMessagesPerThread, maxAssistantMessageBytesPerThread}
	checkpointBudget = collectionBudget{"rewind points", `SELECT count(*), COALESCE(sum(octet_length(items::text)),0)
  FROM assistant_checkpoints WHERE thread_id=$1`,
		maxAssistantCheckpointsPerThread, maxListBytes}
)

// within reports ErrLimit when a write has taken its collection past the
// budget. Call it after the write and before the commit, in a transaction that
// locked the parent row first: the lock makes a concurrent writer wait, and
// the count then sees what that writer committed.
func (b collectionBudget) within(ctx context.Context, tx pgx.Tx, parentID string) error {
	var rows, bytes int64
	if err := tx.QueryRow(ctx, b.query, parentID).Scan(&rows, &bytes); err != nil {
		return err
	}
	if rows > b.maxRows {
		return limitErrf("limit reached: at most %d %s", b.maxRows, b.what)
	}
	if bytes > b.maxBytes {
		return limitErrf("limit reached: these %s hold too much text; shorten or delete some to add more", b.what)
	}
	return nil
}
