package e2e

// Competitions and the TALE token ledger.
//
// This domain moves real prize money through a hand-rolled double-entry
// ledger, so the assertions here are as much about conservation as they are
// about HTTP status codes: after every scenario the journal must sum to zero
// per transfer, and every materialized account balance must equal the sum of
// its postings. A status-code-only test would pass while tokens were being
// minted or destroyed.

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	carol = "user-carol"
	dave  = "user-dave"

	// Balances are 18-decimal fixed point, so a "whole" TALE is 1e18.
	initialGrantTale = 1000
	faucetGrantTale  = 250
)

// tale renders a whole-token count as the 18-decimal integer string the API
// returns, so tests can be written in units a human can check.
// asAdmin marks a request as an admin's. Only admins may host a competition.
var asAdmin = map[string]string{"X-Admin": "true"}

func tale(n int64) string { return fmt.Sprintf("%d000000000000000000", n) }

func platformAccount() string        { return "platform:treasury" }
func userAccount(uid string) string  { return "user:" + uid }
func escrowAccount(id string) string { return "escrow:competition:" + id }

// ── helpers ─────────────────────────────────────────────────────────────────

// grantInitial materializes a user's opening balance. The grant is lazy — it
// is only created by the code paths that call initialGrant — so tests that
// need a funded user must ask for the balance first.
func grantInitial(t *testing.T, uids ...string) {
	t.Helper()
	for _, uid := range uids {
		get(t, "/v1/me/token-balance", uid).expect(http.StatusOK)
	}
}

