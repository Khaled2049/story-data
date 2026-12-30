package e2e

// The ceilings on what one account can store and on what one response can
// carry. Rows are seeded with SQL up to a limit, then the API is asked for one
// more, so the tests stay quick.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kh1011/novelsync-story-data/internal/auth"
	"github.com/kh1011/novelsync-story-data/internal/httpapi"
	"github.com/kh1011/novelsync-story-data/internal/store"
)

func seed(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func newThread(t *testing.T, uid, storyID string) string {
	t.Helper()
	base := worldPath(storyID, "assistant-threads")
	return base + "/" + call(t, "POST", base, uid, map[string]any{}).expect(http.StatusCreated).json()["id"].(string)
}

func say(t *testing.T, uid, thread, key, text string) response {
	t.Helper()
	return call(t, "POST", thread+"/messages", uid, map[string]any{
		"role": "assistant", "idempotencyKey": key,
		"parts": []map[string]any{{"type": "text", "text": text}},
	})
}

func threadID(path string) string { return path[strings.LastIndex(path, "/")+1:] }

func checkpoint(key string, text string) map[string]any {
	return map[string]any{"messageKey": "m", "approvalId": key, "items": []any{map[string]any{
		"kind": "chapter", "op": "update", "entityId": "c", "label": "Chapter",
		"before": map[string]any{"content": text}, "afterRevision": 2}}}
}

func TestAssistantStorageIsBounded(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Chatty")["id"].(string)
	thread := newThread(t, alice, storyID)
	id := threadID(thread)
	say(t, alice, thread, "m", "hello").expect(http.StatusCreated)

	// Checkpoints: by count.
	seed(t, `INSERT INTO assistant_checkpoints(id,thread_id,message_key,approval_id,items)
		SELECT gen_random_uuid(),$1,'m','seed-'||i,'[]' FROM generate_series(1,199) i`, id)
	call(t, "POST", thread+"/checkpoints", alice, checkpoint("last", "x")).expect(http.StatusCreated)
	call(t, "POST", thread+"/checkpoints", alice, checkpoint("over", "x")).expect(http.StatusUnprocessableEntity)
	// A retry of one that is stored still answers with it.
	call(t, "POST", thread+"/checkpoints", alice, checkpoint("last", "x")).expect(http.StatusOK)
	if n := len(get(t, thread+"/checkpoints", alice).expect(http.StatusOK).list()); n != 200 {
		t.Fatalf("%d checkpoints stored, want 200", n)
	}

	// Checkpoints: by size, well before the count.
	seed(t, `DELETE FROM assistant_checkpoints`)
	big := strings.Repeat("word ", 90_000)
	stored := 0
	for ; stored < 20; stored++ {
		if r := call(t, "POST", thread+"/checkpoints", alice, checkpoint(fmt.Sprint("big-", stored), big)); r.Status != http.StatusCreated {
			r.expect(http.StatusUnprocessableEntity)
			break
		}
	}
	if stored < 5 || stored > 10 {
		t.Fatalf("stored %d checkpoints of 450 kB, want about 4 MB of them", stored)
	}

	// Messages.
	seed(t, `INSERT INTO assistant_messages(id,thread_id,sequence,role,parts,status,metadata,idempotency_key,idempotency_fingerprint)
		SELECT gen_random_uuid(),$1,i,'user','[{"type":"text","text":"x"}]','complete','{}','seed-'||i,repeat('a',64) FROM generate_series(2,1999) i`, id)
	seed(t, `UPDATE assistant_threads SET next_message_sequence=2000 WHERE id=$1`, id)
	say(t, alice, thread, "last", "x").expect(http.StatusCreated)
	say(t, alice, thread, "over", "x").expect(http.StatusUnprocessableEntity)
	say(t, alice, thread, "last", "x").expect(http.StatusOK)

	// Threads.
	seed(t, `INSERT INTO assistant_threads(id,story_id) SELECT gen_random_uuid(),$1 FROM generate_series(1,99)`, storyID)
	base := worldPath(storyID, "assistant-threads")
	call(t, "POST", base, alice, map[string]any{}).expect(http.StatusUnprocessableEntity)
	call(t, "POST", base, bob, map[string]any{}).expect(http.StatusNotFound)
}

// The daily budget covers edits as well as new messages: rewriting one message
// all day is as much work for the database as adding many.
func TestAssistantDailyBudgetCountsEdits(t *testing.T) {
	reset(t)
	thread := newThread(t, alice, newStory(t, alice, "Busy")["id"].(string))
	msg := say(t, alice, thread, "m", "hello").expect(http.StatusCreated).json()
	seed(t, `UPDATE user_daily_usage SET count=$1 WHERE user_id=$2 AND action='assistant-kilobytes'`,
		store.MaxAssistantKilobytesPerDay-1, alice)
	edit := func(revision int64) response {
		return call(t, "PATCH", thread+"/messages/"+msg["id"].(string), alice, map[string]any{
			"status": "complete", "parts": []map[string]any{{"type": "text", "text": "edited"}}}, ifMatch(revision))
	}
	edit(1).expect(http.StatusOK)
	edit(2).expect(http.StatusTooManyRequests)
	say(t, alice, thread, "m2", "hello").expect(http.StatusTooManyRequests)
	say(t, bob, newThread(t, bob, newStory(t, bob, "Other")["id"].(string)), "m", "hello").expect(http.StatusCreated)
}

// A page of very large messages ends early, and its cursor continues from
// there, so a reader that follows cursors still gets every message.
func TestAssistantMessagePagesAreBoundedBySize(t *testing.T) {
	reset(t)
	thread := newThread(t, alice, newStory(t, alice, "Long")["id"].(string))
	big := strings.Repeat("word ", 50_000)
	for i := range 20 {
		say(t, alice, thread, fmt.Sprint(i), big).expect(http.StatusCreated)
	}
	cursor, seen, pages := "", 0, 0
	for {
		r := get(t, thread+"/messages?limit=100&cursor="+cursor, alice).expect(http.StatusOK)
		if len(r.Body) > 5<<20 {
			t.Fatalf("one page is %d bytes", len(r.Body))
		}
		page := r.json()
		for _, m := range page["messages"].([]any) {
			seen++
			if got := int(m.(map[string]any)["sequence"].(float64)); got != seen {
				t.Fatalf("message %d has sequence %d", seen, got)
			}
		}
		pages++
		next, _ := page["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if seen != 20 || pages != 2 {
		t.Fatalf("read %d messages in %d pages, want 20 in 2", seen, pages)
	}
}

func TestChapterTextIsBounded(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Dense")["id"].(string)
	chapters := worldPath(storyID, "chapters")
	// No spaces, so it is one word however long it gets.
	call(t, "POST", chapters, alice, map[string]any{"title": "Over", "position": 5, "content": strings.Repeat("字", 100_001)}).
		expect(http.StatusUnprocessableEntity)
	c := call(t, "POST", chapters, alice, map[string]any{"title": "Fits", "position": 5, "content": strings.Repeat("字", 100_000)}).
		expect(http.StatusCreated).json()
	one := chapters + "/" + c["id"].(string)
	call(t, "PATCH", one, alice, map[string]any{"title": "Over", "position": 5, "content": strings.Repeat("a", 100_001)},
		ifMatch(rev(t, c))).expect(http.StatusUnprocessableEntity)

	call(t, "PUT", one+"/summary", alice, map[string]any{"summary": strings.Repeat("s", 8001)}, ifMatch(rev(t, c))).
		expect(http.StatusUnprocessableEntity)
	call(t, "PUT", one+"/summary", alice, map[string]any{"summary": strings.Repeat("字", 8000)}, ifMatch(rev(t, c))).
		expect(http.StatusOK)

	// The story as a whole: 300 kB a chapter reaches 8 MB before 50 chapters.
	seed(t, `INSERT INTO chapters(id,story_id,title,content,position,word_count)
		SELECT gen_random_uuid(),$1,'c',repeat('字',100000),i,1 FROM generate_series(10,35) i`, storyID)
	call(t, "POST", chapters, alice, map[string]any{"title": "Too much", "position": 90, "content": strings.Repeat("字", 100_000)}).
		expect(http.StatusUnprocessableEntity)
	call(t, "POST", chapters, alice, map[string]any{"title": "Small", "position": 91, "content": "fine"}).
		expect(http.StatusCreated)
}

func TestWorldbuildingListsAreBounded(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Encyclopedia")["id"].(string)

	// Six fields of 20,000 characters is 120 kB a character: size stops this
	// long before 200 records do.
	field := strings.Repeat("a", 20_000)
	full := map[string]any{"soul": field, "personality": field, "voice": field, "backstory": field, "affiliations": field, "notes": field}
	seed(t, `INSERT INTO characters(id,story_id,name,backstory) SELECT gen_random_uuid(),$1,'c'||i,repeat('b',100000) FROM generate_series(1,41) i`, storyID)
	full["name"] = "One more"
	call(t, "POST", worldPath(storyID, "characters"), alice, full).expect(http.StatusUnprocessableEntity)
	small := newCharacter(t, alice, storyID, "Small")
	full["name"] = "Grown"
	call(t, "PATCH", worldPath(storyID, "characters")+"/"+small["id"].(string), alice, full, ifMatch(rev(t, small))).
		expect(http.StatusUnprocessableEntity)

	seed(t, `INSERT INTO places(id,story_id,name,history) SELECT gen_random_uuid(),$1,'p'||i,repeat('b',100000) FROM generate_series(1,41) i`, storyID)
	call(t, "POST", worldPath(storyID, "places"), alice, map[string]any{"name": "One more",
		"description": field, "atmosphere": field, "geography": field, "history": field, "significance": field, "notes": field}).
		expect(http.StatusUnprocessableEntity)
	call(t, "POST", worldPath(storyID, "places"), alice, map[string]any{"name": "Small"}).expect(http.StatusCreated)
}

// Events are counted across the story, not only within one plot line.
func TestPlotEventsAreBoundedPerStory(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Busy plot")["id"].(string)
	line := newPlotLine(t, alice, storyID, "Main")["id"].(string)
	for i := range 5 {
		other := newPlotLine(t, alice, storyID, fmt.Sprint("Line ", i))["id"].(string)
		seed(t, `INSERT INTO plot_events(id,plot_line_id,name,content,pacing,story_beat,position,status)
			SELECT gen_random_uuid(),$1,'e','','moderate','rising_action',i,'planned' FROM generate_series(0,$2::int-1) i`,
			other, map[bool]int{true: 199, false: 200}[i == 0])
	}
	events := worldPath(storyID, "plots") + "/" + line + "/events"
	newEvent(t, alice, storyID, line, "The thousandth")
	call(t, "POST", events, alice, map[string]any{"name": "Over"}).expect(http.StatusUnprocessableEntity)
	call(t, "POST", events+"/batch", alice, map[string]any{"events": []any{map[string]any{"name": "Over"}}}).
		expect(http.StatusUnprocessableEntity)
}

// Concurrent creates at the last free slot must not all get in.
func TestEntityLimitSerializesConcurrentCreates(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Crowded")["id"].(string)
	seed(t, `INSERT INTO places(id,story_id,name) SELECT gen_random_uuid(),$1,'p'||i FROM generate_series(1,199) i`, storyID)
	done := make(chan int, 6)
	for range 6 {
		go func() {
			done <- call(t, "POST", worldPath(storyID, "places"), alice, map[string]any{"name": "Last"}).Status
		}()
	}
	created := 0
	for range 6 {
		if <-done == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d creates succeeded with one slot left", created)
	}
}

// The list queries used to run once per record, each on a second connection.
func TestWorldbuildingListsDoNotFanOut(t *testing.T) {
	reset(t)
	storyID := newStory(t, alice, "Many")["id"].(string)
	first := newCharacter(t, alice, storyID, "A")["id"].(string)
	for _, name := range []string{"B", "C", "D", "E"} {
		call(t, "POST", worldPath(storyID, "characters"), alice, map[string]any{"name": name,
			"relationships": []any{map[string]any{"characterId": first, "type": "friend"}}}).expect(http.StatusCreated)
	}
	for _, name := range []string{"One", "Two", "Three", "Four", "Five"} {
		line := newPlotLine(t, alice, storyID, name)["id"].(string)
		call(t, "POST", worldPath(storyID, "plots")+"/"+line+"/events", alice,
			map[string]any{"name": name + " event", "characterIds": []string{first}}).expect(http.StatusCreated)
	}
	resetQueryCount()
	characters := get(t, worldPath(storyID, "characters"), alice).expect(http.StatusOK).list()
	if n := queryCount(); n > 6 {
		t.Errorf("listing 5 characters took %d queries", n)
	}
	if rs := characters[4]["relationships"].([]any); len(rs) != 1 || rs[0].(map[string]any)["name"] != "A" {
		t.Errorf("relationships = %v", rs)
	}
	resetQueryCount()
	plots := get(t, worldPath(storyID, "plots"), alice).expect(http.StatusOK).list()
	if n := queryCount(); n > 6 {
		t.Errorf("listing 5 plot lines took %d queries", n)
	}
	for _, p := range plots {
		es := p["events"].([]any)
		if len(es) != 1 || es[0].(map[string]any)["name"] != p["name"].(string)+" event" || len(es[0].(map[string]any)["characterIds"].([]any)) != 1 {
			t.Errorf("events of %v = %v", p["name"], es)
		}
	}
}

// A write that waits on a held lock gives up with a retryable answer instead
// of keeping its connection.
func TestServingPoolGivesUpOnAHeldLock(t *testing.T) {
	reset(t)
	story := newStory(t, alice, "Locked")
	cfg, err := pgxpool.ParseConfig(testPool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	if !store.ServingLimits(cfg) {
		t.Fatal("limits were not applied to a direct host")
	}
	for _, p := range []string{"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout"} {
		if cfg.ConnConfig.RuntimeParams[p] == "" {
			t.Errorf("%s is unset", p)
		}
	}
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100ms"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	srv := httptest.NewServer(httpapi.New(store.New(pool), auth.New("dev", "", ""), nil, httpapi.RateLimit{}))
	defer srv.Close()

	tx, err := testPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(context.Background(), `SELECT 1 FROM stories WHERE id=$1 FOR UPDATE`, story["id"]); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", srv.URL+worldPath(story["id"].(string), "places"), strings.NewReader(`{"name":"Harbor"}`))
	req.Header.Set("X-User-ID", alice)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
}

func TestServingLimitsSkipAPooledHost(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://u:p@ep-x-pooler.us-east-2.aws.neon.tech/db")
	if err != nil {
		t.Fatal(err)
	}
	if store.ServingLimits(cfg) || cfg.ConnConfig.RuntimeParams["statement_timeout"] != "" {
		t.Fatal("startup parameters were set for a host that refuses them")
	}
}
