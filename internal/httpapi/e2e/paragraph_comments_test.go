package e2e

// Paragraph comments: story comments anchored to one paragraph of a released
// chapter, matched against the chapter's current text on every read.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

const threeParagraphs = "<p>The ship came in.</p><h2>Interlude</h2><p>Nobody spoke.</p><p>The tide turned.</p>"

// paragraphFixture is a published story by alice with one released chapter
// holding threeParagraphs. It returns the story id and the chapter.
func paragraphFixture(t *testing.T) (string, map[string]any) {
	t.Helper()
	storyID := newPublishedStory(t, alice, "Anchored")["id"].(string)
	chapter := call(t, "POST", "/v1/stories/"+storyID+"/chapters", alice, map[string]any{
		"title": "One", "content": threeParagraphs, "position": 1,
	}).expect(http.StatusCreated).json()
	return storyID, releaseChapter(t, alice, chapter)
}

func paragraphPaths(storyID string, chapter map[string]any) (write, read string) {
	write = fmt.Sprintf("/v1/stories/%s/chapters/%s/paragraph-comments", storyID, chapter["id"])
	read = fmt.Sprintf("/v1/public/stories/%s/chapters/%s/paragraph-comments", storyID, chapter["id"])
	return write, read
}

func summaryOf(t *testing.T, read string) (map[int]map[string]any, float64) {
	t.Helper()
	body := get(t, read+"/summary", "").expect(http.StatusOK).json()
	out := map[int]map[string]any{}
	for _, raw := range body["paragraphs"].([]any) {
		p := raw.(map[string]any)
		out[int(p["index"].(float64))] = p
	}
	return out, body["detachedCount"].(float64)
}

func editChapter(t *testing.T, storyID string, chapter map[string]any, content string) map[string]any {
	t.Helper()
	path := fmt.Sprintf("/v1/stories/%s/chapters/%s", storyID, chapter["id"])
	return call(t, "PATCH", path, alice, map[string]any{
		"title": chapter["title"], "content": content, "position": chapter["position"],
	}, ifMatch(int64(chapter["revision"].(float64)))).expect(http.StatusOK).json()
}

// paragraphHashOf reads a paragraph's fingerprint from the summary, as the
// reader does before starting a thread.
func paragraphHashOf(t *testing.T, read string, index int) string {
	t.Helper()
	summary, _ := summaryOf(t, read)
	return summary[index]["anchor"].(string)
}

// commented keeps the summary's paragraphs that have comments.
func commented(summary map[int]map[string]any) map[int]float64 {
	out := map[int]float64{}
	for index, p := range summary {
		if n := p["count"].(float64); n > 0 {
			out[index] = n
		}
	}
	return out
}