// newDraft creates a competition draft whose window is already open: it began
// an hour ago, closes in an hour, and voting closes an hour after that. That
// lets publish land straight in "open" without an extra advance call.
func newDraft(t *testing.T, uid, title string, prize, fee string) map[string]any {
	t.Helper()
	now := time.Now().UTC()
	return call(t, "POST", "/v1/competition-drafts", uid, map[string]any{
		"title":       title,
		"description": "d",
		"category":    "flash-fiction",
		"tags":        []string{"x"},
		"startDate":   now.Add(-time.Hour).Format(time.RFC3339),
		"deadline":    now.Add(time.Hour).Format(time.RFC3339),
		"prizeAmount": prize,
		"entryFee":    fee,
		"creatorName": "Alice",

		"votingDeadline": now.Add(2 * time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusCreated).json()
}

// openCompetition drafts and publishes in one step, returning the id. The
// creator's balance is materialized first because PublishCompetition escrows
// the prize without granting.
func openCompetition(t *testing.T, uid, title, prize, fee string) string {
	t.Helper()
	grantInitial(t, uid)
	draft := newDraft(t, uid, title, prize, fee)
	id := draft["id"].(string)
	published := call(t, "POST", "/v1/competition-publish", uid,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK).json()
	if published["phase"] != "open" {
		t.Fatalf("expected a competition starting in the past to publish as open, got %v",
			published["phase"])
	}
	return id
}

// enter joins the competition and submits a story, the two-step the API
// requires before a user counts as a contestant.
func enter(t *testing.T, uid, competitionID string) string {
	t.Helper()
	story := newStory(t, uid, uid+"'s entry")
	call(t, "PUT", "/v1/competitions/"+competitionID+"/join", uid, nil).
		expect(http.StatusNoContent)
	call(t, "POST", "/v1/competitions/"+competitionID+"/submissions/me", uid,
		map[string]any{"storyId": story["id"]}).expect(http.StatusNoContent)
	return story["id"].(string)
}

// advance drives a competition to the phase the clock has made due. The
// endpoint performs only time-implied transitions — the ones that move money
// have their own endpoints — so a test that wants entries closed before the
// deadline moves the deadline first, exactly as a host does through PATCH.
// registerVoter makes uid eligible to cast a ballot. A ballot now requires
// having joined the competition — registration closes when entries do — and a
// public profile old enough that accounts minted for one contest cannot swing
// it. Call this while the competition is still open.
func registerVoter(t *testing.T, uid, competitionID string) {
	t.Helper()
	call(t, "PUT", "/v1/competitions/"+competitionID+"/join", uid, nil).
		expect(http.StatusNoContent)
	agedProfile(t, uid)
}

// agedProfile gives uid a public profile and backdates it past the voting age
// gate, standing in for an account that has been on the platform a while.
func agedProfile(t *testing.T, uid string) {
	t.Helper()
	call(t, "PUT", "/v1/profiles/me", uid,
		map[string]any{"username": strings.ReplaceAll(uid, "-", "_")}).
		expect(http.StatusCreated)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE public_profiles SET created_at=now()-interval '30 days' WHERE user_id=$1`,
		uid); err != nil {
		t.Fatalf("backdate profile for %s: %v", uid, err)
	}
}

func advance(t *testing.T, uid, competitionID, phase string) {
	t.Helper()
	if phase == "voting" {
		// A host can only extend a deadline, so the clock is moved directly.
		passTime(t, competitionID, "deadline_at")
	}
	got := call(t, "POST", "/v1/competitions/"+competitionID+"/advance", uid,
		map[string]any{"targetPhase": phase}).expect(http.StatusOK).json()
	if got["phase"] != phase {
		t.Fatalf("advance to %s left phase %v", phase, got["phase"])
	}
}

// dbBalance reads an account straight from the table, without triggering the
// lazy initial grant that the balance endpoint performs.
func dbBalance(t *testing.T, account string) string {
	t.Helper()
	var b string
	if err := testPool.QueryRow(context.Background(),
		`SELECT COALESCE((SELECT balance::text FROM token_accounts WHERE account_id=$1), '0')`,
		account).Scan(&b); err != nil {
		t.Fatalf("read balance for %s: %v", account, err)
	}
	return b
}

func assertBalance(t *testing.T, account, want string) {
	t.Helper()
	if got := dbBalance(t, account); got != want {
		t.Errorf("balance of %s = %s, want %s", account, got, want)
	}
}

// assertLedgerIntact checks the two invariants the whole design rests on:
// every transfer is zero-sum, and each account's stored balance equals the
// sum of its journal entries. Both live only in Go today, so nothing but a
// test like this catches a drift between the journal and the balances.
func assertLedgerIntact(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	var unbalanced int
	if err := testPool.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT transfer_key FROM ledger_postings
			GROUP BY transfer_key HAVING sum(delta) <> 0
		) t`).Scan(&unbalanced); err != nil {
		t.Fatalf("zero-sum check: %v", err)
	}
	if unbalanced != 0 {
		t.Errorf("%d ledger transfers do not sum to zero", unbalanced)
	}

	// system: accounts are the mint and deliberately have no row, so they are
	// excluded — everything else must reconcile.
	rows, err := testPool.Query(ctx, `
		SELECT p.account_id, sum(p.delta)::text,
		       COALESCE((SELECT a.balance::text FROM token_accounts a
		                 WHERE a.account_id = p.account_id), 'missing')
		FROM ledger_postings p
		WHERE p.account_id NOT LIKE 'system:%'
		GROUP BY p.account_id`)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var account, journal, balance string
		if err := rows.Scan(&account, &journal, &balance); err != nil {
			t.Fatal(err)
		}
		if journal != balance {
			t.Errorf("account %s: journal sums to %s but balance is %s",
				account, journal, balance)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// ── token ledger ────────────────────────────────────────────────────────────

func TestTokenBalanceGrantsInitialAllowanceExactlyOnce(t *testing.T) {
	reset(t)

	first := get(t, "/v1/me/token-balance", alice).expect(http.StatusOK).json()
	if first["balance"] != tale(initialGrantTale) {
		t.Errorf("opening balance = %v, want %s", first["balance"], tale(initialGrantTale))
	}
	if first["symbol"] != "TALE" || first["decimals"].(float64) != 18 {
		t.Errorf("unexpected asset metadata: %v", first)
	}

	// Re-reading the balance must not re-grant.
	second := get(t, "/v1/me/token-balance", alice).expect(http.StatusOK).json()
	if second["balance"] != first["balance"] {
		t.Errorf("balance changed on a second read: %v then %v",
			first["balance"], second["balance"])
	}

	var grants int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_transfers WHERE reason='grant:initial'`).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if grants != 1 {
		t.Errorf("expected exactly 1 initial grant, got %d", grants)
	}
	assertLedgerIntact(t)
}

func TestTokenFaucetIsIdempotentWithinTheDay(t *testing.T) {
	reset(t)
	grantInitial(t, alice)

	claimed := call(t, "POST", "/v1/me/token-faucet", alice, nil).
		expect(http.StatusOK).json()
	if claimed["balance"] != tale(initialGrantTale+faucetGrantTale) {
		t.Errorf("after faucet = %v, want %s",
			claimed["balance"], tale(initialGrantTale+faucetGrantTale))
	}

	// The idempotency key is scoped to the UTC day, so a second claim is a
	// no-op rather than a second 250 TALE.
	again := call(t, "POST", "/v1/me/token-faucet", alice, nil).
		expect(http.StatusOK).json()
	if again["balance"] != claimed["balance"] {
		t.Errorf("faucet paid twice in one day: %v then %v",
			claimed["balance"], again["balance"])
	}
	assertLedgerIntact(t)
}

// The admin grant is the platform's only mint besides the opening balance and
// the faucet, so the tests here are mostly about who may call it and what
// happens when the same grant arrives twice.
func TestAdminTokenGrant(t *testing.T) {
	reset(t)
	grants := "/v1/admin/token-grants"
	admin := map[string]string{"X-Admin": "true"}

	granted := call(t, "POST", grants, alice, map[string]any{
		"userId": bob, "amount": tale(500), "idempotencyKey": "support-ticket-1",
	}, admin).expect(http.StatusOK).json()
	// The recipient's opening balance is materialized first, so the grant adds
	// to it rather than replacing it.
	if granted["balance"] != tale(initialGrantTale+500) {
		t.Errorf("balance = %v, want %s", granted["balance"], tale(initialGrantTale+500))
	}

	// Replaying the same key is a no-op, not a second payment.
	again := call(t, "POST", grants, alice, map[string]any{
		"userId": bob, "amount": tale(500), "idempotencyKey": "support-ticket-1",
	}, admin).expect(http.StatusOK).json()
	if again["balance"] != granted["balance"] {
		t.Errorf("a replayed grant paid twice: %v then %v", granted["balance"], again["balance"])
	}

	// A different key is a different grant.
	call(t, "POST", grants, alice, map[string]any{
		"userId": bob, "amount": tale(100), "idempotencyKey": "support-ticket-2",
	}, admin).expect(http.StatusOK)
	assertBalance(t, userAccount(bob), tale(initialGrantTale+600))

	// Minting still has to balance: the mint is a system account, so the
	// journal must show the negative side even though no row holds it.
	assertLedgerIntact(t)

	// Admin only, and authenticated.
	call(t, "POST", grants, carol, map[string]any{
		"userId": bob, "amount": tale(1), "idempotencyKey": "not-admin",
	}).expect(http.StatusForbidden)
	call(t, "POST", grants, "", map[string]any{
		"userId": bob, "amount": tale(1), "idempotencyKey": "anon",
	}, admin).expect(http.StatusUnauthorized)

	// Validation: a grant needs a recipient, a key, and a positive amount.
	for _, bad := range []map[string]any{
		{"userId": "", "amount": tale(1), "idempotencyKey": "k"},
		{"userId": bob, "amount": tale(1), "idempotencyKey": "  "},
		{"userId": bob, "amount": "0", "idempotencyKey": "k"},
		{"userId": bob, "amount": "-5", "idempotencyKey": "k"},
		{"userId": bob, "amount": "abc", "idempotencyKey": "k"},
	} {
		call(t, "POST", grants, alice, bad, admin).expect(http.StatusUnprocessableEntity)
	}

	call(t, "GET", grants, alice, nil, admin).expect(http.StatusMethodNotAllowed)
}

func TestTokenBalanceRequiresAuth(t *testing.T) {
	reset(t)
	get(t, "/v1/me/token-balance", "").expect(http.StatusUnauthorized)
	call(t, "POST", "/v1/me/token-faucet", "", nil).expect(http.StatusUnauthorized)
}

// ── drafts and publishing ───────────────────────────────────────────────────

func TestCompetitionDraftIsPrivateUntilPublished(t *testing.T) {
	reset(t)
	grantInitial(t, alice)

	draft := newDraft(t, alice, "The Vellum Prize", tale(100), tale(10))
	if draft["phase"] != "draft" || draft["published"] != false {
		t.Errorf("new draft should be an unpublished draft, got %v", draft)
	}

	// Drafts are excluded from the public listing but visible to their owner.
	if listed := get(t, "/v1/competitions", alice).expect(http.StatusOK).list(); len(listed) != 0 {
		t.Errorf("draft leaked into the public list: %d entries", len(listed))
	}
	mine := get(t, "/v1/me/competitions/drafts", alice).expect(http.StatusOK).list()
	if len(mine) != 1 {
		t.Fatalf("owner should see 1 draft, got %d", len(mine))
	}
	// Another user's drafts are their own.
	if theirs := get(t, "/v1/me/competitions/drafts", bob).expect(http.StatusOK).list(); len(theirs) != 0 {
		t.Errorf("bob should see no drafts, got %d", len(theirs))
	}

	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": draft["id"]}, asAdmin).expect(http.StatusOK)

	if listed := get(t, "/v1/competitions", bob).expect(http.StatusOK).list(); len(listed) != 1 {
		t.Errorf("published competition should be publicly listed, got %d", len(listed))
	}
}

// A draft is the host's private working copy — an unannounced prize pool,
// entry fee and schedule. It used to be world-readable by id, and draft ids
// travel through URLs, screenshots and support tickets.
func TestDraftIsNotReadableByStrangers(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	draft := newDraft(t, alice, "Secret Draft", tale(500), tale(10))
	id := draft["id"].(string)

	// 404 rather than 403: confirming the id exists is itself the leak.
	get(t, "/v1/competitions/"+id, bob).expect(http.StatusNotFound)
	get(t, "/v1/competitions/"+id, "").expect(http.StatusNotFound)
	// An admin has no business reading an unannounced prize either.
	get(t, "/v1/competitions/"+id, bob, map[string]string{"X-Admin": "true"}).
		expect(http.StatusNotFound)

	// The author still sees their own work.
	mine := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if mine["phase"] != "draft" || mine["prizePool"].(map[string]any)["amount"] != tale(500) {
		t.Errorf("owner read = %v", mine)
	}
}

// The submission list maps Firebase uids to competition participation, which
// joins straight against the public profile directory. It was the one route in
// the subtree reachable with no credential at all.
func TestDraftSubmissionsAreNotAnonymous(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	draftID := newDraft(t, alice, "Unlaunched", tale(10), "0")["id"].(string)
	published := openCompetition(t, alice, "Launched", tale(10), "0")
	grantInitial(t, bob)
	enter(t, bob, published)

	// Anonymous callers are turned away before the handler reads anything.
	get(t, "/v1/competitions/"+draftID+"/submissions", "").expect(http.StatusUnauthorized)
	get(t, "/v1/competitions/"+published+"/submissions", "").expect(http.StatusUnauthorized)

	// Signed in is not enough for a draft nobody has announced.
	get(t, "/v1/competitions/"+draftID+"/submissions", carol).expect(http.StatusNotFound)
	// The host sees their own.
	get(t, "/v1/competitions/"+draftID+"/submissions", alice).expect(http.StatusOK).list()

	// A published competition's entrants stay visible to any signed-in reader,
	// which is what the gallery needs.
	subs := get(t, "/v1/competitions/"+published+"/submissions", carol).
		expect(http.StatusOK).list()
	if len(subs) != 1 || subs[0]["userId"] != bob {
		t.Errorf("published submissions = %v", subs)
	}
}

// Regression guard: the fix must not narrow the public reader.
func TestPublishedCompetitionStaysPubliclyReadable(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Open to all", tale(100), "0")

	anon := get(t, "/v1/competitions/"+id, "").expect(http.StatusOK).json()
	if anon["id"] != id || anon["phase"] != "open" {
		t.Errorf("anonymous read = %v", anon)
	}
	get(t, "/v1/competitions/"+id, bob).expect(http.StatusOK)

	// And the listing keeps excluding drafts while including this one.
	grantInitial(t, alice)
	newDraft(t, alice, "Still hidden", tale(1), "0")
	listed := get(t, "/v1/competitions", "").expect(http.StatusOK).list()
	if len(listed) != 1 || listed[0]["id"] != id {
		t.Errorf("public listing = %v", listed)
	}
}

func TestCompetitionDraftValidation(t *testing.T) {
	reset(t)

	call(t, "POST", "/v1/competition-drafts", alice,
		map[string]any{"title": "   ", "tags": []string{}}, asAdmin).
		expect(http.StatusUnprocessableEntity)

	// A negative or non-numeric prize is rejected before it can reach the ledger.
	for _, bad := range []string{"-1", "abc", "1.5"} {
		call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
			"title": "Bad money", "tags": []string{}, "prizeAmount": bad,
		}, asAdmin).expect(http.StatusUnprocessableEntity)
	}

	call(t, "POST", "/v1/competition-drafts", "",
		map[string]any{"title": "x", "tags": []string{}}, asAdmin).expect(http.StatusUnauthorized)
}

func TestCompetitionPublishRequiresOrderedDatesAndAPrize(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	now := time.Now().UTC()

	// No dates at all.
	bare := call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "Undated", "tags": []string{}, "prizeAmount": tale(10),
	}, asAdmin).expect(http.StatusCreated).json()
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": bare["id"]}, asAdmin).expect(http.StatusUnprocessableEntity)

	// Voting closing before the deadline is out of order.
	backwards := call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "Backwards", "tags": []string{}, "prizeAmount": tale(10),
		"startDate":      now.Format(time.RFC3339),
		"deadline":       now.Add(2 * time.Hour).Format(time.RFC3339),
		"votingDeadline": now.Add(time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusCreated).json()
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": backwards["id"]}, asAdmin).expect(http.StatusUnprocessableEntity)

	// A zero prize means there is nothing to escrow and nothing to win.
	free := newDraft(t, alice, "No prize", "0", "0")
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": free["id"]}, asAdmin).expect(http.StatusUnprocessableEntity)

	// None of the rejected publishes moved money.
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertLedgerIntact(t)
}

func TestCompetitionPublishEscrowsThePrizeFromTheCreator(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "The Vellum Prize", tale(100), tale(10))

	assertBalance(t, userAccount(alice), tale(initialGrantTale-100))
	assertBalance(t, escrowAccount(id), tale(100))
	assertLedgerIntact(t)
}

func TestCompetitionPublishRefusesInsufficientBalance(t *testing.T) {
	reset(t)
	grantInitial(t, alice)

	// More than the opening allowance.
	draft := newDraft(t, alice, "Too rich", tale(initialGrantTale+1), "0")
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": draft["id"]}, asAdmin).
		expect(http.StatusUnprocessableEntity)

	got := get(t, "/v1/competitions/"+draft["id"].(string), alice).
		expect(http.StatusOK).json()
	if got["phase"] != "draft" {
		t.Errorf("a failed escrow must leave the competition in draft, got %v", got["phase"])
	}
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertLedgerIntact(t)
}

func TestCompetitionPublishIsCreatorOnly(t *testing.T) {
	reset(t)
	grantInitial(t, alice, bob)
	draft := newDraft(t, alice, "Alice's prize", tale(100), "0")

	call(t, "POST", "/v1/competition-publish", bob,
		map[string]any{"competitionId": draft["id"]}, asAdmin).expect(http.StatusForbidden)
	// Bob's balance is untouched — the escrow must never be charged to the
	// caller rather than the creator.
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, escrowAccount(draft["id"].(string)), "0")
}

// The frontend only offers hosting to admins, so the API must refuse anyone
// else who calls it directly.
func TestOnlyAdminsCanHostCompetitions(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	now := time.Now().UTC()
	body := map[string]any{
		"title": "Self-hosted", "description": "d", "category": "flash-fiction",
		"tags":           []string{"x"},
		"startDate":      now.Add(-time.Hour).Format(time.RFC3339),
		"deadline":       now.Add(time.Hour).Format(time.RFC3339),
		"votingDeadline": now.Add(2 * time.Hour).Format(time.RFC3339),
		"prizeAmount":    tale(100), "creatorName": "Alice",
	}

	call(t, "POST", "/v1/competition-drafts", alice, body).expect(http.StatusForbidden)
	if n := len(get(t, "/v1/me/competitions/drafts", alice).expect(http.StatusOK).list()); n != 0 {
		t.Fatalf("a refused draft was saved: %d drafts", n)
	}

	// A draft an admin saved still cannot be published without admin rights.
	id := call(t, "POST", "/v1/competition-drafts", alice, body, asAdmin).
		expect(http.StatusCreated).json()["id"].(string)
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}).expect(http.StatusForbidden)
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")

	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK)
	assertBalance(t, escrowAccount(id), tale(100))
}

// ── joining and submitting ──────────────────────────────────────────────────

func TestCompetitionJoinRespectsMaxParticipants(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	now := time.Now().UTC()
	draft := call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "Two seats", "tags": []string{}, "prizeAmount": tale(10),
		"maxParticipants": 1,
		"startDate":       now.Add(-time.Hour).Format(time.RFC3339),
		"deadline":        now.Add(time.Hour).Format(time.RFC3339),
		"votingDeadline":  now.Add(2 * time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusCreated).json()
	id := draft["id"].(string)
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK)

	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)
	// Re-joining is idempotent and must not consume the second seat.
	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)
	call(t, "PUT", "/v1/competitions/"+id+"/join", carol, nil).
		expect(http.StatusUnprocessableEntity)

	got := get(t, "/v1/competitions/"+id, bob).expect(http.StatusOK).json()
	if got["participants"].(float64) != 1 {
		t.Errorf("participants = %v, want 1", got["participants"])
	}
	if got["isJoined"] != true {
		t.Errorf("isJoined should be true for a participant")
	}
	if seen := get(t, "/v1/competitions/"+id, carol).expect(http.StatusOK).json(); seen["isJoined"] != false {
		t.Errorf("isJoined should be false for a non-participant")
	}
}

func TestCompetitionSubmitRequiresJoinAndStoryOwnership(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Gated", tale(100), "0")
	grantInitial(t, bob, carol)

	bobStory := newStory(t, bob, "Bob's entry")
	submit := "/v1/competitions/" + id + "/submissions/me"

	// Submitting before joining is refused.
	call(t, "POST", submit, bob, map[string]any{"storyId": bobStory["id"]}).
		expect(http.StatusForbidden)

	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)
	call(t, "PUT", "/v1/competitions/"+id+"/join", carol, nil).expect(http.StatusNoContent)

	// Carol cannot enter a story she does not own.
	call(t, "POST", submit, carol, map[string]any{"storyId": bobStory["id"]}).
		expect(http.StatusForbidden)

	// An unknown story is a 404, not a 500.
	call(t, "POST", submit, bob,
		map[string]any{"storyId": "11111111-1111-1111-1111-111111111111"}).
		expect(http.StatusNotFound)

	call(t, "POST", submit, bob, map[string]any{"storyId": bobStory["id"]}).
		expect(http.StatusNoContent)
	// A second submission while one stands is a conflict.
	call(t, "POST", submit, bob, map[string]any{"storyId": bobStory["id"]}).
		expect(http.StatusConflict)

	subs := get(t, "/v1/competitions/"+id+"/submissions", alice).expect(http.StatusOK).list()
	if len(subs) != 1 {
		t.Fatalf("expected 1 submission, got %d", len(subs))
	}
	if subs[0]["userId"] != bob || subs[0]["storyTitle"] != "Bob's entry" {
		t.Errorf("unexpected submission: %v", subs[0])
	}
}

func TestCompetitionSubmitIsRefusedOutsideTheOpenPhase(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Closing", tale(100), "0")
	grantInitial(t, bob)
	story := newStory(t, bob, "Late entry")
	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)

	advance(t, alice, id, "voting")
	call(t, "POST", "/v1/competitions/"+id+"/submissions/me", bob,
		map[string]any{"storyId": story["id"]}).expect(http.StatusForbidden)
}

// A paid entry racing a cancel used to read the phase as open, charge the fee,
// and only then wait for the cancel's lock, stranding the fee in the escrow of
// a cancelled competition. The test holds the row lock and cancels in its own
// transaction, standing in for CancelCompetition, which takes the same lock.
func TestPaidEntryWaitingOnACancelIsRefused(t *testing.T) {
	reset(t)
	ctx := context.Background()
	id := openCompetition(t, alice, "Cancelled mid-entry", tale(100), tale(10))
	grantInitial(t, bob)
	story := newStory(t, bob, "Late entry")
	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)

	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT 1 FROM competitions WHERE id=$1::uuid FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan response, 1)
	go func() {
		done <- call(t, "POST", "/v1/competitions/"+id+"/submissions/me", bob,
			map[string]any{"storyId": story["id"]})
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err = tx.Exec(ctx, `UPDATE competitions SET phase='cancelled' WHERE id=$1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	(<-done).expect(http.StatusForbidden)
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), tale(100))
}

func TestCompetitionEntryFeeIsEscrowedAndRefundedOnWithdraw(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Paid entry", tale(100), tale(10))
	grantInitial(t, bob)

	enter(t, bob, id)
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))
	assertBalance(t, escrowAccount(id), tale(110)) // prize + one entry fee

	got := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if got["entryFeesHeld"] != tale(10) {
		t.Errorf("entryFeesHeld = %v, want %s", got["entryFeesHeld"], tale(10))
	}
	if got["submissionCount"].(float64) != 1 {
		t.Errorf("submissionCount = %v, want 1", got["submissionCount"])
	}

	call(t, "DELETE", "/v1/competitions/"+id+"/submissions/me", bob, nil).
		expect(http.StatusNoContent)

	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), tale(100))

	after := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if after["entryFeesHeld"] != "0" {
		t.Errorf("entryFeesHeld after withdraw = %v, want 0", after["entryFeesHeld"])
	}
	if after["submissionCount"].(float64) != 0 {
		t.Errorf("submissionCount after withdraw = %v, want 0", after["submissionCount"])
	}
	if subs := get(t, "/v1/competitions/"+id+"/submissions", alice).expect(http.StatusOK).list(); len(subs) != 0 {
		t.Errorf("withdrawn submission still listed: %v", subs)
	}
	assertLedgerIntact(t)
}

