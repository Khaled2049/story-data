package e2e

import (
	"net/http"
	"strings"
	"testing"
)

func TestAssistantCheckpointsAndTruncate(t *testing.T) {
	reset(t)
	story := newStory(t, alice, "Checkpoints")
	base := "/v1/stories/" + story["id"].(string) + "/assistant-threads"
	thread := call(t, http.MethodPost, base, alice, map[string]any{}).expect(http.StatusCreated).json()
	tb := base + "/" + thread["id"].(string)
	for _, key := range []string{"u1", "a1", "u2", "a2"} {
		role := "user"
		if key[0] == 'a' {
			role = "assistant"
		}
		call(t, http.MethodPost, tb+"/messages", alice, map[string]any{
			"role": role, "idempotencyKey": key,
			"parts": []map[string]any{{"type": "text", "text": key}},
		}).expect(http.StatusCreated)
	}
	item := map[string]any{"kind": "character", "op": "update", "entityId": "c1", "label": "Mina",
		"before": map[string]any{"name": "Mina"}, "afterRevision": 2}
	body := map[string]any{"messageKey": "a1", "approvalId": "approval-1", "items": []any{item}}
	first := call(t, http.MethodPost, tb+"/checkpoints", alice, body).expect(http.StatusCreated).json()
	// Retrying the same approval returns the first record.
	if again := call(t, http.MethodPost, tb+"/checkpoints", alice, body).expect(http.StatusOK).json(); again["id"] != first["id"] {
		t.Fatalf("replay = %v", again)
	}
	second := call(t, http.MethodPost, tb+"/checkpoints", alice, map[string]any{"messageKey": "a2", "approvalId": "approval-2",
		"items": []any{map[string]any{"kind": "character", "op": "create", "entityId": "c2", "label": "Tobias", "afterRevision": 1}}}).
		expect(http.StatusCreated).json()
	for _, bad := range []map[string]any{
		{"kind": "story", "op": "update", "entityId": "x", "label": "x", "before": map[string]any{}, "afterRevision": 1},
		{"kind": "place", "op": "update", "entityId": "x", "label": "x", "afterRevision": 1},
		{"kind": "place", "op": "create", "entityId": "x", "label": "x", "before": map[string]any{}, "afterRevision": 1},
		{"kind": "event", "op": "create", "entityId": "x", "label": "x", "afterRevision": 1},
	} {
		call(t, http.MethodPost, tb+"/checkpoints", alice, map[string]any{"messageKey": "a1", "approvalId": "bad", "items": []any{bad}}).
			expect(http.StatusUnprocessableEntity)
	}
	get(t, tb+"/checkpoints", bob).expect(http.StatusNotFound)
	// A checkpoint must belong to a stored message, so one posted after a
	// truncate removed its message is refused instead of left orphaned.
	call(t, http.MethodPost, tb+"/checkpoints", alice, map[string]any{"messageKey": "gone", "approvalId": "orphan", "items": []any{item}}).
		expect(http.StatusNotFound)

	// Limits count characters, as the database does: 200 CJK characters fit.
	cjk := strings.Repeat("章", 200)
	pair := call(t, http.MethodPost, tb+"/checkpoints", alice, map[string]any{"messageKey": "a1", "approvalId": cjk, "items": []any{
		map[string]any{"kind": "chapter", "op": "update", "entityId": "ch1", "label": cjk, "before": map[string]any{"html": "<p>x</p>"}, "afterRevision": 3},
		map[string]any{"kind": "place", "op": "create", "entityId": "p1", "label": "Harbor", "afterRevision": 1},
	}}).expect(http.StatusCreated).json()
	call(t, http.MethodPost, tb+"/checkpoints", alice, map[string]any{"messageKey": "a1", "approvalId": "long", "items": []any{
		map[string]any{"kind": "place", "op": "create", "entityId": "p1", "label": cjk + "章", "afterRevision": 1},
	}}).expect(http.StatusUnprocessableEntity)

	// A rewind needs exactly one result per item before it can settle.
	pairRewind := tb + "/checkpoints/" + pair["id"].(string) + "/rewind"
	for _, bad := range [][]any{
		{map[string]any{"index": 0, "status": "restored"}},
		{map[string]any{"index": 0, "status": "restored"}, map[string]any{"index": 0, "status": "restored"}},
		{map[string]any{"index": 0, "status": "restored"}, map[string]any{"index": 7, "status": "restored"}},
		{map[string]any{"index": 0, "status": "restored"}, map[string]any{"index": 1, "status": "restored"}, map[string]any{"index": 2, "status": "restored"}},
	} {
		call(t, http.MethodPost, pairRewind, alice, map[string]any{"results": bad}).expect(http.StatusUnprocessableEntity)
	}
	call(t, http.MethodPost, pairRewind, alice, map[string]any{"results": []any{
		map[string]any{"index": 1, "status": "gone"}, map[string]any{"index": 0, "status": "restored"},
	}}).expect(http.StatusOK)

	rewind := tb + "/checkpoints/" + first["id"].(string) + "/rewind"
	results := map[string]any{"results": []any{map[string]any{"index": 0, "status": "restored"}}}
	done := call(t, http.MethodPost, rewind, alice, results).expect(http.StatusOK).json()
	if done["rewoundAt"] == nil {
		t.Fatalf("rewound = %v", done)
	}
	call(t, http.MethodPost, rewind, alice, results).expect(http.StatusConflict)

	// a2's change is still in the story, so its turn cannot be cut yet.
	call(t, http.MethodPost, tb+"/truncate", alice, map[string]any{"fromMessageKey": "u2"}).expect(http.StatusConflict)

	// A failed item leaves the checkpoint open for a retry, which settles it.
	rewind2 := tb + "/checkpoints/" + second["id"].(string) + "/rewind"
	failed := call(t, http.MethodPost, rewind2, alice, map[string]any{"results": []any{map[string]any{"index": 0, "status": "failed"}}}).
		expect(http.StatusOK).json()
	if failed["rewoundAt"] != nil {
		t.Fatalf("failed rewind settled the checkpoint: %v", failed)
	}
	call(t, http.MethodPost, tb+"/truncate", alice, map[string]any{"fromMessageKey": "u2"}).expect(http.StatusConflict)
	call(t, http.MethodPost, rewind2, alice, map[string]any{"results": []any{map[string]any{"index": 0, "status": "restored"}}}).
		expect(http.StatusOK)

	// Cutting back to u2 removes it, a2 and a2's checkpoint; a1's stays.
	call(t, http.MethodPost, tb+"/truncate", alice, map[string]any{"fromMessageKey": "u2"}).expect(http.StatusOK)
	if n := len(get(t, tb+"/messages", alice).expect(http.StatusOK).json()["messages"].([]any)); n != 2 {
		t.Fatalf("messages after truncate = %d", n)
	}
	call(t, http.MethodPost, tb+"/truncate", alice, map[string]any{"fromMessageKey": "nope"}).expect(http.StatusNotFound)
	call(t, http.MethodPost, tb+"/truncate", bob, map[string]any{"fromMessageKey": "u1"}).expect(http.StatusNotFound)
}