func TestParagraphCommentLifecycle(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)

	summary, detached := summaryOf(t, read)
	if len(summary) != 3 || len(commented(summary)) != 0 || detached != 0 {
		t.Fatalf("a new chapter should list 3 uncommented paragraphs: %v, %v", summary, detached)
	}
	// A root comment needs the anchor the reader saw.
	call(t, "POST", write, bob, map[string]any{"message": "Hi", "paragraphIndex": 1}).
		expect(http.StatusUnprocessableEntity)
	call(t, "POST", write, bob, map[string]any{"message": "Hi", "paragraphIndex": 1, "anchor": "0000000000000000"}).
		expect(http.StatusConflict)
	call(t, "POST", write, "", map[string]any{"message": "anon", "paragraphIndex": 1, "anchor": "x"}).
		expect(http.StatusUnauthorized)

	first := createWithIndex(t, write, read, bob, 1, "Who stayed silent?")
	if first["paragraphIndex"].(float64) != 1 || first["chapterId"] != chapter["id"] {
		t.Fatalf("comment = %v", first)
	}
	if first["excerpt"] != "Nobody spoke." {
		t.Errorf("excerpt = %v", first["excerpt"])
	}
	anchor := first["anchor"].(string)

	reply := call(t, "POST", write, carol, map[string]any{"message": "Everyone.", "parentId": first["id"]}).
		expect(http.StatusCreated).json()
	if reply["anchor"] != anchor || reply["paragraphIndex"].(float64) != 1 || reply["parentId"] != first["id"] {
		t.Fatalf("reply did not inherit the anchor: %v", reply)
	}

	summary, detached = summaryOf(t, read)
	if got := commented(summary); len(got) != 1 || got[1] != 2 || summary[1]["anchor"] != anchor || detached != 0 {
		t.Fatalf("summary = %v, detached %v", summary, detached)
	}
	thread := get(t, fmt.Sprintf("%s?anchor=%s&index=1", read, anchor), "").expect(http.StatusOK).list()
	if len(thread) != 2 || thread[0]["id"] != first["id"] {
		t.Fatalf("thread = %v", thread)
	}

	// Paragraph comments stay out of the story's own comment section.
	if story := get(t, publicCommentsPath(storyID), "").expect(http.StatusOK).list(); len(story) != 0 {
		t.Fatalf("story comments include paragraph comments: %v", story)
	}
	// And a story comment cannot reply into a paragraph thread.
	call(t, "POST", commentsPath(storyID), bob, map[string]any{"message": "x", "parentId": first["id"]}).
		expect(http.StatusNotFound)

	// Edit, like and delete reuse the story comment routes.
	edited := call(t, "PATCH", commentsPath(storyID)+"/"+first["id"].(string), bob,
		map[string]any{"message": "Who was silent?"}).expect(http.StatusOK).json()
	if edited["paragraphIndex"].(float64) != 1 || edited["message"] != "Who was silent?" {
		t.Fatalf("edited = %v", edited)
	}
	liked := call(t, "PUT", commentsPath(storyID)+"/"+reply["id"].(string)+"/likes", bob, nil).
		expect(http.StatusOK).json()
	if liked["likeCount"].(float64) != 1 || liked["paragraphIndex"].(float64) != 1 {
		t.Fatalf("liked = %v", liked)
	}
	// Deleting a root with a reply leaves a tombstone so the reply keeps its
	// context; deleting the reply then clears the tombstone too.
	call(t, "DELETE", commentsPath(storyID)+"/"+first["id"].(string), bob, nil).expect(http.StatusNoContent)
	if summary, _ := summaryOf(t, read); commented(summary)[1] != 1 {
		t.Fatalf("a tombstone should not count, its reply should: %v", summary)
	}
	thread = get(t, fmt.Sprintf("%s?anchor=%s&index=1", read, anchor), "").expect(http.StatusOK).list()
	if len(thread) != 2 || thread[0]["removed"] != "author" || thread[0]["message"] != "" || thread[0]["userId"] != "" {
		t.Fatalf("tombstone = %v", thread)
	}
	call(t, "DELETE", commentsPath(storyID)+"/"+reply["id"].(string), carol, nil).expect(http.StatusNoContent)
	if left := get(t, fmt.Sprintf("%s?anchor=%s&index=1", read, anchor), "").expect(http.StatusOK).list(); len(left) != 0 {
		t.Fatalf("an empty tombstone should be gone: %v", left)
	}
}

// createWithIndex starts a thread on a paragraph with the fingerprint the
// summary gives for it.
func createWithIndex(t *testing.T, write, read, uid string, index int, message string) map[string]any {
	t.Helper()
	return call(t, "POST", write, uid, map[string]any{
		"message": message, "paragraphIndex": index, "anchor": paragraphHashOf(t, read, index),
	}).expect(http.StatusCreated).json()
}

func TestParagraphCommentsFollowEditsAndDetach(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)
	onFirst := createWithIndex(t, write, read, bob, 0, "Which ship?")
	onLast := createWithIndex(t, write, read, carol, 2, "Nice turn.")

	// A paragraph inserted above moves both bubbles down by one.
	chapter = editChapter(t, storyID, chapter, "<p>Dawn.</p>"+threeParagraphs)
	summary, detached := summaryOf(t, read)
	if got := commented(summary); got[1] != 1 || got[3] != 1 || len(got) != 2 || detached != 0 {
		t.Fatalf("after insert: %v, detached %v", summary, detached)
	}

	// Rewriting a paragraph detaches its comments rather than moving them.
	chapter = editChapter(t, storyID, chapter, "<p>Dawn.</p><p>The ship came in.</p><p>Nobody spoke.</p><p>The tide went out.</p>")
	summary, detached = summaryOf(t, read)
	if got := commented(summary); len(got) != 1 || got[1] != 1 || detached != 1 {
		t.Fatalf("after rewrite: %v, detached %v", summary, detached)
	}
	lost := get(t, read+"?detached=true", "").expect(http.StatusOK).list()
	if len(lost) != 1 || lost[0]["id"] != onLast["id"] || lost[0]["paragraphIndex"] != nil || lost[0]["excerpt"] != "The tide turned." {
		t.Fatalf("detached = %v", lost)
	}
	// Replying to a detached comment keeps the thread together.
	call(t, "POST", write, bob, map[string]any{"message": "It did.", "parentId": onLast["id"]}).
		expect(http.StatusCreated)
	if _, detached = summaryOf(t, read); detached != 2 {
		t.Fatalf("a reply to a detached comment should be detached too, got %v", detached)
	}

	// Posting with a stale index follows the fingerprint; a stale fingerprint 409s.
	moved := call(t, "POST", write, dave, map[string]any{
		"message": "Still here", "paragraphIndex": 0, "anchor": onFirst["anchor"],
	}).expect(http.StatusCreated).json()
	if moved["paragraphIndex"].(float64) != 1 {
		t.Fatalf("stale index was not re-located: %v", moved)
	}
	call(t, "POST", write, dave, map[string]any{
		"message": "Gone", "paragraphIndex": 3, "anchor": onLast["anchor"],
	}).expect(http.StatusConflict)
}