// Re-entering after a withdrawal must charge the entry fee again. The refund
// returned the money, so the second submission is a genuinely new charge — but
// the fee transfer is keyed "escrow:entry:{competition}:{user}", which the
// ledger has already seen, so an idempotent no-op lets the entry through free
// while entry_fees_held still climbs. That gap between recorded and actual
// escrow is what strands settlement later.
func TestCompetitionResubmitAfterWithdrawChargesTheFeeAgain(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Revolving door", tale(100), tale(10))
	grantInitial(t, bob)

	storyID := enter(t, bob, id)
	call(t, "DELETE", "/v1/competitions/"+id+"/submissions/me", bob, nil).
		expect(http.StatusNoContent)
	call(t, "POST", "/v1/competitions/"+id+"/submissions/me", bob,
		map[string]any{"storyId": storyID}).expect(http.StatusNoContent)

	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))
	assertBalance(t, escrowAccount(id), tale(110))

	// The recorded escrow must never exceed what the escrow account actually
	// holds, or settlement cannot pay out.
	held := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()["entryFeesHeld"].(string)
	prizePlusFees := new(big.Int)
	prizePlusFees.SetString(tale(100), 10)
	feesHeld := new(big.Int)
	feesHeld.SetString(held, 10)
	escrowHas := new(big.Int)
	escrowHas.SetString(dbBalance(t, escrowAccount(id)), 10)
	if new(big.Int).Add(prizePlusFees, feesHeld).Cmp(escrowHas) > 0 {
		t.Errorf("competition claims to hold prize %s + fees %s but escrow has only %s",
			tale(100), held, escrowHas)
	}
	assertLedgerIntact(t)
}

