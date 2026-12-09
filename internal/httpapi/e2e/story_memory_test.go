package e2e

import (
	"net/http"
	"strings"
	"testing"
)

func memoryEntry(id, section, text, origin string) map[string]any {
	return map[string]any{"id": id, "section": section, "text": text, "origin": origin}
}

func TestStoryMemory(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Memory test")["id"].(string)
	path := "/v1/stories/" + storyID + "/memory"
	const a = "8f6d7c3e-1b2a-4c5d-9e8f-0a1b2c3d4e5f"
	const b = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"

	empty := get(t, path, alice).expect(http.StatusOK)
	if empty.json()["revision"] != float64(0) || len(empty.json()["entries"].([]any)) != 0 {
		t.Fatalf("unexpected empty memory: %s", empty.Body)
	}
	if empty.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("memory must not be cached")
	}
	get(t, path, bob).expect(http.StatusNotFound)

	first := map[string]any{"entries": []any{memoryEntry(a, "rules", "  Mara never swears. ", "writer")}}
	call(t, "PUT", path, bob, first, ifMatch(0)).expect(http.StatusNotFound)
	call(t, "PUT", path, alice, first).expect(http.StatusPreconditionRequired)
	saved := call(t, "PUT", path, alice, first, ifMatch(0)).expect(http.StatusOK).json()
	entry := saved["entries"].([]any)[0].(map[string]any)
	if saved["revision"] != float64(1) || entry["text"] != "Mara never swears." || entry["revision"] != float64(1) {
		t.Fatalf("unexpected first save: %v", saved)
	}
	call(t, "PUT", path, alice, first, ifMatch(0)).expect(http.StatusConflict)

	// An unchanged entry keeps its revision; a new or edited one takes the
	// document revision of the save.
	second := map[string]any{"entries": []any{
		memoryEntry(a, "rules", "Mara never swears.", "writer"),
		memoryEntry(b, "world", "The river runs north.", "assistant"),
	}}
	saved = call(t, "PUT", path, alice, second, ifMatch(1)).expect(http.StatusOK).json()
	entries := saved["entries"].([]any)
	if entries[0].(map[string]any)["revision"] != float64(1) || entries[1].(map[string]any)["revision"] != float64(2) {
		t.Fatalf("unexpected entry revisions: %v", entries)
	}
	third := map[string]any{"entries": []any{
		memoryEntry(a, "style", "Mara never swears.", "writer"),
		memoryEntry(b, "world", "The river runs north.", "assistant"),
	}}
	saved = call(t, "PUT", path, alice, third, ifMatch(2)).expect(http.StatusOK).json()
	if saved["entries"].([]any)[0].(map[string]any)["revision"] != float64(3) {
		t.Fatalf("a section change must bump the entry: %v", saved)
	}

	for name, bad := range map[string]map[string]any{
		"origin change": {"entries": []any{memoryEntry(a, "style", "Mara never swears.", "assistant")}},
		"bad section":   {"entries": []any{memoryEntry(a, "plot", "x", "writer")}},
		"empty text":    {"entries": []any{memoryEntry(a, "rules", "   ", "writer")}},
		"long text":     {"entries": []any{memoryEntry(a, "rules", strings.Repeat("x", 501), "writer")}},
		"bad id":        {"entries": []any{memoryEntry("nope", "rules", "x", "writer")}},
		"duplicate id":  {"entries": []any{memoryEntry(a, "rules", "x", "writer"), memoryEntry(a, "rules", "y", "writer")}},
		"bad origin":    {"entries": []any{memoryEntry(b, "rules", "x", "agent")}},
		"null entries":  {"entries": nil},
	} {
		if r := call(t, "PUT", path, alice, bad, ifMatch(3)); r.Status != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422 (%s)", name, r.Status, r.Body)
		}
	}

	// Twelve entries of 500 characters pass the per-entry cap but not the total.
	var many []any
	for i := 0; i < 13; i++ {
		id := "00000000-0000-4000-8000-0000000000" + string(rune('a'+i/10)) + string(rune('0'+i%10))
		many = append(many, memoryEntry(id, "notes", strings.Repeat("y", 500), "writer"))
	}
	call(t, "PUT", path, alice, map[string]any{"entries": many}, ifMatch(3)).expect(http.StatusUnprocessableEntity)

	// The assistant reads memory as the writer; it cannot write it.
	service := serviceHeaders(testServiceToken, alice)
	call(t, "GET", path, "", nil, service).expect(http.StatusOK)
	write := serviceHeaders(testServiceToken, alice)
	write["If-Match"] = "3"
	call(t, "PUT", path, "", map[string]any{"entries": []any{}}, write).expect(http.StatusForbidden)

	cleared := call(t, "PUT", path, alice, map[string]any{"entries": []any{}}, ifMatch(3)).expect(http.StatusOK).json()
	if cleared["revision"] != float64(4) || len(cleared["entries"].([]any)) != 0 {
		t.Fatalf("clearing memory failed: %v", cleared)
	}

	// An ID deleted and saved again must not repeat an earlier (id, revision)
	// pair, or a proposal bound to the old entry would pass its staleness check.
	readded := call(t, "PUT", path, alice, map[string]any{"entries": []any{memoryEntry(b, "world", "Different text.", "writer")}}, ifMatch(4)).
		expect(http.StatusOK).json()
	if got := readded["entries"].([]any)[0].(map[string]any)["revision"]; got != float64(5) {
		t.Fatalf("re-added entry revision = %v, want 5", got)
	}
}