func TestParagraphCommentsRepeatedParagraphsKeepTheirThreads(t *testing.T) {
	reset(t)
	storyID := newPublishedStory(t, alice, "Breaks")["id"].(string)
	chapter := call(t, "POST", "/v1/stories/"+storyID+"/chapters", alice, map[string]any{
		"title": "One", "content": "<p>A.</p><p>***</p><p>B.</p><p>***</p>", "position": 1,
	}).expect(http.StatusCreated).json()
	chapter = releaseChapter(t, alice, chapter)
	write, read := paragraphPaths(storyID, chapter)
	createWithIndex(t, write, read, bob, 1, "first break")
	second := createWithIndex(t, write, read, bob, 3, "second break")

	editChapter(t, storyID, chapter, "<p>Prologue.</p><p>A.</p><p>***</p><p>B.</p><p>***</p>")
	summary, _ := summaryOf(t, read)
	if got := commented(summary); got[2] != 1 || got[4] != 1 || len(got) != 2 {
		t.Fatalf("repeated paragraphs merged their threads: %v", summary)
	}
	thread := get(t, fmt.Sprintf("%s?anchor=%s&index=4", read, second["anchor"]), "").expect(http.StatusOK).list()
	if len(thread) != 1 || thread[0]["id"] != second["id"] {
		t.Fatalf("thread on the second break = %v", thread)
	}
}

func TestParagraphCommentsFollowTheDraftRule(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)
	comment := createWithIndex(t, write, read, bob, 0, "Seen.")
	commentPath := commentsPath(storyID) + "/" + comment["id"].(string)

	// Unreleasing hides the chapter's comments from everyone, owner included.
	unreleased := call(t, "PUT", fmt.Sprintf("/v1/stories/%s/chapters/%s/publication", storyID, chapter["id"]), alice,
		map[string]any{"published": false}, ifMatch(int64(chapter["revision"].(float64)))).expect(http.StatusOK).json()
	get(t, read+"/summary", "").expect(http.StatusNotFound)
	get(t, read+"?detached=true", alice).expect(http.StatusNotFound)
	call(t, "POST", write, bob, map[string]any{"message": "x", "parentId": comment["id"]}).expect(http.StatusNotFound)
	call(t, "PATCH", commentPath, bob, map[string]any{"message": "y"}).expect(http.StatusNotFound)
	call(t, "PUT", commentPath+"/likes", carol, nil).expect(http.StatusNotFound)
	call(t, "DELETE", commentPath, bob, nil).expect(http.StatusNotFound)

	// Releasing again brings them back, matched against the text as it is then.
	releaseChapter(t, alice, unreleased)
	if summary, _ := summaryOf(t, read); summary[0]["count"].(float64) != 1 {
		t.Fatalf("comments did not return on re-release: %v", summary)
	}

	// A draft chapter was never commentable.
	draft := newChapter(t, alice, storyID, "Draft", 2)
	draftWrite, draftRead := paragraphPaths(storyID, draft)
	get(t, draftRead+"/summary", "").expect(http.StatusNotFound)
	call(t, "POST", draftWrite, bob, map[string]any{"message": "x", "paragraphIndex": 0, "anchor": "a"}).
		expect(http.StatusNotFound)

	// Collections are [] rather than null.
	if thread := get(t, read+"?anchor=none&index=0", "").expect(http.StatusOK).list(); thread == nil || len(thread) != 0 {
		t.Fatalf("empty thread = %v", thread)
	}
	get(t, read+"?index=0", "").expect(http.StatusBadRequest)
}

func TestParagraphCommentsRefuseBannedMembers(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)
	anchor := paragraphHashOf(t, read, 0)
	call(t, "PUT", "/v1/admin/members/"+bob+"/ban", carol, map[string]any{"reason": "spam"},
		map[string]string{"X-Admin": "true"}).expect(http.StatusNoContent)
	call(t, "POST", write, bob, map[string]any{"message": "x", "paragraphIndex": 0, "anchor": anchor}).
		expect(http.StatusForbidden)
}