// ── voting ──────────────────────────────────────────────────────────────────

func TestCompetitionBallotRules(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Ballots", tale(100), "0")
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	// Entrants joined when they entered; they still need standing to vote.
	agedProfile(t, bob)
	agedProfile(t, carol)

	ballot := "/v1/competitions/" + id + "/ballots/me"

	// Voting before the voting phase is refused.
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusUnprocessableEntity)

	advance(t, alice, id, "voting")

	// You cannot vote for yourself.
	call(t, "PUT", ballot, bob, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusUnprocessableEntity)
	// Nor for someone who did not submit.
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{dave}}).
		expect(http.StatusUnprocessableEntity)
	// Nor for more than three entries.
	call(t, "PUT", ballot, dave, map[string]any{
		"submissionIds": []string{bob, carol, "x", "y"}}).
		expect(http.StatusUnprocessableEntity)

	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob, carol}}).
		expect(http.StatusNoContent)

	got := get(t, ballot, dave).expect(http.StatusOK).json()
	if len(got["submissionIds"].([]any)) != 2 {
		t.Errorf("ballot = %v, want 2 choices", got["submissionIds"])
	}

	// Recasting replaces the previous choices rather than appending, and does
	// not count as a second voter.
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusNoContent)
	recast := get(t, ballot, dave).expect(http.StatusOK).json()
	if len(recast["submissionIds"].([]any)) != 1 {
		t.Errorf("recast ballot = %v, want 1 choice", recast["submissionIds"])
	}
	after := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if after["ballotCount"].(float64) != 1 {
		t.Errorf("ballotCount = %v, want 1 after a recast", after["ballotCount"])
	}

	// A voter who has not voted gets an empty ballot, not a 404.
	empty := get(t, ballot, carol).expect(http.StatusOK).json()
	if len(empty["submissionIds"].([]any)) != 0 {
		t.Errorf("expected an empty ballot, got %v", empty["submissionIds"])
	}
}

// A ballot decides a winner-take-all prize, and it used to require nothing
// but an authenticated uid — so a slate of throwaway accounts, free and
// unverified to create, could hand their owner any competition on the
// platform. Eligibility now costs something: registration that closes with
// entries, and a profile older than the contest.
func TestBallotRequiresParticipation(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Eligibility", tale(100), "0")
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	registerVoter(t, dave, id)
	// carol has standing but never joined; a stranger is exactly the account a
	// sybil slate is made of.
	agedProfile(t, carol)
	advance(t, alice, id, "voting")

	ballot := "/v1/competitions/" + id + "/ballots/me"
	call(t, "PUT", ballot, carol, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusForbidden)
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusNoContent)

	after := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if after["ballotCount"].(float64) != 1 {
		t.Errorf("ballotCount = %v, want only the eligible voter", after["ballotCount"])
	}
}

func TestBallotRequiresAnEstablishedProfile(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Standing", tale(100), "0")
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	// Both joined; neither has standing yet.
	call(t, "PUT", "/v1/competitions/"+id+"/join", carol, nil).expect(http.StatusNoContent)
	call(t, "PUT", "/v1/competitions/"+id+"/join", dave, nil).expect(http.StatusNoContent)
	call(t, "PUT", "/v1/profiles/me", dave,
		map[string]any{"username": "user_dave"}).expect(http.StatusCreated)
	advance(t, alice, id, "voting")

	ballot := "/v1/competitions/" + id + "/ballots/me"
	// No profile at all.
	call(t, "PUT", ballot, carol, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusForbidden)
	// A profile created minutes ago is what a sybil slate has; the age gate is
	// what it cannot fake.
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusForbidden)

	if _, err := testPool.Exec(context.Background(),
		`UPDATE public_profiles SET created_at=now()-interval '30 days' WHERE user_id=$1`,
		dave); err != nil {
		t.Fatal(err)
	}
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusNoContent)
}

// The per-competition ceiling lived in the schema and was ignored by a
// hard-coded 3.
func TestBallotHonorsMaxVotesPerUser(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "One vote each", tale(100), "0")
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE competitions SET max_votes_per_user=1 WHERE id=$1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	advance(t, alice, id, "voting")

	ballot := "/v1/competitions/" + id + "/ballots/me"
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob, carol}}).
		expect(http.StatusUnprocessableEntity)
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusNoContent)
}

// The competition stays in "voting" until it settles, so the phase alone kept
// the ballot box open past the deadline the UI shows readers.
func TestBallotClosesAtTheVotingDeadline(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Closing time", tale(100), "0")
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	setVotingDeadline := func(at string) {
		t.Helper()
		if _, err := testPool.Exec(context.Background(),
			`UPDATE competitions SET voting_deadline_at=`+at+` WHERE id=$1::uuid`, id); err != nil {
			t.Fatal(err)
		}
	}

	ballot := "/v1/competitions/" + id + "/ballots/me"
	setVotingDeadline("now()+interval '1 minute'")
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusNoContent)

	setVotingDeadline("now()")
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{carol}}).
		expect(http.StatusUnprocessableEntity)

	got := get(t, ballot, dave).expect(http.StatusOK).json()
	if choices := got["submissionIds"].([]any); len(choices) != 1 || choices[0] != bob {
		t.Errorf("a refused late recast changed the ballot to %v", choices)
	}
}

// ── settlement ──────────────────────────────────────────────────────────────

func TestCompetitionSettlementPaysWinnerAndHost(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Settled", tale(100), tale(10))
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")

	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)

	passTime(t, id, "voting_deadline_at")
	settled := call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusOK).json()
	if settled["phase"] != "settled" {
		t.Fatalf("phase = %v, want settled", settled["phase"])
	}
	if settled["resultsDigest"] == "" || settled["resultsDigest"] == nil {
		t.Errorf("settlement must record a results digest")
	}
	results := settled["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("expected 2 ranked results, got %d", len(results))
	}
	top := results[0].(map[string]any)
	if top["userId"] != bob || top["rank"].(float64) != 1 || top["amount"] != tale(100) {
		t.Errorf("winner row = %v", top)
	}
	if runner := results[1].(map[string]any); runner["amount"] != "0" {
		t.Errorf("non-winner was paid: %v", runner)
	}

	// 20 TALE of entry fees, 10% platform fee: 2 to the treasury, 18 to the host.
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10+100))
	assertBalance(t, userAccount(carol), tale(initialGrantTale-10))
	assertBalance(t, userAccount(alice), tale(initialGrantTale-100+18))
	assertBalance(t, platformAccount(), tale(2))
	assertBalance(t, escrowAccount(id), "0")

	after := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if after["entryFeesHeld"] != "0" {
		t.Errorf("entryFeesHeld after settlement = %v", after["entryFeesHeld"])
	}
	assertLedgerIntact(t)
}

func TestCompetitionSettlementIsIdempotent(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Twice settled", tale(100), tale(10))
	grantInitial(t, bob, dave)
	enter(t, bob, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)

	passTime(t, id, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).expect(http.StatusOK)
	before := dbBalance(t, userAccount(bob))
	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).expect(http.StatusOK)

	if now := dbBalance(t, userAccount(bob)); now != before {
		t.Errorf("second settlement paid the winner again: %s then %s", before, now)
	}
	assertBalance(t, escrowAccount(id), "0")
	assertLedgerIntact(t)
}

