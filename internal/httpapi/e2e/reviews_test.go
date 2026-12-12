package e2e

import "testing"

func TestReviewReferencesAndDiscussion(t *testing.T) {
	reset(t)
	newProfile(t, alice, "alice_w", "everyone")
	newProfile(t, bob, "bob_w", "everyone")
	story := newPublishedStory(t, alice, "Harbor")["id"].(string)
	path := "/v1/reviews/story/" + story
	list := "/v1/reviews?story=" + story
	profile := "/v1/reviews?reviewer=" + bob
	items := func(path string) []any { return get(t, path, "").expect(200).json()["items"].([]any) }
	body := map[string]any{"headline": "The harbor", "body": "A secret", "tags": []string{"Atmospheric"}, "spoiler": true, "progress": "Chapter 3", "share": true}
	call(t, "POST", path, alice, body).expect(403)
	call(t, "POST", path, bob, body).expect(204)
	call(t, "POST", path, bob, body).expect(409)
	review := items(list)[0].(map[string]any)
	id := review["id"].(string)
	thread := "/v1/reviews/" + id + "/replies"
	call(t, "POST", thread, carol, map[string]any{"body": "Me too"}).expect(204)
	body["body"] = "Revised"
	delete(body, "share")
	call(t, "PUT", path, bob, body, ifMatch(1)).expect(204)
	call(t, "PUT", path, bob, body, ifMatch(1)).expect(409)
	page := get(t, publicWallOf(alice)+"?kind=review", "").expect(200).json()
	entry := page["entries"].([]any)[0].(map[string]any)
	for _, x := range []any{items(list)[0], items(profile)[0], entry["review"], wallEntriesFor(t, bob, "all")[0]["review"]} {
		r := x.(map[string]any)
		if r["id"] != id || r["body"] != "Revised" || r["spoiler"] != true || r["replyCount"] != float64(1) {
			t.Fatal(r)
		}
	}
	call(t, "DELETE", "/v1/reviews/"+id, alice, nil, ifMatch(2)).expect(403)
	call(t, "DELETE", guestbookOf(alice)+"/"+entry["id"].(string), alice, nil).expect(204)
	if len(items(profile)) != 1 || len(items(thread)) != 1 || len(wallEntries(t, alice, "")) != 0 {
		t.Fatal("removing a share affected its review")
	}
	call(t, "PUT", path, bob, body, ifMatch(2)).expect(204)
	if len(wallEntries(t, alice, "")) != 0 {
		t.Fatal("edit restored a removed share")
	}
	body["share"] = true
	call(t, "PUT", path, bob, body, ifMatch(3)).expect(204)
	call(t, "DELETE", "/v1/reviews/"+id, bob, nil, ifMatch(4)).expect(204)
	if len(items(profile))+len(items(list))+len(items(thread))+len(wallEntries(t, alice, "")) != 0 {
		t.Fatal("stale review")
	}
}

func TestReviewAccessAndModeration(t *testing.T) {
	reset(t)
	newProfile(t, alice, "alice_w", "nobody")
	story := newPublishedStory(t, alice, "Harbor")["id"].(string)
	path := "/v1/reviews/story/" + story
	body := map[string]any{"headline": "Great", "body": "Loved it", "share": true}
	call(t, "POST", path, bob, body).expect(403)
	body["share"] = false
	call(t, "POST", path, bob, body).expect(204)
	review := get(t, "/v1/reviews?story="+story+"&reviewer="+bob, "").expect(200).json()["items"].([]any)[0].(map[string]any)
	admin := "/v1/admin/reviews/" + review["id"].(string)
	call(t, "DELETE", admin, alice, nil, ifMatch(1)).expect(403)
	call(t, "DELETE", admin, carol, nil, ifMatch(1), map[string]string{"X-Admin": "true"}).expect(204)
	newProfile(t, alice, "alice_w", "everyone")
	body["share"] = true
	call(t, "POST", path, bob, body).expect(204)
	info := get(t, "/v1/stories/"+story, alice).expect(200).json()
	call(t, "PATCH", "/v1/stories/"+story, alice, map[string]any{"title": "Harbor", "description": "d", "authorName": "a", "tags": []string{"x"}, "published": false}, ifMatch(rev(t, info))).expect(200)
	if len(wallEntries(t, alice, ""))+len(wallEntriesFor(t, bob, "all"))+len(get(t, "/v1/reviews?reviewer="+bob, "").expect(200).json()["items"].([]any)) != 0 {
		t.Fatal("draft review visible")
	}
	call(t, "POST", path, carol, body).expect(404)
}
