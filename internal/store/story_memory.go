package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// KEEP IN SYNC with the agents' prompt budget and the frontend memory page.
const (
	storyMemoryEntryLimit = 50
	storyMemoryEntryChars = 500
	storyMemoryTotalChars = 6000
)

var storyMemorySections = map[string]bool{"rules": true, "world": true, "timeline": true, "style": true, "notes": true}

type StoryMemoryEntry struct {
	ID      string `json:"id"`
	Section string `json:"section"`
	Text    string `json:"text"`
	Origin  string `json:"origin"`
	// Server-assigned: the document revision of the save that last changed the
	// entry's text or section, so an approved assistant proposal can tell its
	// target moved. It never repeats for an ID, even one deleted and re-added.
	Revision int64 `json:"revision"`
}

type StoryMemoryInput struct {
	Entries []StoryMemoryEntry `json:"entries"`
}

// Revision zero means no memory has been saved. The first save uses If-Match: 0.
type StoryMemory struct {
	StoryID   string             `json:"storyId"`
	Entries   []StoryMemoryEntry `json:"entries"`
	Revision  int64              `json:"revision"`
	UpdatedAt *time.Time         `json:"updatedAt,omitempty"`
}

func scanStoryMemory(row pgx.Row, storyID string) (StoryMemory, error) {
	x := StoryMemory{StoryID: storyID, Entries: []StoryMemoryEntry{}}
	var raw []byte
	if err := row.Scan(&raw, &x.Revision, &x.UpdatedAt); err != nil {
		return x, err
	}
	err := json.Unmarshal(raw, &x.Entries)
	if x.Entries == nil {
		x.Entries = []StoryMemoryEntry{}
	}
	return x, err
}

func (s *Store) GetStoryMemory(ctx context.Context, storyID, owner string) (StoryMemory, error) {
	if err := s.requireOwnedAssistantStory(ctx, storyID, owner); err != nil {
		return StoryMemory{}, err
	}
	x, err := scanStoryMemory(s.db.QueryRow(ctx,
		`SELECT entries, revision, updated_at FROM story_memory WHERE story_id=$1`, storyID), storyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return StoryMemory{StoryID: storyID, Entries: []StoryMemoryEntry{}}, nil
	}
	return x, err
}

// validStoryMemory normalizes the entries and assigns each one's revision:
// the stored one if unchanged, otherwise next, the revision this save gives
// the document. Client-sent revisions are ignored.
func validStoryMemory(in StoryMemoryInput, stored []StoryMemoryEntry, next int64) ([]StoryMemoryEntry, error) {
	if in.Entries == nil || len(in.Entries) > storyMemoryEntryLimit {
		return nil, sentinelErrf(ErrValidation, "memory must be a list of at most %d entries", storyMemoryEntryLimit)
	}
	known := make(map[string]StoryMemoryEntry, len(stored))
	for _, entry := range stored {
		known[entry.ID] = entry
	}
	seen := make(map[string]bool, len(in.Entries))
	out := make([]StoryMemoryEntry, 0, len(in.Entries))
	total := 0
	for _, entry := range in.Entries {
		parsed, err := uuid.Parse(entry.ID)
		if err != nil || seen[parsed.String()] {
			return nil, sentinelErrf(ErrValidation, "each memory entry needs a distinct UUID")
		}
		entry.ID = parsed.String()
		seen[entry.ID] = true
		if !storyMemorySections[entry.Section] {
			return nil, sentinelErrf(ErrValidation, "invalid memory section")
		}
		entry.Text = strings.TrimSpace(entry.Text)
		length := len([]rune(entry.Text))
		if length == 0 || length > storyMemoryEntryChars {
			return nil, sentinelErrf(ErrValidation, "each memory entry must contain 1 to %d characters", storyMemoryEntryChars)
		}
		total += length
		if previous, found := known[entry.ID]; found {
			if entry.Origin != previous.Origin {
				return nil, sentinelErrf(ErrValidation, "memory entry origin cannot change")
			}
			entry.Revision = previous.Revision
			if entry.Text != previous.Text || entry.Section != previous.Section {
				entry.Revision = next
			}
		} else {
			if entry.Origin != "writer" && entry.Origin != "assistant" {
				return nil, sentinelErrf(ErrValidation, "invalid memory entry origin")
			}
			entry.Revision = next
		}
		out = append(out, entry)
	}
	if total > storyMemoryTotalChars {
		return nil, sentinelErrf(ErrValidation, "story memory is limited to %d characters", storyMemoryTotalChars)
	}
	return out, nil
}

func (s *Store) PutStoryMemory(ctx context.Context, storyID, owner string, revision int64, in StoryMemoryInput) (StoryMemory, error) {
	if revision < 0 {
		return StoryMemory{}, ErrValidation
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return StoryMemory{}, err
	}
	defer tx.Rollback(ctx)
	// Locking the story serializes the first save, which has no row to lock.
	if err = s.lockVoiceStory(ctx, tx, storyID, owner); err != nil {
		return StoryMemory{}, err
	}
	before, err := scanStoryMemory(tx.QueryRow(ctx,
		`SELECT entries, revision, updated_at FROM story_memory WHERE story_id=$1 FOR UPDATE`, storyID), storyID)
	if errors.Is(err, pgx.ErrNoRows) {
		before, err = StoryMemory{StoryID: storyID, Entries: []StoryMemoryEntry{}}, nil
	}
	if err != nil {
		return StoryMemory{}, err
	}
	if before.Revision != revision {
		return StoryMemory{}, ErrConflict
	}
	entries, err := validStoryMemory(in, before.Entries, before.Revision+1)
	if err != nil {
		return StoryMemory{}, err
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return StoryMemory{}, err
	}
	after, err := scanStoryMemory(tx.QueryRow(ctx, `INSERT INTO story_memory (story_id, entries) VALUES ($1, $2::jsonb)
		ON CONFLICT (story_id) DO UPDATE SET entries=EXCLUDED.entries, revision=story_memory.revision+1, updated_at=now()
		RETURNING entries, revision, updated_at`, storyID, raw), storyID)
	if err != nil {
		return StoryMemory{}, err
	}
	return after, tx.Commit(ctx)
}