func TestCompetitionSettlementWithNoVotesReturnsThePrize(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Nobody voted", tale(100), "0")
	grantInitial(t, bob)
	enter(t, bob, id)
	advance(t, alice, id, "voting")

	passTime(t, id, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).expect(http.StatusOK)

	// With no votes there is no winner, so the prize goes back to the host
	// rather than to the earliest submitter.
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")
	assertLedgerIntact(t)
}

func TestCompetitionSettlementIsCreatorOrAdminOnly(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Not yours", tale(100), "0")
	grantInitial(t, bob)
	enter(t, bob, id)
	advance(t, alice, id, "voting")

	passTime(t, id, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+id+"/settle", bob, nil).expect(http.StatusForbidden)
	// X-Admin is honoured in dev auth mode.
	call(t, "POST", "/v1/competitions/"+id+"/settle", bob, nil,
		map[string]string{"X-Admin": "true"}).expect(http.StatusOK)
	assertLedgerIntact(t)
}

// Settling at zero ballots returns the prize and the host's fee share to the
// creator, so letting them settle the moment voting opened let them keep the
// entry fees. Admins get no override either; cancel is the escape hatch.
func TestCompetitionSettlementRefusedBeforeTheVotingDeadline(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Not over yet", tale(100), tale(10))
	grantInitial(t, bob)
	enter(t, bob, id)
	advance(t, alice, id, "voting")

	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusUnprocessableEntity)
	call(t, "POST", "/v1/competitions/"+id+"/settle", bob, nil,
		map[string]string{"X-Admin": "true"}).expect(http.StatusUnprocessableEntity)
	if got := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json(); got["phase"] != "voting" {
		t.Fatalf("an early settle left phase %v, want voting", got["phase"])
	}
	assertBalance(t, escrowAccount(id), tale(110))

	passTime(t, id, "voting_deadline_at")
	settled := call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusOK).json()
	if settled["phase"] != "settled" {
		t.Fatalf("phase = %v, want settled", settled["phase"])
	}
	assertLedgerIntact(t)
}

func TestCompetitionSettlementRefusedBeforeVoting(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Too early", tale(100), "0")

	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusUnprocessableEntity)
	assertBalance(t, escrowAccount(id), tale(100))
}

// Settlement builds one ledger transfer, and ledger_postings is keyed
// (transfer_key, account_id). With no winner the same account is credited
// twice in that transfer — the returned prize plus the host's cut of the entry
// fees. Before the postings were merged, this aborted the transfer on a duplicate-key violation, after the phase had
// already been committed as "settling" on a separate connection: settle then
// re-entered the same failure forever and cancel refused the phase outright,
// so the escrow was unreachable by any code path.
func TestCompetitionSettlementWithFeesAndNoWinnerPaysTheHostOnce(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Fees, nobody voted", tale(100), tale(10))
	grantInitial(t, bob, carol)
	enter(t, bob, id)
	enter(t, carol, id)
	advance(t, alice, id, "voting")

	passTime(t, id, "voting_deadline_at")
	settled := call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusOK).json()
	if settled["phase"] != "settled" {
		t.Fatalf("phase = %v, want settled", settled["phase"])
	}

	// No winner, so the 100 prize returns to alice; 20 in fees splits 2 to the
	// treasury and 18 to alice as host. Both credits land on one account and
	// must post as a single net line of 118.
	assertBalance(t, userAccount(alice), tale(initialGrantTale-100+100+18))
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))
	assertBalance(t, userAccount(carol), tale(initialGrantTale-10))
	assertBalance(t, platformAccount(), tale(2))
	assertBalance(t, escrowAccount(id), "0")
	assertLedgerIntact(t)
}

// The host takes the fee share and gets the prize back when nobody wins, so a
// host who could also enter or vote could steer the result toward themselves.
func TestCompetitionCreatorCannotJoinOrVote(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Hands off", tale(100), "0")
	grantInitial(t, bob)
	enter(t, bob, id)

	call(t, "PUT", "/v1/competitions/"+id+"/join", alice, nil).
		expect(http.StatusForbidden)
	agedProfile(t, alice)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", alice,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusForbidden)

	got := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if got["participants"].(float64) != 1 || got["ballotCount"].(float64) != 0 {
		t.Errorf("participants %v, ballots %v; want only bob and no ballots",
			got["participants"], got["ballotCount"])
	}
}

// Two settles that both read the competition before either committed used to
// both run: the payout was caught by its idempotency key, but the loser still
// rewrote competition_results and moved settled_at.
func TestConcurrentSettlesSettleOnce(t *testing.T) {
	reset(t)
	ctx := context.Background()
	id := openCompetition(t, alice, "Photo finish", tale(100), tale(10))
	grantInitial(t, bob, carol, dave)
	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)
	passTime(t, id, "voting_deadline_at")

	// Hold the row so both settles get past their first read, then queue up.
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT 1 FROM competitions WHERE id=$1::uuid FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan response, 2)
	for _, uid := range []string{alice, alice} {
		go func() {
			done <- call(t, "POST", "/v1/competitions/"+id+"/settle", uid, nil)
		}()
	}
	time.Sleep(200 * time.Millisecond)
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := (<-done).expect(http.StatusOK).json(); got["phase"] != "settled" {
			t.Errorf("phase = %v, want settled", got["phase"])
		}
	}

	// settled_at and the payout share one transaction clock only if no later
	// settle rewrote the competition after the one that paid.
	var transfers int
	var same bool
	if err = testPool.QueryRow(ctx, `
		SELECT count(*), bool_and(t.created_at = c.settled_at)
		FROM ledger_transfers t JOIN competitions c ON c.id = t.competition_id
		WHERE t.idempotency_key = $1`, "escrow:release:"+id).Scan(&transfers, &same); err != nil {
		t.Fatal(err)
	}
	if transfers != 1 || !same {
		t.Errorf("payout transfers = %d, settled_at matches payout = %v; want 1 and true",
			transfers, same)
	}
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10+100))
	assertLedgerIntact(t)
}

// A settlement that cannot pay out must leave nothing behind. The phase claim
// used to commit on its own connection, so a failure here stranded the
// competition in "settling"; now the claim, the payout and the results share
// one transaction and roll back together.
func TestFailedSettlementLeavesTheCompetitionRetryable(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Payout fails", tale(100), "0")
	grantInitial(t, bob, dave)
	enter(t, bob, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)

	// Empty the escrow behind the API's back so the payout hits the
	// insufficient-funds guard inside the transfer.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE token_accounts SET balance=0 WHERE account_id=$1`, escrowAccount(id)); err != nil {
		t.Fatal(err)
	}
	passTime(t, id, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusUnprocessableEntity)

	after := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if after["phase"] != "voting" {
		t.Fatalf("a failed settlement left phase %v, want voting", after["phase"])
	}
	var transfers int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_transfers WHERE idempotency_key=$1`,
		"escrow:release:"+id).Scan(&transfers); err != nil {
		t.Fatal(err)
	}
	if transfers != 0 {
		t.Errorf("a failed settlement recorded %d payout transfers", transfers)
	}

	// Put the escrow back and the same call now succeeds.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE token_accounts SET balance=$2::numeric WHERE account_id=$1`,
		escrowAccount(id), tale(100)); err != nil {
		t.Fatal(err)
	}
	settled := call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusOK).json()
	if settled["phase"] != "settled" {
		t.Errorf("retried settlement left phase %v", settled["phase"])
	}
	assertBalance(t, escrowAccount(id), "0")
}

