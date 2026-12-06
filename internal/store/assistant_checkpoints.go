package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// KEEP IN SYNC with the frontend's checkpoint recorder.
const (
	assistantCheckpointItemLimit  = 10
	assistantCheckpointItemsBytes = 512 << 10
	assistantCheckpointKeyChars   = 200
)

var assistantCheckpointKinds = map[string]bool{
	"chapter": true, "character": true, "place": true, "plot": true, "event": true, "memory": true,
}

// AssistantCheckpointItem is one record a turn changed. Before is the record as
// it was (null for a create); it is the browser's to interpret on rewind.
type AssistantCheckpointItem struct {
	Kind          string          `json:"kind"`
	Op            string          `json:"op"`
	EntityID      string          `json:"entityId"`
	PlotLineID    string          `json:"plotLineId,omitempty"`
	Label         string          `json:"label"`
	Before        json.RawMessage `json:"before"`
	AfterRevision int64           `json:"afterRevision"`
}

type AssistantCheckpointResult struct {
	Index  int    `json:"index"`
	Status string `json:"status"`
}

type AssistantCheckpoint struct {
	ID            string                      `json:"id"`
	ThreadID      string                      `json:"threadId"`
	MessageKey    string                      `json:"messageKey"`
	ApprovalID    string                      `json:"approvalId"`
	Items         []AssistantCheckpointItem   `json:"items"`
	CreatedAt     time.Time                   `json:"createdAt"`
	RewoundAt     *time.Time                  `json:"rewoundAt,omitempty"`
	RewindResults []AssistantCheckpointResult `json:"rewindResults,omitempty"`
}

type AssistantCheckpointInput struct {
	MessageKey string                    `json:"messageKey"`
	ApprovalID string                    `json:"approvalId"`
	Items      []AssistantCheckpointItem `json:"items"`
}

type AssistantCheckpointRewind struct {
	Results []AssistantCheckpointResult `json:"results"`
}

type AssistantThreadTruncate struct {
	FromMessageKey string `json:"fromMessageKey"`
}

var assistantRewindStatuses = map[string]bool{"restored": true, "conflict": true, "failed": true, "gone": true}

func validCheckpointKey(x string) bool {
	return x != "" && len(x) <= assistantCheckpointKeyChars
}

func validAssistantCheckpoint(in AssistantCheckpointInput) ([]byte, bool) {
	if !validCheckpointKey(in.MessageKey) || !validCheckpointKey(in.ApprovalID) {
		return nil, false
	}
	if len(in.Items) == 0 || len(in.Items) > assistantCheckpointItemLimit {
		return nil, false
	}
	for _, item := range in.Items {
		isNull := len(item.Before) == 0 || string(item.Before) == "null"
		if !assistantCheckpointKinds[item.Kind] || item.AfterRevision < 1 ||
			item.EntityID == "" || len(item.EntityID) > 128 || len(item.PlotLineID) > 128 ||
			strings.TrimSpace(item.Label) == "" || len(item.Label) > 200 {
			return nil, false
		}
		// A create had no prior record; an update must carry it as an object.
		switch item.Op {
		case "create":
			if !isNull {
				return nil, false
			}
		case "update":
			if isNull || item.Before[0] != '{' {
				return nil, false
			}
		default:
			return nil, false
		}
		if item.Kind == "event" && item.PlotLineID == "" {
			return nil, false
		}
	}
	raw, err := json.Marshal(in.Items)
	if err != nil || len(raw) > assistantCheckpointItemsBytes {
		return nil, false
	}
	return raw, true
}

const assistantCheckpointSelect = `SELECT c.id,c.thread_id,c.message_key,c.approval_id,c.items,c.created_at,c.rewound_at,c.rewind_results
  FROM assistant_checkpoints c JOIN assistant_threads t ON t.id=c.thread_id JOIN stories s ON s.id=t.story_id`

func scanAssistantCheckpoint(row pgx.Row) (AssistantCheckpoint, error) {
	var x AssistantCheckpoint
	var id, threadID uuid.UUID
	var items, results []byte
	if err := row.Scan(&id, &threadID, &x.MessageKey, &x.ApprovalID, &items, &x.CreatedAt, &x.RewoundAt, &results); err != nil {
		return x, err
	}
	x.ID, x.ThreadID = id.String(), threadID.String()
	if err := json.Unmarshal(items, &x.Items); err != nil {
		return x, err
	}
	if len(results) > 0 {
		if err := json.Unmarshal(results, &x.RewindResults); err != nil {
			return x, err
		}
	}
	return x, nil
}