func TestParagraphCommentModeration(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)
	root := createWithIndex(t, write, read, bob, 0, "Abusive.")
	reply := call(t, "POST", write, carol, map[string]any{"message": "Reply.", "parentId": root["id"]}).
		expect(http.StatusCreated).json()
	rootPath := commentsPath(storyID) + "/" + root["id"].(string)

	// A stranger can't remove it; the story's owner can, leaving a tombstone.
	call(t, "DELETE", rootPath, dave, nil).expect(http.StatusForbidden)
	call(t, "DELETE", rootPath, alice, nil).expect(http.StatusNoContent)
	thread := get(t, fmt.Sprintf("%s?anchor=%s&index=0", read, root["anchor"]), "").expect(http.StatusOK).list()
	if thread[0]["removed"] != "owner" || thread[0]["message"] != "" {
		t.Fatalf("owner removal = %v", thread[0])
	}
	// A tombstone can't be edited, liked, replied to or removed again.
	call(t, "PATCH", rootPath, bob, map[string]any{"message": "back"}).expect(http.StatusNotFound)
	call(t, "PUT", rootPath+"/likes", dave, nil).expect(http.StatusNotFound)
	call(t, "POST", write, dave, map[string]any{"message": "x", "parentId": root["id"]}).expect(http.StatusNotFound)
	call(t, "DELETE", rootPath, alice, nil).expect(http.StatusNotFound)

	// Admin removal needs the role, and records the removed text.
	admin := map[string]string{"X-Admin": "true"}
	adminPath := "/v1/admin/comments/" + reply["id"].(string)
	call(t, "DELETE", adminPath, dave, nil).expect(http.StatusForbidden)
	call(t, "DELETE", adminPath, carol, nil, admin).expect(http.StatusNoContent)
	var detail map[string]any
	if err := testPool.QueryRow(context.Background(),
		`SELECT detail FROM admin_audit WHERE action='comment.remove' AND target_id=$1`, reply["id"]).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if detail["message"] != "Reply." || detail["chapterId"] != chapter["id"] {
		t.Fatalf("audit detail = %v", detail)
	}
	// With its only reply gone, the tombstone goes too.
	if left := get(t, read+"?anchor="+root["anchor"].(string)+"&index=0", "").expect(http.StatusOK).list(); len(left) != 0 {
		t.Fatalf("thread after admin removal = %v", left)
	}
}

func TestParagraphCommentsCanBeClosed(t *testing.T) {
	reset(t)
	storyID, chapter := paragraphFixture(t)
	write, read := paragraphPaths(storyID, chapter)
	root := createWithIndex(t, write, read, bob, 0, "Before closing.")

	story := get(t, "/v1/stories/"+storyID, alice).expect(http.StatusOK).json()
	if story["paragraphCommentsOpen"] != true {
		t.Fatalf("a new story should be open: %v", story["paragraphCommentsOpen"])
	}
	closed := call(t, "PATCH", "/v1/stories/"+storyID, alice, map[string]any{
		"title": story["title"], "description": story["description"], "authorName": story["authorName"],
		"tags": story["tags"], "published": true, "paragraphCommentsOpen": false,
	}, ifMatch(int64(story["revision"].(float64)))).expect(http.StatusOK).json()
	if closed["paragraphCommentsOpen"] != false {
		t.Fatalf("story = %v", closed)
	}
	if public := get(t, publicStoryPath(storyID), "").expect(http.StatusOK).json(); public["story"].(map[string]any)["paragraphCommentsOpen"] != false {
		t.Fatalf("public story does not say comments are closed: %v", public["story"])
	}

	anchor := paragraphHashOf(t, read, 1)
	call(t, "POST", write, carol, map[string]any{"message": "x", "paragraphIndex": 1, "anchor": anchor}).
		expect(http.StatusForbidden)
	call(t, "POST", write, carol, map[string]any{"message": "x", "parentId": root["id"]}).
		expect(http.StatusForbidden)
	// Existing comments stay readable.
	if got := commented(mustSummary(t, read)); got[0] != 1 {
		t.Fatalf("existing comments hidden after closing: %v", got)
	}

	// A PATCH that omits the field keeps it closed.
	reopened := call(t, "PATCH", "/v1/stories/"+storyID, alice, map[string]any{
		"title": "Renamed", "description": story["description"], "authorName": story["authorName"],
		"tags": story["tags"], "published": true,
	}, ifMatch(int64(closed["revision"].(float64)))).expect(http.StatusOK).json()
	if reopened["paragraphCommentsOpen"] != false {
		t.Fatal("omitting paragraphCommentsOpen reopened comments")
	}
}

func mustSummary(t *testing.T, read string) map[int]map[string]any {
	t.Helper()
	summary, _ := summaryOf(t, read)
	return summary
}