// Rows the old code already stranded in "settling" are reset to "voting" by
// migration 000014 when no payout committed. Settle must also finish one that
// arrives in that phase directly, which is what the migration relies on for
// the rows it deliberately leaves alone.
func TestSettlementResumesFromTheSettlingPhase(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Stranded", tale(100), tale(10))
	grantInitial(t, bob)
	enter(t, bob, id)
	advance(t, alice, id, "voting")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE competitions SET phase='settling' WHERE id=$1::uuid`, id); err != nil {
		t.Fatal(err)
	}

	passTime(t, id, "voting_deadline_at")
	settled := call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).
		expect(http.StatusOK).json()
	if settled["phase"] != "settled" {
		t.Fatalf("phase = %v, want settled", settled["phase"])
	}
	assertBalance(t, escrowAccount(id), "0")
	assertLedgerIntact(t)
}

// ── cancellation ────────────────────────────────────────────────────────────

func TestCompetitionCancelRefundsPrizeAndEveryEntryFee(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Called off", tale(100), tale(10))
	grantInitial(t, bob, carol)
	enter(t, bob, id)
	enter(t, carol, id)

	cancelled := call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "not enough entries"}, asAdmin).expect(http.StatusOK).json()
	if cancelled["phase"] != "cancelled" {
		t.Fatalf("phase = %v, want cancelled", cancelled["phase"])
	}

	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, userAccount(carol), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")
	assertBalance(t, platformAccount(), "0")
	assertLedgerIntact(t)
}

func TestCompetitionCancelIsIdempotentAndBlockedAfterSettlement(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Cancel twice", tale(100), tale(10))
	grantInitial(t, bob)
	enter(t, bob, id)

	call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "first"}, asAdmin).expect(http.StatusOK)
	before := dbBalance(t, userAccount(bob))
	call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "second"}, asAdmin).expect(http.StatusOK)
	if now := dbBalance(t, userAccount(bob)); now != before {
		t.Errorf("second cancel refunded again: %s then %s", before, now)
	}
	assertLedgerIntact(t)

	// A settled competition can no longer be cancelled.
	other := openCompetition(t, alice, "Already settled", tale(50), "0")
	grantInitial(t, carol, dave)
	enter(t, carol, other)
	registerVoter(t, dave, other)
	advance(t, alice, other, "voting")
	call(t, "PUT", "/v1/competitions/"+other+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{carol}}).expect(http.StatusNoContent)
	passTime(t, other, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+other+"/settle", alice, nil).expect(http.StatusOK)
	call(t, "POST", "/v1/competitions/"+other+"/cancel", alice,
		map[string]any{"reason": "too late"}, asAdmin).expect(http.StatusUnprocessableEntity)
	assertLedgerIntact(t)
}

func TestCompetitionCancelIsCreatorOrAdminOnly(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Guarded", tale(100), "0")

	call(t, "POST", "/v1/competitions/"+id+"/cancel", bob,
		map[string]any{"reason": "mine now"}).expect(http.StatusForbidden)
	// Another admin cancels from the admin page, with a reason on record.
	call(t, "POST", "/v1/competitions/"+id+"/cancel", bob,
		map[string]any{"reason": "mine now"}, asAdmin).expect(http.StatusForbidden)
	assertBalance(t, escrowAccount(id), tale(100))
}

// Hosting is admin-only, so a host who has lost the claim loses the powers
// that move money or dates on the competitions they already host.
func TestDemotedHostCannotEditOrCancel(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Demoted", tale(100), tale(10))
	later := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)

	call(t, "PATCH", "/v1/competitions/"+id, alice,
		map[string]any{"votingDeadline": later}).expect(http.StatusForbidden)
	call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "keep the prize"}).expect(http.StatusForbidden)
	assertBalance(t, escrowAccount(id), tale(100))

	draft := newDraft(t, alice, "Draft", tale(10), "0")["id"].(string)
	call(t, "DELETE", "/v1/competitions/"+draft, alice, nil).expect(http.StatusForbidden)
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": draft}).expect(http.StatusForbidden)
}

// Entrants join against the advertised dates.
func TestHostCanOnlyExtendDeadlines(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Fixed dates", tale(100), tale(10))
	grantInitial(t, bob)
	enter(t, bob, id)
	c := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	deadline, _ := time.Parse(time.RFC3339, c["deadline"].(string))
	voting, _ := time.Parse(time.RFC3339, c["votingDeadline"].(string))
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)

	call(t, "PATCH", "/v1/competitions/"+id, alice,
		map[string]any{"deadline": past}, asAdmin).expect(http.StatusUnprocessableEntity)
	call(t, "PATCH", "/v1/competitions/"+id, alice,
		map[string]any{"votingDeadline": voting.Add(-2 * time.Minute).Format(time.RFC3339)}, asAdmin).
		expect(http.StatusUnprocessableEntity)
	call(t, "PATCH", "/v1/competitions/"+id, alice,
		map[string]any{"startDate": past}, asAdmin).expect(http.StatusUnprocessableEntity)

	// The editor sends every date on every save, cut to the minute.
	start, _ := time.Parse(time.RFC3339, c["startDate"].(string))
	kept := call(t, "PATCH", "/v1/competitions/"+id, alice, map[string]any{
		"description":    "a typo fixed",
		"startDate":      start.Truncate(time.Minute).Format(time.RFC3339),
		"deadline":       deadline.Truncate(time.Minute).Format(time.RFC3339),
		"votingDeadline": voting.Truncate(time.Minute).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusOK).json()
	if kept["deadline"] != c["deadline"] || kept["votingDeadline"] != c["votingDeadline"] || kept["description"] != "a typo fixed" {
		t.Fatalf("an edit that left the dates alone gave %v", kept)
	}

	got := call(t, "PATCH", "/v1/competitions/"+id, alice, map[string]any{
		"deadline":       deadline.Add(time.Hour).Format(time.RFC3339),
		"votingDeadline": voting.Add(time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusOK).json()
	if got["phase"] != "open" {
		t.Fatalf("phase after extension = %v, want open", got["phase"])
	}
	var n int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM admin_audit WHERE target_id=$1::uuid AND action='competition.update' AND actor_id=$2`,
		id, alice).Scan(&n); err != nil || n != 2 {
		t.Fatalf("competition.update audit rows = %d, %v; want one per saved edit", n, err)
	}
}

// After voting closes the result is decided.
func TestHostCannotCancelAfterVotingCloses(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Decided", tale(100), "0")
	grantInitial(t, bob, dave)
	enter(t, bob, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)
	passTime(t, id, "voting_deadline_at")

	call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "no"}, asAdmin).expect(http.StatusUnprocessableEntity)
	assertBalance(t, escrowAccount(id), tale(100))
	assertLedgerIntact(t)
}

// ── listing ─────────────────────────────────────────────────────────────────

// GET /v1/competitions is anonymous and was unpaginated: it selected every
// non-draft competition and then issued one to three more queries per row. A
// handful of concurrent callers could hold every connection in a ten-slot pool
// and take the whole API down, writes included.
func TestPublicCompetitionsIsPaginatedAndConstantQueryCount(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	// Stays under the per-day draft budget, which is itself part of this fix.
	const total = 8
	for i := 0; i < total; i++ {
		openCompetition(t, alice, fmt.Sprintf("Contest %d", i), tale(1), "0")
	}

	// A small page and a large one cost the same number of round trips.
	resetQueryCount()
	small := get(t, "/v1/competitions?limit=2", "").expect(http.StatusOK)
	smallQueries := queryCount()
	if len(small.list()) != 2 {
		t.Fatalf("limit=2 returned %d competitions", len(small.list()))
	}

	resetQueryCount()
	big := get(t, "/v1/competitions?limit=100", "").expect(http.StatusOK)
	bigQueries := queryCount()
	if len(big.list()) != total {
		t.Fatalf("limit=100 returned %d competitions, want %d", len(big.list()), total)
	}
	if bigQueries != smallQueries {
		t.Errorf("query count grew with page size: %d for 2 rows, %d for %d rows",
			smallQueries, bigQueries, total)
	}
	if bigQueries > 4 {
		t.Errorf("a listing took %d queries; it should be a constant handful", bigQueries)
	}

	// Paging walks the whole set exactly once.
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; pages < total+1; pages++ {
		path := "/v1/competitions?limit=3"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		res := get(t, path, "").expect(http.StatusOK)
		for _, row := range res.list() {
			id := row["id"].(string)
			if seen[id] {
				t.Fatalf("competition %s appeared on two pages", id)
			}
			seen[id] = true
		}
		if cursor = res.Header.Get("X-Next-Cursor"); cursor == "" {
			break
		}
	}
	if len(seen) != total {
		t.Errorf("paging saw %d of %d competitions", len(seen), total)
	}

	// The default page is bounded even with no limit given, and a malformed
	// cursor is a client error rather than a 500.
	if n := len(get(t, "/v1/competitions", "").expect(http.StatusOK).list()); n != total {
		t.Errorf("default page returned %d competitions", n)
	}
	get(t, "/v1/competitions?limit=0", "").expect(http.StatusBadRequest)
	get(t, "/v1/competitions?limit=abc", "").expect(http.StatusBadRequest)
	get(t, "/v1/competitions?cursor=not-a-cursor", "").expect(http.StatusUnprocessableEntity)
}

// Paging must not drop the per-row fields the single-competition read returns,
// or the listing quietly becomes a different resource.
func TestCompetitionListingKeepsJoinedAndResults(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Listed", tale(100), "0")
	grantInitial(t, bob, dave)
	enter(t, bob, id)
	registerVoter(t, dave, id)
	advance(t, alice, id, "voting")
	call(t, "PUT", "/v1/competitions/"+id+"/ballots/me", dave,
		map[string]any{"submissionIds": []string{bob}}).expect(http.StatusNoContent)
	passTime(t, id, "voting_deadline_at")
	call(t, "POST", "/v1/competitions/"+id+"/settle", alice, nil).expect(http.StatusOK)

	listed := get(t, "/v1/competitions", bob).expect(http.StatusOK).list()
	if len(listed) != 1 {
		t.Fatalf("expected 1 competition, got %d", len(listed))
	}
	row := listed[0]
	if row["isJoined"] != true {
		t.Errorf("isJoined = %v for an entrant", row["isJoined"])
	}
	results, ok := row["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("settled competition listed without its results: %v", row["results"])
	}
	if results[0].(map[string]any)["userId"] != bob {
		t.Errorf("winner row = %v", results[0])
	}
	// A different viewer sees the same record with their own membership.
	other := get(t, "/v1/competitions", carol).expect(http.StatusOK).list()[0]
	if other["isJoined"] != false {
		t.Errorf("isJoined = %v for a non-entrant", other["isJoined"])
	}
}