// CreateAssistantCheckpoint is idempotent per approval: a retried record
// returns the first one instead of storing the turn twice.
func (s *Store) CreateAssistantCheckpoint(ctx context.Context, storyID, threadID, owner string, in AssistantCheckpointInput) (AssistantCheckpoint, bool, error) {
	items, ok := validAssistantCheckpoint(in)
	if !ok {
		return AssistantCheckpoint{}, false, ErrValidation
	}
	id := uuid.New()
	tag, err := s.db.Exec(ctx, `INSERT INTO assistant_checkpoints (id,thread_id,message_key,approval_id,items)
  SELECT $1,t.id,$2,$3,$4 FROM assistant_threads t JOIN stories s ON s.id=t.story_id
  WHERE t.id=$5 AND t.story_id=$6 AND s.owner_id=$7
  ON CONFLICT (thread_id,approval_id) DO NOTHING`, id, in.MessageKey, in.ApprovalID, items, threadID, storyID, owner)
	if err != nil {
		return AssistantCheckpoint{}, false, err
	}
	x, err := scanAssistantCheckpoint(s.db.QueryRow(ctx, assistantCheckpointSelect+`
  WHERE c.thread_id=$1 AND c.approval_id=$2 AND t.story_id=$3 AND s.owner_id=$4`, threadID, in.ApprovalID, storyID, owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return AssistantCheckpoint{}, false, ErrNotFound
	}
	return x, tag.RowsAffected() == 1, err
}

func (s *Store) ListAssistantCheckpoints(ctx context.Context, storyID, threadID, owner string) ([]AssistantCheckpoint, error) {
	if _, err := s.GetAssistantThread(ctx, storyID, threadID, owner); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, assistantCheckpointSelect+`
  WHERE c.thread_id=$1 AND t.story_id=$2 AND s.owner_id=$3 ORDER BY c.created_at,c.id`, threadID, storyID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssistantCheckpoint{}
	for rows.Next() {
		x, err := scanAssistantCheckpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// RewindAssistantCheckpoint records what a rewind did, item by item. Results
// replace any earlier ones, so the browser sends every item's status. Once
// settled it is final: a second rewind of the same turn would undo the
// writer's later work. A checkpoint with a failed item stays open, so the
// failed item can be retried and truncation keeps it.
func (s *Store) RewindAssistantCheckpoint(ctx context.Context, storyID, threadID, checkpointID, owner string, in AssistantCheckpointRewind) (AssistantCheckpoint, error) {
	if len(in.Results) == 0 || len(in.Results) > assistantCheckpointItemLimit {
		return AssistantCheckpoint{}, ErrValidation
	}
	for _, r := range in.Results {
		if r.Index < 0 || r.Index >= assistantCheckpointItemLimit || !assistantRewindStatuses[r.Status] {
			return AssistantCheckpoint{}, ErrValidation
		}
	}
	settled := true
	for _, r := range in.Results {
		if r.Status == "failed" {
			settled = false
		}
	}
	results, _ := json.Marshal(in.Results)
	tag, err := s.db.Exec(ctx, `UPDATE assistant_checkpoints c
  SET rewound_at=CASE WHEN $6 THEN now() END,rewind_results=$1
  FROM assistant_threads t JOIN stories s ON s.id=t.story_id
  WHERE c.id=$2 AND c.thread_id=$3 AND t.id=c.thread_id AND t.story_id=$4 AND s.owner_id=$5 AND c.rewound_at IS NULL`,
		results, checkpointID, threadID, storyID, owner, settled)
	if err != nil {
		return AssistantCheckpoint{}, err
	}
	x, err := scanAssistantCheckpoint(s.db.QueryRow(ctx, assistantCheckpointSelect+`
  WHERE c.id=$1 AND c.thread_id=$2 AND t.story_id=$3 AND s.owner_id=$4`, checkpointID, threadID, storyID, owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return AssistantCheckpoint{}, ErrNotFound
	}
	if err == nil && tag.RowsAffected() == 0 {
		return x, ErrConflict
	}
	return x, err
}

// TruncateAssistantThread deletes the message with this key and every later
// one, with their checkpoints, so the writer can retry from that point. It
// refuses while any of those checkpoints is not yet rewound, on any reply
// branch: deleting it would leave its change in the story with no record left
// to undo it.
func (s *Store) TruncateAssistantThread(ctx context.Context, storyID, threadID, owner string, in AssistantThreadTruncate) (AssistantThread, error) {
	if !validCheckpointKey(in.FromMessageKey) {
		return AssistantThread{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return AssistantThread{}, err
	}
	defer tx.Rollback(ctx)
	var locked uuid.UUID
	err = tx.QueryRow(ctx, `SELECT t.id FROM assistant_threads t JOIN stories s ON s.id=t.story_id
  WHERE t.id=$1 AND t.story_id=$2 AND s.owner_id=$3 FOR UPDATE OF t`, threadID, storyID, owner).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return AssistantThread{}, ErrNotFound
	}
	if err != nil {
		return AssistantThread{}, err
	}
	var from int64
	err = tx.QueryRow(ctx, `SELECT sequence FROM assistant_messages WHERE thread_id=$1 AND idempotency_key=$2`, threadID, in.FromMessageKey).Scan(&from)
	if errors.Is(err, pgx.ErrNoRows) {
		return AssistantThread{}, ErrNotFound
	}
	if err != nil {
		return AssistantThread{}, err
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assistant_checkpoints WHERE thread_id=$1 AND rewound_at IS NULL AND message_key IN
  (SELECT idempotency_key FROM assistant_messages WHERE thread_id=$1 AND sequence>=$2))`, threadID, from).Scan(&open); err != nil {
		return AssistantThread{}, err
	}
	if open {
		return AssistantThread{}, ErrConflict
	}
	if _, err := tx.Exec(ctx, `DELETE FROM assistant_checkpoints WHERE thread_id=$1 AND message_key IN
  (SELECT idempotency_key FROM assistant_messages WHERE thread_id=$1 AND sequence>=$2)`, threadID, from); err != nil {
		return AssistantThread{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM assistant_messages WHERE thread_id=$1 AND sequence>=$2`, threadID, from); err != nil {
		return AssistantThread{}, err
	}
	// Sequences stay contiguous, which the agents' history window relies on;
	// a summary covering a deleted message is dropped with it.
	// The generation moves so a /compact that read the deleted messages
	// cannot save its summary over the replacements that reuse their numbers.
	if _, err := tx.Exec(ctx, `UPDATE assistant_threads SET revision=revision+1,updated_at=now(),next_message_sequence=$2,
  history_generation=history_generation+1,
  summary=CASE WHEN summary_through>=$2 THEN NULL ELSE summary END,
  summary_through=CASE WHEN summary_through>=$2 THEN NULL ELSE summary_through END
  WHERE id=$1`, threadID, from); err != nil {
		return AssistantThread{}, err
	}
	x, err := scanAssistantThread(tx.QueryRow(ctx, assistantThreadSelect+` WHERE t.id=$1`, threadID))
	if err != nil {
		return AssistantThread{}, err
	}
	return x, tx.Commit(ctx)
}

// MaxAssistantSummaryChars bounds a /compact summary; KEEP IN SYNC with the migration.
const MaxAssistantSummaryChars = 8000

type AssistantThreadSummary struct {
	Summary         string `json:"summary"`
	ThroughSequence int64  `json:"throughSequence"`
	// HistoryGeneration is the thread's, as read with the summarised messages.
	HistoryGeneration *int64 `json:"historyGeneration"`
}

// SetAssistantThreadSummary stores a /compact result. It leaves the revision
// alone, since the browser's own thread patches are guarded by it, and refuses
// to move the summary backwards or past the last message, or to save one whose
// messages were read before a truncation.
func (s *Store) SetAssistantThreadSummary(ctx context.Context, storyID, threadID, owner string, in AssistantThreadSummary) (AssistantThread, error) {
	in.Summary = strings.TrimSpace(in.Summary)
	if in.Summary == "" || utf8.RuneCountInString(in.Summary) > MaxAssistantSummaryChars || in.ThroughSequence <= 0 || in.HistoryGeneration == nil {
		return AssistantThread{}, ErrValidation
	}
	tag, err := s.db.Exec(ctx, `UPDATE assistant_threads t SET summary=$1,summary_through=$2
  FROM stories s WHERE s.id=t.story_id AND t.id=$3 AND t.story_id=$4 AND s.owner_id=$5
  AND $2 < t.next_message_sequence AND (t.summary_through IS NULL OR $2 >= t.summary_through)
  AND t.history_generation=$6`,
		in.Summary, in.ThroughSequence, threadID, storyID, owner, *in.HistoryGeneration)
	if err != nil {
		return AssistantThread{}, err
	}
	thread, err := s.GetAssistantThread(ctx, storyID, threadID, owner)
	if err != nil {
		return AssistantThread{}, err
	}
	if tag.RowsAffected() == 0 {
		return AssistantThread{}, ErrConflict
	}
	return thread, nil
}
