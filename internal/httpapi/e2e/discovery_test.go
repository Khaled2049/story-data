package e2e

import "testing"

func TestDiscoveryConsentAndSaves(t *testing.T) {
	reset(t)
	story := newPublishedStory(t, alice, "Dawn")["id"].(string)
	chapter := newChapter(t, alice, story, "Start", 1)
	extras := map[string]any{"community": true, "chapterId": chapter["id"], "quote": "body", "stamp": "leaf"}
	body := map[string]any{"kind": "recommendation", "content": "The dialogue shines.", "discovery": extras}
	post := func(owner string, status int) response {
		return call(t, "POST", guestbookOf(owner), bob, body).expect(status)
	}
	post(bob, 422)
	body["storyId"] = story
	post(bob, 422)
	released := releaseChapter(t, alice, chapter)
	post(alice, 422)
	extras["quote"] = "invented"
	post(bob, 422)
	extras["quote"] = "body"
	entry := post(bob, 201).json()
	id := entry["id"].(string)
	postEntry(t, carol, carol, "not opted in")
	if got := wallEntriesFor(t, carol, "community"); len(got) != 1 || got[0]["id"] != id {
		t.Fatal(got)
	}
	if len(wallEntriesFor(t, carol, "community&kind=writing")) != 0 {
		t.Fatal("filter failed")
	}
	path := guestbookOf(bob) + "/" + id
	call(t, "PUT", path+"/reaction", carol, map[string]any{"reaction": "beautiful"}).expect(204)
	data := wallEntriesFor(t, carol, "community")[0]["discovery"].(map[string]any)
	if data["myReaction"] != "beautiful" || data["chapter"].(map[string]any)["quote"] != "body" {
		t.Fatal(data)
	}
	call(t, "PUT", "/v1/guestbooks/me/blocks/"+carol, bob, nil).expect(204)
	if len(wallEntriesFor(t, carol, "community")) != 0 || len(wallEntriesFor(t, bob, "community")) != 1 {
		t.Fatal("block failed")
	}
	call(t, "PUT", path+"/reaction", carol, map[string]any{"reaction": "inspiring"}).expect(403)
	saves := "/v1/me/saved-stories"
	call(t, "PUT", saves+"/"+story, carol, nil).expect(204)
	if len(get(t, saves, carol).expect(200).list()) != 1 || len(get(t, saves, bob).expect(200).list()) != 0 {
		t.Fatal("private saves")
	}
	call(t, "DELETE", saves+"/"+story, carol, nil).expect(204)
	call(t, "PUT", "/v1/stories/"+story+"/chapters/"+chapter["id"].(string)+"/publication", alice, map[string]any{"published": false}, ifMatch(rev(t, released))).expect(200)
	if wallEntries(t, bob, "")[0]["discovery"].(map[string]any)["chapter"] != nil {
		t.Fatal("hidden chapter leaked")
	}
	call(t, "DELETE", path+"/community", carol, nil).expect(403)
	call(t, "DELETE", path+"/community", bob, nil).expect(204)
	if len(wallEntriesFor(t, bob, "community")) != 0 || len(wallEntries(t, bob, "")) != 1 {
		t.Fatal("withdrawal failed")
	}
}

func TestSharedReadingListsAndClubs(t *testing.T) {
	reset(t)
	a := newPublishedStory(t, alice, "A")["id"]
	b := newPublishedStory(t, bob, "B")["id"]
	draft := newStory(t, alice, "Draft")["id"]
	post := func(books []any, status int) response {
		return call(t, "POST", guestbookOf(alice), alice, map[string]any{"kind": "list", "content": "My picks", "discovery": map[string]any{"books": books}}).expect(status)
	}
	post([]any{a, draft}, 422)
	post([]any{a, a}, 422)
	books := post([]any{b, a}, 201).json()["discovery"].(map[string]any)["books"].([]any)
	if books[0].(map[string]any)["id"] != b {
		t.Fatal(books)
	}
	club := newClub(t, alice, "Blue")
	call(t, "POST", guestbookOf(alice), alice, map[string]any{"kind": "club", "content": "Join us", "discovery": map[string]any{"clubId": club["id"]}}).expect(201)
}