// Creating drafts is metered per day; editing one is not.
func TestCompetitionDraftsAreRateLimited(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	var last string
	for i := 0; i < 10; i++ {
		last = newDraft(t, alice, fmt.Sprintf("Draft %d", i), tale(1), "0")["id"].(string)
	}
	call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "One too many", "description": "d", "category": "flash-fiction",
		"tags": []string{"x"}, "prizeAmount": tale(1), "creatorName": "Alice",
	}, asAdmin).expect(http.StatusTooManyRequests)

	// Revising an existing draft still works — the budget is on creation.
	call(t, "POST", "/v1/competition-drafts?competitionId="+last, alice, map[string]any{
		"title": "Revised", "description": "d", "category": "flash-fiction",
		"tags": []string{"x"}, "prizeAmount": tale(1), "creatorName": "Alice",
	}, asAdmin).expect(http.StatusCreated)
}

// ── phase machine and routing ───────────────────────────────────────────────

func TestCompetitionAdvanceRejectsIllegalTransitions(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Phases", tale(100), "0")

	// open -> settled is not a legal hop; settlement has its own endpoint.
	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "settled"}).expect(http.StatusUnprocessableEntity)
	// Nor backwards.
	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "draft"}).expect(http.StatusUnprocessableEntity)

	advance(t, alice, id, "voting")
	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "open"}).expect(http.StatusUnprocessableEntity)

	call(t, "POST", "/v1/competitions/"+id+"/advance", bob,
		map[string]any{"targetPhase": "cancelled"}).expect(http.StatusForbidden)
}

// /advance used to apply any phase the caller named, which gave every
// money-moving transition a second door with no money logic behind it. A
// draft could be opened without escrowing the prize and an open competition
// "cancelled" without refunding the entry fees it had collected.
func TestAdvanceCannotOpenAnUnfundedDraft(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	draft := newDraft(t, alice, "Never funded", tale(500), tale(10))
	id := draft["id"].(string)

	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "open"}).expect(http.StatusUnprocessableEntity)

	still := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if still["phase"] != "draft" {
		t.Fatalf("phase = %v, want draft", still["phase"])
	}
	// The prize was never escrowed, which is precisely why the competition
	// must not be reachable by entrants.
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")

	// Publishing is the door that funds it.
	call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK)
	assertBalance(t, escrowAccount(id), tale(500))
	assertLedgerIntact(t)
}

func TestAdvanceCannotCancel(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "No silent cancel", tale(100), tale(10))
	grantInitial(t, bob)
	enter(t, bob, id)

	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "cancelled"}).expect(http.StatusUnprocessableEntity)

	open := get(t, "/v1/competitions/"+id, alice).expect(http.StatusOK).json()
	if open["phase"] != "open" {
		t.Fatalf("phase = %v, want open", open["phase"])
	}
	assertBalance(t, escrowAccount(id), tale(110))
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))

	// The real cancel endpoint refunds, which is the whole reason /advance
	// must not be able to reach the phase.
	call(t, "POST", "/v1/competitions/"+id+"/cancel", alice,
		map[string]any{"reason": "changed my mind"}, asAdmin).expect(http.StatusOK)
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")
	assertLedgerIntact(t)
}

// Only the clock decides. A target is accepted as an assertion about the
// transition already due, and rejected otherwise.
func TestAdvanceOnlyFollowsTheClock(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	now := time.Now().UTC()
	draft := call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "Opens later", "description": "d", "category": "flash-fiction",
		"tags":        []string{"x"},
		"startDate":   now.Add(time.Hour).Format(time.RFC3339),
		"deadline":    now.Add(2 * time.Hour).Format(time.RFC3339),
		"prizeAmount": tale(10), "creatorName": "Alice",
		"votingDeadline": now.Add(3 * time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusCreated).json()
	id := draft["id"].(string)
	published := call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK).json()
	if published["phase"] != "scheduled" {
		t.Fatalf("a future start should publish as scheduled, got %v", published["phase"])
	}

	// Nothing is due yet: an empty target is a no-op, a named one is refused.
	idle := call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{}).expect(http.StatusOK).json()
	if idle["phase"] != "scheduled" {
		t.Errorf("advance moved a competition whose start has not arrived: %v", idle["phase"])
	}
	call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "open"}).expect(http.StatusUnprocessableEntity)

	// Bringing the start forward is a host action with its own endpoint; once
	// it is in the past the same advance call performs the transition.
	call(t, "PATCH", "/v1/competitions/"+id, alice, map[string]any{
		"startDate": now.Add(-time.Minute).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusOK)
	opened := call(t, "POST", "/v1/competitions/"+id+"/advance", alice,
		map[string]any{"targetPhase": "open"}).expect(http.StatusOK).json()
	if opened["phase"] != "open" {
		t.Fatalf("phase = %v, want open", opened["phase"])
	}
}

// scheduleCompetition publishes a competition that starts in the future, so it
// lands in "scheduled" rather than "open".
func scheduleCompetition(t *testing.T, uid, title string) string {
	t.Helper()
	grantInitial(t, uid)
	now := time.Now().UTC()
	draft := call(t, "POST", "/v1/competition-drafts", uid, map[string]any{
		"title": title, "description": "d", "category": "flash-fiction",
		"tags":        []string{"x"},
		"startDate":   now.Add(time.Hour).Format(time.RFC3339),
		"deadline":    now.Add(2 * time.Hour).Format(time.RFC3339),
		"prizeAmount": tale(10), "creatorName": "Alice",
		"votingDeadline": now.Add(3 * time.Hour).Format(time.RFC3339),
	}, asAdmin).expect(http.StatusCreated).json()
	id := draft["id"].(string)
	published := call(t, "POST", "/v1/competition-publish", uid,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK).json()
	if published["phase"] != "scheduled" {
		t.Fatalf("a future start should publish as scheduled, got %v", published["phase"])
	}
	return id
}

// passTime moves a competition's clock into the past directly, standing in for
// the start time or deadline arriving with nobody touching the service. Going
// through PATCH would not reproduce the bug, because the request itself sweeps.
func passTime(t *testing.T, id, column string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE competitions SET `+column+`=now()-interval '1 minute' WHERE id=$1`, id); err != nil {
		t.Fatalf("backdate %s: %v", column, err)
	}
}

// The reported bug: a competition published ahead of its start date sat in
// "scheduled" forever. Nothing advanced it — no scheduler existed, and
// AdvanceCompetition is creator-or-admin gated — while SubmitCompetition
// requires "open", so every entry was refused and the UI hid the button.
// Reading the competition now carries it forward on its own.
func TestScheduledCompetitionOpensWithoutAManualAdvance(t *testing.T) {
	reset(t)
	id := scheduleCompetition(t, alice, "Starts soon")
	passTime(t, id, "start_at")

	got := get(t, "/v1/competitions/"+id, bob).expect(http.StatusOK).json()
	if got["phase"] != "open" {
		t.Fatalf("a read should open a competition whose start has passed, got %v", got["phase"])
	}

	// The entry that used to be refused now lands, with no advance call.
	enter(t, bob, id)

	// The far side of the window closes on its own too.
	passTime(t, id, "deadline_at")
	if closed := get(t, "/v1/competitions/"+id, bob).expect(http.StatusOK).json(); closed["phase"] != "voting" {
		t.Fatalf("a read past the deadline should move to voting, got %v", closed["phase"])
	}
}

// The sweep must never open a draft. A draft holds no escrow — only publishing
// escrows the prize — so opening one would let it take entry fees against a
// prize that was never funded.
func TestSweepLeavesUnpublishedDraftsAlone(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	id := newDraft(t, alice, "Never published", tale(10), tale(0))["id"].(string)
	// newDraft already starts an hour ago; make the deadline stale as well so
	// both arms of the sweep would match if phase were not checked.
	passTime(t, id, "deadline_at")

	// Any competition request runs the sweep.
	get(t, "/v1/competitions", alice).expect(http.StatusOK).list()

	drafts := get(t, "/v1/me/competitions/drafts", alice).expect(http.StatusOK).list()
	if len(drafts) != 1 || drafts[0]["id"] != id {
		t.Fatalf("the sweep moved an unpublished draft out of draft: %v", drafts)
	}
}

// Defence in depth: even if a competition were opened without its prize in
// escrow, it must not be able to take an entry fee it could never pay out
// against.
func TestSubmitRejectsUnfundedCompetition(t *testing.T) {
	reset(t)
	id := openCompetition(t, alice, "Escrow drained", tale(100), tale(10))
	grantInitial(t, bob)
	// Empty the escrow behind the API's back to stand in for a competition
	// that reached "open" without being funded.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE token_accounts SET balance=0 WHERE account_id=$1`, escrowAccount(id)); err != nil {
		t.Fatal(err)
	}

	story := newStory(t, bob, "bob's entry")
	call(t, "PUT", "/v1/competitions/"+id+"/join", bob, nil).expect(http.StatusNoContent)
	call(t, "POST", "/v1/competitions/"+id+"/submissions/me", bob,
		map[string]any{"storyId": story["id"]}).expect(http.StatusUnprocessableEntity)

	// The rejection must be complete: no fee taken, no submission recorded.
	assertBalance(t, userAccount(bob), tale(initialGrantTale))
	if subs := get(t, "/v1/competitions/"+id+"/submissions", bob).
		expect(http.StatusOK).list(); len(subs) != 0 {
		t.Errorf("a rejected submission was recorded: %d entries", len(subs))
	}
	// Undo the injected corruption before the invariant check, which would
	// otherwise flag the escrow this test emptied by hand.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE token_accounts SET balance=$2::numeric WHERE account_id=$1`,
		escrowAccount(id), tale(100)); err != nil {
		t.Fatal(err)
	}
	assertLedgerIntact(t)
}