func TestAssistantThreadSummary(t *testing.T) {
	reset(t)
	story := newStory(t, alice, "Compact")
	base := "/v1/stories/" + story["id"].(string) + "/assistant-threads"
	thread := call(t, http.MethodPost, base, alice, map[string]any{}).expect(http.StatusCreated).json()
	tb := base + "/" + thread["id"].(string)
	post := func(key string) map[string]any {
		role := "user"
		if key[0] == 'a' {
			role = "assistant"
		}
		return call(t, http.MethodPost, tb+"/messages", alice, map[string]any{
			"role": role, "idempotencyKey": key,
			"parts": []map[string]any{{"type": "text", "text": key}},
		}).expect(http.StatusCreated).json()
	}
	for _, key := range []string{"u1", "a1", "u2", "a2"} {
		post(key)
	}
	generation := 0
	summary := func(text string, through int) response {
		return call(t, http.MethodPut, tb+"/summary", alice, map[string]any{"summary": text, "throughSequence": through, "historyGeneration": generation})
	}
	summary("", 2).expect(http.StatusUnprocessableEntity)
	call(t, http.MethodPut, tb+"/summary", alice, map[string]any{"summary": "No generation.", "throughSequence": 2}).expect(http.StatusUnprocessableEntity)
	summary("Too far.", 5).expect(http.StatusConflict)
	set := summary("Mina wants the lamp lit.", 2).expect(http.StatusOK).json()
	if set["summary"] != "Mina wants the lamp lit." || set["summaryThrough"].(float64) != 2 || set["revision"] != thread["revision"] {
		t.Fatalf("summary = %v", set)
	}
	summary("Older.", 1).expect(http.StatusConflict)
	call(t, http.MethodPut, tb+"/summary", bob, map[string]any{"summary": "x", "throughSequence": 2, "historyGeneration": 0}).expect(http.StatusNotFound)

	// Truncating below the summary drops it and reuses the sequence numbers.
	summary("Through a2.", 4).expect(http.StatusOK)
	cut := call(t, http.MethodPost, tb+"/truncate", alice, map[string]any{"fromMessageKey": "u2"}).expect(http.StatusOK).json()
	if cut["summary"] != nil || cut["summaryThrough"] != nil {
		t.Fatalf("summary survived truncate: %v", cut)
	}
	if cut["historyGeneration"].(float64) != 1 {
		t.Fatalf("historyGeneration after truncate = %v, want 1", cut["historyGeneration"])
	}
	if seq := post("u3")["sequence"].(float64); seq != 3 {
		t.Fatalf("sequence after truncate = %v, want 3", seq)
	}
	post("a3")

	// A summary of the deleted u2/a2, read before the truncate, lands now:
	// the replacements reuse sequences 3 and 4, but the generation moved.
	summary("Of the deleted branch.", 4).expect(http.StatusConflict)
	generation = 1
	summary("Of u3 and a3.", 4).expect(http.StatusOK)
}