func TestCompetitionDiscardDraft(t *testing.T) {
	reset(t)
	grantInitial(t, alice)
	draft := newDraft(t, alice, "Throwaway", tale(10), "0")
	id := draft["id"].(string)

	// Someone else cannot discard it.
	call(t, "DELETE", "/v1/competitions/"+id, bob, nil, asAdmin).expect(http.StatusForbidden)

	call(t, "DELETE", "/v1/competitions/"+id, alice, nil, asAdmin).expect(http.StatusNoContent)
	get(t, "/v1/competitions/"+id, alice).expect(http.StatusNotFound)

	// A published competition is not a draft and cannot be discarded.
	live := openCompetition(t, alice, "Live", tale(10), "0")
	call(t, "DELETE", "/v1/competitions/"+live, alice, nil).expect(http.StatusForbidden)
}

func TestCompetitionUnknownAndMalformedIDs(t *testing.T) {
	reset(t)

	// A malformed id must 404 rather than blowing up the uuid cast with a 500.
	get(t, "/v1/competitions/not-a-uuid", alice).expect(http.StatusNotFound)
	get(t, "/v1/competitions/11111111-1111-1111-1111-111111111111", alice).
		expect(http.StatusNotFound)
	call(t, "PUT", "/v1/competitions/not-a-uuid/join", alice, nil).expect(http.StatusNotFound)
	call(t, "POST", "/v1/competitions/11111111-1111-1111-1111-111111111111/settle",
		alice, nil).expect(http.StatusNotFound)

	// Empty collections serialize as [], never null.
	get(t, "/v1/competitions", alice).expect(http.StatusOK).list()
	get(t, "/v1/me/competitions/drafts", alice).expect(http.StatusOK).list()
	// A submission list for an id that does not exist is a 404, not an empty
	// array: the list is gated on being able to read the competition, so it
	// cannot answer for one that is not there.
	get(t, "/v1/competitions/11111111-1111-1111-1111-111111111111/submissions", alice).
		expect(http.StatusNotFound)
}

func TestCompetitionFullLifecycle(t *testing.T) {
	reset(t)
	grantInitial(t, alice, bob, carol, dave)
	now := time.Now().UTC()

	expectPhase := func(step string, got map[string]any, want string) {
		t.Helper()
		if got["phase"] != want {
			t.Fatalf("%s: phase = %v, want %s", step, got["phase"], want)
		}
	}

	draft := call(t, "POST", "/v1/competition-drafts", alice, map[string]any{
		"title": "Lifecycle", "description": "d", "category": "flash-fiction",
		"tags":           []string{"x"},
		"startDate":      now.Add(time.Hour).Format(time.RFC3339),
		"deadline":       now.Add(2 * time.Hour).Format(time.RFC3339),
		"votingDeadline": now.Add(3 * time.Hour).Format(time.RFC3339),
		"prizeAmount":    tale(100),
		"entryFee":       tale(10),
		"creatorName":    "Alice",
	}, asAdmin).expect(http.StatusCreated).json()
	id := draft["id"].(string)
	path := "/v1/competitions/" + id
	expectPhase("draft", draft, "draft")
	get(t, path, bob).expect(http.StatusNotFound)
	assertBalance(t, userAccount(alice), tale(initialGrantTale))
	assertBalance(t, escrowAccount(id), "0")

	published := call(t, "POST", "/v1/competition-publish", alice,
		map[string]any{"competitionId": id}, asAdmin).expect(http.StatusOK).json()
	expectPhase("publish", published, "scheduled")
	expectPhase("scheduled read", get(t, path, bob).expect(http.StatusOK).json(), "scheduled")
	assertBalance(t, userAccount(alice), tale(initialGrantTale-100))
	assertBalance(t, escrowAccount(id), tale(100))

	early := newStory(t, bob, "Too early")
	call(t, "PUT", path+"/join", bob, nil).expect(http.StatusNoContent)
	call(t, "POST", path+"/submissions/me", bob,
		map[string]any{"storyId": early["id"]}).expect(http.StatusForbidden)
	assertBalance(t, userAccount(bob), tale(initialGrantTale))

	passTime(t, id, "start_at")
	expectPhase("open", get(t, path, bob).expect(http.StatusOK).json(), "open")

	enter(t, bob, id)
	enter(t, carol, id)
	registerVoter(t, dave, id)
	agedProfile(t, bob)
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))
	assertBalance(t, userAccount(carol), tale(initialGrantTale-10))
	assertBalance(t, escrowAccount(id), tale(120))

	ballot := path + "/ballots/me"
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{carol}}).
		expect(http.StatusUnprocessableEntity)
	call(t, "POST", path+"/settle", alice, nil).expect(http.StatusUnprocessableEntity)

	open := get(t, path, alice).expect(http.StatusOK).json()
	if open["submissionCount"].(float64) != 2 || open["entryFeesHeld"] != tale(20) {
		t.Errorf("open competition = submissions %v, fees held %v; want 2 and %s",
			open["submissionCount"], open["entryFeesHeld"], tale(20))
	}

	passTime(t, id, "deadline_at")
	expectPhase("voting", get(t, path, bob).expect(http.StatusOK).json(), "voting")

	late := newStory(t, dave, "Too late")
	call(t, "POST", path+"/submissions/me", dave,
		map[string]any{"storyId": late["id"]}).expect(http.StatusForbidden)

	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{carol}}).
		expect(http.StatusNoContent)
	call(t, "PUT", ballot, bob, map[string]any{"submissionIds": []string{carol}}).
		expect(http.StatusNoContent)
	voting := get(t, path, alice).expect(http.StatusOK).json()
	if voting["ballotCount"].(float64) != 2 {
		t.Errorf("ballotCount = %v, want 2", voting["ballotCount"])
	}
	assertBalance(t, escrowAccount(id), tale(120))

	passTime(t, id, "voting_deadline_at")
	settled := call(t, "POST", path+"/settle", alice, nil).expect(http.StatusOK).json()
	expectPhase("settle", settled, "settled")
	if settled["resultsDigest"] == "" || settled["resultsDigest"] == nil {
		t.Errorf("settlement must record a results digest")
	}
	results := settled["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("expected 2 ranked results, got %d", len(results))
	}
	if top := results[0].(map[string]any); top["userId"] != carol ||
		top["rank"].(float64) != 1 || top["amount"] != tale(100) {
		t.Errorf("winner row = %v", top)
	}
	if runner := results[1].(map[string]any); runner["userId"] != bob || runner["amount"] != "0" {
		t.Errorf("runner-up row = %v", runner)
	}

	assertBalance(t, userAccount(carol), tale(initialGrantTale-10+100))
	assertBalance(t, userAccount(bob), tale(initialGrantTale-10))
	assertBalance(t, userAccount(dave), tale(initialGrantTale))
	assertBalance(t, userAccount(alice), tale(initialGrantTale-100+18))
	assertBalance(t, platformAccount(), tale(2))
	assertBalance(t, escrowAccount(id), "0")

	final := get(t, path, bob).expect(http.StatusOK).json()
	expectPhase("settled read", final, "settled")
	if final["entryFeesHeld"] != "0" {
		t.Errorf("entryFeesHeld after settlement = %v", final["entryFeesHeld"])
	}

	again := call(t, "POST", path+"/settle", alice, nil).expect(http.StatusOK).json()
	expectPhase("second settle", again, "settled")
	call(t, "POST", path+"/cancel", alice,
		map[string]any{"reason": "too late"}, asAdmin).expect(http.StatusUnprocessableEntity)
	call(t, "PUT", ballot, dave, map[string]any{"submissionIds": []string{bob}}).
		expect(http.StatusUnprocessableEntity)
	assertBalance(t, userAccount(carol), tale(initialGrantTale-10+100))
	assertBalance(t, escrowAccount(id), "0")

	assertLedgerIntact(t)
}
