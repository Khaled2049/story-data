# story-data service guide

`story-data` is TheTaleTribe's PostgreSQL-backed HTTP service for product data
that benefits from relational integrity, transactions, public reads, and vector
search. It is the system of record for the domains migrated from Firestore.

Firebase is still part of the product: Firebase Authentication establishes user
identity, while Firestore remains in use for legacy-only features, MCP OAuth
state, Brain memory, and encrypted BYOK settings. The browser never connects
to PostgreSQL or Neon directly.

## Request flow

```text
React client
  │ Firebase ID token (or local emulator identity)
  ▼
story-data HTTP API ──► auth verifier ──► handlers ──► store / transactions
                                                     │
                                                     ▼
                                                PostgreSQL / pgvector
                                                     │
                                      indexing_outbox│
                                                     ▼
                                           taleTribe-agents index worker
                                                     │
                                                     ▼
                                           story_vector_chunks embeddings
```

In local development, Vite proxies `/story-data` to `http://localhost:8084`.
The frontend sends its Firebase token. In `AUTH_MODE=dev`, the service also
accepts `X-User-ID`, which makes direct local API checks convenient.

## Ownership and boundaries

| Component | Owns |
| --- | --- |
| `story-data` | Migrated stories, chapters, worldbuilding, public reads, social data, profiles, reading history, guestbooks, book clubs, competitions, token ledger, and the indexing outbox. |
| Firebase Auth | Identity and ID tokens. |
| Firestore | Unmigrated/legacy data and Firebase-specific features. |
| `taleTribe-agents` | AI workflows and the worker that creates pgvector embeddings from the outbox. |
| `creditProxy` | LLM request metering, credit reservation, and provider routing. |

Do not add browser-to-database access or new Firestore writes for a domain
already owned by this service.

## Code layout

```text
cmd/api/                 process startup, connection retry, and migrations
internal/config/         environment-variable configuration
internal/auth/           Firebase token and local development identity checks
internal/httpapi/        route dispatch, request decoding, and HTTP responses
internal/httpapi/e2e/    black-box suite: real router, real store, real SQL
internal/store/          SQL queries, transactions, authorization checks, DTOs
migrations/              ordered PostgreSQL schema migrations
openapi/openapi.yaml     API contract for consumers
terraform/               production infrastructure configuration
```

Keep HTTP handlers thin. Authorization, SQL, transaction boundaries, and data
invariants belong in `internal/store`.

Tests for the HTTP surface live in `internal/httpapi/e2e`, a separate package
that reaches the service only the way a client does — over HTTP, through the
exported constructor. Put a new endpoint's tests there. A test that needs an
unexported symbol goes beside the code it covers instead
(`internal/httpapi/errors_test.go` is the current example). The suite needs a
PostgreSQL server; it creates its own throwaway database and never touches the
dev one.

## Data model and migrations

Migrations are ordered and immutable. They run under PostgreSQL advisory lock
`82104231`, which makes concurrent runs safe. To run only migrations:

```sh
go run ./cmd/api migrate
```

Locally the API also migrates on startup (`MIGRATE_ON_START`, default true).
In production and on Cloud Run it defaults to false and `true` is refused, and
a Cloud Run service must set `AUTH_MODE=production` explicitly or it does not
start. The API logs in as `story_data_api`, which cannot run DDL, and the
deploy runs the `novelsync-story-data-migrate` job as the schema owner first.
The API then only checks that the database has reached its newest migration,
and refuses to start if it has not.

### Database roles

Every direct database user has its own login in a group created by migration
`000048`: `story_data_app` (the API and `sync-recs`), `story_data_agents`
(taleTribe-agents) and `story_data_recs` (taleTribe-recs). Only the migrate
job holds the owner credential. `story_data_agents` is granted named tables,
so a migration that adds a table agents must query also grants it there;
`story_data_app` picks up new tables through default privileges.
`e2e/service_roles_test.go` pins all three. `terraform/database.tf` creates
the logins with SQL (never Neon's console or API, which would add them to
`neon_superuser`) and writes their URLs to Secret Manager, keeping passwords
out of state. In production the API also refuses to start if its own login is
over-privileged (`store.CheckRuntimeRole`). See
[database-roles.md](database-roles.md).

Migration groups correspond to product domains:

| Migration | Domain |
| --- | --- |
| `000001` | Story workspace and chapters |
| `000002` | Characters, places, plots, events, and relationships |
| `000003` | AI context, indexing outbox, and pgvector chunks |
| `000004`–`000006` | Public reads, social interactions, and profiles |
| `000007` | Reading progress/history |
| `000008`–`000010` | Guestbooks, book clubs, and competitions/token ledger |
| `000011`–`000018` | Competition repair, quotas, validation ceilings, profile names, and public search |
| `000019`–`000021` | Recommendation schema, restricted service role, and catalog-read grant |
| `000022`–`000023` | Per-user and platform-wide recommendation LLM budgets |
| `000024`–`000026` | Assistant threads, optional submission story, and story comments |
| `000027` | Guestbook author-feed and reply-parent indexes |
| `000028` | Tag URL-form index for public tag listings |
| `000029` | Versioned writer agreement records |
| `000030` | Per-story paragraph style |
| `000031`–`000032` | Story completion status and reader update; per-chapter publication and `public_updated_at` |
| `000033`–`000037` | Admin story and competition listings, admin audit log, user bans |
| `000038` | Plot events link to a chapter by `chapter_id`, and carry a writer-set `status` |
| `000039` | `chapter_position`: an event's place among its chapter's planned events |
| `000040` | Plot event dependencies are `requires` only, with `out_of_order_ok` |
| `000041`–`000042` | Plot events lose `tension_level`, `time_constraint` and dependencies (`plot_event_dependencies`) |
| `000043`–`000047` | Story voice profiles, note history, passive learning and its rate state (`000046` added a chapter-save job queue; `000047` drops it and adds the learning claim) |
| `000049` | An assistant thread's chosen `model` |
| `000050` | Story memory (`story_memory`) |
| `000051` | An assistant thread's `plan_mode` |
| `000052` | Assistant checkpoints (`assistant_checkpoints`) |
| `000053` | An assistant thread's `edit_mode` |
| `000054` | An assistant thread's `/compact` summary (`summary`, `summary_through`) |
| `000055` | An assistant thread's `history_generation`, bumped by each truncation |
| `000061` | Paragraph comments: anchor columns on `story_comments` |
| `000062` | Comment tombstones (`removed_at`, `removed_by`), `stories.paragraph_comments_open`, the `comment.remove` audit action |
| `000063` | Onboarding tour progress (`user_tours`) |
| `000064` | The `competition.update` and `competition.host_cancel` audit actions |

**Plot events and chapters.** An event's `chapterId` is a chapter of the same
story or null (unassigned); the store checks this before writing. Deleting a
chapter unassigns its events and bumps their revision, so a client still
holding the old `chapterId` gets a 409. `status` is `planned`, `in_progress` or
`written`, set only by the writer. Reordering or deleting events moves
positions without bumping event revisions: order is guarded by the plot line's
revision, and a bump would refuse content saves already in flight.

Events have two separate orders: `position` within their plot line and
`chapter_position` among their chapter's events across plot lines (null when
unassigned). Assigning a chapter through `PATCH` appends to it. Two endpoints
change order:

- `POST /v1/stories/{id}/plots/chapter-order` `{chapterId, orderedIds}` sets a
  chapter's order. `orderedIds` must include every event already in the chapter
  (otherwise 409, the caller's view is stale) and may include events from other
  chapters or none, which move in in the same transaction. A moved-in event's
  `chapterId` changed, so its revision is bumped; a pure reorder bumps nothing.
- `POST /v1/stories/{id}/plots/{lineId}/events/{eventId}/move`
  `{toPlotLineId, toIndex}` with the event's revision as `If-Match` moves it to
  another plot line, renumbering both lines and bumping both lines' revisions.
  The event's own revision is untouched: its plot line is not part of its content.

Both return every plot line.

Template creation uses `POST /v1/stories/{id}/plots/{lineId}/events/batch`
with `{events: [...]}` to append 1–50 events, or
`POST /v1/stories/{id}/plots/with-events` with `{line, events}` to create a
line and up to 50 events. Each request writes its events and indexing outbox
entries in one transaction. A failed event leaves no part of the batch behind.

When adding a feature, create a new migration rather than editing an existing
file. Schema writes that need fresh AI context must enqueue an
`indexing_outbox` event in the same logical write path.

## Authentication and authorization

Production configuration uses:

```text
AUTH_MODE=production
FIREBASE_PROJECT_ID=<Firebase project id>
DATABASE_URL=<managed PostgreSQL/Neon connection string>
```

The client uses `Authorization: Bearer <Firebase ID token>`. The auth verifier
extracts the Firebase UID; store methods use it to enforce ownership and other
permissions. Never trust client-supplied owner IDs.

`AUTH_MODE=dev` is for local development only. It accepts `X-User-ID` and
`X-Admin: true` so scripts can exercise protected routes without external
token verification.

### Service callers

A backend that holds a user's uid but not their Firebase token (the MCP server
and the Story Assistant in taleTribe-agents) asserts the uid in `X-User-ID`
and proves its own identity separately:

- **Production**: `X-Service-Authorization: Bearer <Google ID token>`, fetched
  from the Cloud Run metadata server. `internal/auth` checks the signature
  against Google's keys, the expiry, an issuer of `accounts.google.com`, an
  audience in `SERVICE_AUDIENCES` (this service's URLs) and a verified email in
  `SERVICE_ACCOUNTS`. Either list empty disables the path. `SERVICE_TOKEN` is
  refused: startup fails with it set, and a request carrying `X-Service-Token`
  gets `401`.
- **Dev**: `X-Service-Token` matching `SERVICE_TOKEN`, since there is no
  metadata server locally. Empty disables it.

Either way the request is then held to the same rules
(`internal/httpapi/service_scope.go`):

- **Route allowlist.** `serviceRoutes` lists the method and path pairs those
  two callers use. Anything else is `403` before routing, public routes
  included. Add a route there only when a caller needs it.
- **Owner only.** On any `/v1/stories/{id}/...` path, `Server.user` requires
  the asserted uid to own the story (`Store.RequireStoryOwner`), so a service
  does not get the public reader's access to other people's published
  stories. A story the uid does not own is `404`.
- **Never admin**, whatever `X-Admin` says, and bans apply as for any user.
- A present but invalid credential is `401` and never falls through to the
  user paths.

The access log records `auth=service` and the verified account in `caller`.

**What this does not stop:** a compromised agents runtime can still assert any
uid on the allowlisted routes. That risk is accepted rather than designed out,
because the same runtime's `agents_service` database login already reads every
story's content for indexing. Detection stands in for prevention:
`terraform/alerts.tf` builds log metrics from those fields and alerts when
service calls span more than `alert_service_uids_per_hour` distinct uids, or
are refused more than `alert_service_denials_per_10m` times. Alerts email the
`ALERT_EMAIL` GitHub secret's address, and only show in the console when it is
unset. Raise the thresholds as real traffic arrives; a legitimate burst of
assistant users looks the same as an attack to the first alert.

### Story moderation

`/v1/admin/*` requires a verified Firebase `admin: true` claim on every
request (or `X-Admin: true` with a user ID in local dev auth). These routes
verify the ID token with the revocation check, so `npm run unset-admin` (which
also revokes the user's sessions) cuts access off immediately rather than when
the token expires; it costs one Firebase Auth lookup per admin request. It lists stories
from every author, including drafts, with cursor pagination, `q` search and
`status=draft|ongoing|completed` filtering. The detail and chapter routes below
it let an admin review private content; ordinary story and public reader routes
keep their existing visibility rules. Moderation reads return `Cache-Control:
no-store`. Service callers cannot claim admin access.

`DELETE /v1/admin/stories/{id}` requires the current story `If-Match` revision
and reuses owner deletion, including the active competition entry restriction
and cascading cleanup.

Admin access to other users' content is recorded in `admin_audit` (actor uid,
action, target ID, JSON detail, time): `story.view`, `chapter.view`,
`competition.view`, `story.delete`, `competition.delete` and `comment.remove`
(`DELETE /v1/admin/comments/{id}`, whose detail keeps the removed text). A delete writes its
row in the same transaction, so a refused delete leaves none; a view returns no
content if its row cannot be written. Listings are not recorded. The frontend provides `/admin/stories`
and `/admin/stories/{id}` (`/admin` redirects to the story list), with an Admin
link shown only to admins and explicit
confirmation before permanent deletion. This MVP provides story review and
deletion for investigating reports; it does not create a report inbox.

### Member directory for admins

`GET /v1/admin/members` lists every member with a public profile, newest
first, with `q` (username or name substring, or exact user ID), `limit` and
`cursor`. Each row carries `storyCount`, which includes drafts, and
`publishedStoryCount`. It reads `public_profiles` only: emails and the admin
claim live in Firebase Auth and are not returned. The frontend page is
`/admin/members`.

`GET /v1/admin/members/{userId}/usage?from=&to=` returns that member's daily
AI counters kept here, counts only: `indexingPasses` (`indexing_usage`) and
`recsSearches`/`recsExplains` (`recommendations.llm_usage`). Inclusive UTC
days, the last 30 by default, at most 90 (`422` otherwise), every day present.
The admin AI usage page combines it with creditProxy's ledger.

`PUT /v1/admin/members/{userId}/ban` (`{reason}`, at most 500 characters) and
`DELETE` on the same path ban a member and lift the ban (`user_bans`). Every
route that resolves the caller through `Server.user` checks the table, one
primary-key lookup, and answers `403 account suspended`, including the MCP
server's and the assistant's service path. Public reads stay open, and the member's published
stories stay up. An admin cannot ban themselves (`422`). The frontend's
`setUserBan` Function also disables the Firebase account and revokes its
sessions; this table is what refuses the ID token they already hold, which
stays valid for up to an hour.

### Competition read visibility

The dedicated moderation routes `/v1/admin/competitions` and
`/v1/admin/competitions/{id}` allow verified admins to list and review all
competitions, including drafts. These routes return `Cache-Control: no-store`
and preserve the embargo on unsettled vote tallies. The list accepts `q`,
`phase`, `limit` and `cursor`, returning `{competitions,nextCursor}`. Besides
the phases, `phase=awaiting-settlement` lists competitions in `voting` past their
voting deadline: the ones settle-on-read has not reached because nobody has
opened them. Admin reads never settle, so that list stays accurate.
`POST /v1/admin/competitions/{id}/settle` settles one (still refused before the
voting deadline), and `POST /v1/admin/competitions/settle-due` settles every
overdue one, returning `{settled,failed}` as ids only; failure detail goes to
the log. Each settlement writes a `competition.settle` row to `admin_audit` in
the same transaction as the payout, so a refused or failed settle leaves no
audit row and a payout never lacks one.
`POST /v1/admin/competitions/{id}/cancel` with `{reason}` cancels a competition
that has not settled: a reason of 1 to 500 characters is required, and the
refund, the cancelled phase and a `competition.cancel` audit row commit
together. Only the admin read returns `cancellationReason`; readers never see
it. Admins may
delete an unpublished draft through `DELETE /v1/admin/competitions/{id}`;
published competitions return `409` and must use the existing cancellation and
refund flow. `/admin/competitions` is the matching protected frontend table.
These explicit moderation exceptions do not change ordinary reader visibility:

A published competition is readable by anyone, including anonymous callers —
that is the public contest page. A **draft** is its author's private working
copy and answers only to them; every other caller, admin included, gets `404`
rather than `403`, because confirming that a draft id exists is itself the
disclosure. `GET /v1/competitions/{id}/submissions` **requires
authentication** and is gated on the same rule: the list carries the Firebase
uid of every entrant, which joins directly against the public profile
directory. The guard lives in `GetCompetition`/`ListSubmissions`, not in the
internal `competition()` helper, which every store method uses with the acting
user and must keep working for an admin operating on someone else's record.

### Who may host

Only admins may host a competition. `POST /v1/competition-drafts` and
`POST /v1/competition-publish` return `403` to anyone else; the check is in
`SaveDraft` and `PublishCompetition`. A host holds the prize escrow and takes a
share of entry fees, so the frontend hiding its host controls from non-admins is
not enough on its own. Admin comes from the Firebase `admin` claim in
production and from `X-Admin: true` under `AUTH_MODE=dev`. Every other host
action is already limited to a draft's creator, so it inherits the rule.

### Competition voter eligibility

Casting a competition ballot needs more than a valid token, because a ballot
decides a winner-take-all prize and Firebase sign-up is free and unverified. A
voter must have **joined** the competition — registration closes when entries
do — and must hold a **public profile** at least `VOTER_MIN_PROFILE_AGE` old
(default 24h, a Go duration such as `48h`). Set it to `0` in local stacks so a
freshly seeded account can vote; a malformed value fails startup rather than
silently reverting to the default. Ballot size is capped per competition by
`competitions.max_votes_per_user`.

The **creator** may not join their own competition (`403`), and so can neither
enter nor vote in it. They take the host share of entry fees, or the prize back
when nobody wins, so they must have no say in the result.

When a competition settles with a winner, the entry fees are split between the
host and the platform. When it settles with no votes, every held fee goes back
to whoever paid it and the prize to the host, with no platform share, as on a
cancellation.

### Host actions on a competition

Hosting is an admin power, so saving, publishing, editing, discarding and
cancelling need a current admin claim as well as being the creator. The claim
is checked with the same revocation check as `/v1/admin/*`.

- `PATCH /v1/competitions/{id}` can move the entry and voting deadlines later,
  never earlier, and cannot change the start date once entries are open. A date
  in the same minute as the stored one counts as unchanged. Each edit writes a
  `competition.update` audit row.
- `POST /v1/competitions/{id}/cancel` is refused (`422`) from
  `voting_deadline_at` on. It writes a `competition.host_cancel` audit row. An
  admin who must cancel later, or someone else's competition, uses the admin
  route, which requires a reason.

Settling and advancing stay open to the creator: both only do what the clock
already allows, and any read does the same.

### Competition voting deadline

`voting_deadline_at` is enforced, judged on the database clock. A competition
stays in `voting` until it is settled, so the phase alone does not say whether
voting is open:

- `CastBallot` refuses (`422`) once `now() >= voting_deadline_at`, including a
  recast of an existing ballot.
- `SettleCompetition` refuses (`422`) while `now() < voting_deadline_at`, for
  the creator and admins alike, since the ballots are not all in.
  `CancelCompetition`, which refunds every fee, is the way to end one early.

Settlement re-reads the competition under a row lock inside its transaction,
so it is idempotent under a race as well as on retry: a settle that waited on
one which committed returns the settled competition and writes nothing.

### Settling due competitions

`SweepDuePhases` deliberately stops at `voting`: settling tallies ballots and
moves money, so it does not run against every competition before every request.
Nothing runs on a schedule either. A competition settles in one of three ways:

- **On read.** `GET /v1/competitions/{id}` and `GET /v1/competitions` settle any
  competition they are about to return that is in `voting` past its
  `voting_deadline_at` (`Store.SettleIfDue`, called from `settleOnRead` in
  `internal/httpapi/competitions.go`), then re-read it, so the first reader after
  the deadline sees the results. The list settles only the page it returns. It
  happens once per competition; concurrent readers are safe because settlement
  is idempotent under a race. A failure is logged and the read still succeeds
  with the competition in `voting`; the next read retries it.
- **By the creator or an admin,** through `POST /v1/competitions/{id}/settle`,
  once the deadline has passed. The frontend offers this as a button.
- **From the admin page,** one at a time or all overdue at once, through the
  admin routes in "Competition read visibility" above. These are audited.
- **By hand,** with the `settle-due` command, for competitions nobody has
  opened since their deadline:

  ```bash
  story-data settle-due      # or: go run ./cmd/api settle-due
  ```

  `Store.SettleDue` sweeps first, since a competition nobody has requested since
  its entry deadline still reads `open`. It then settles every competition in
  `voting` whose `voting_deadline_at` has passed (`ListDueSettlements`), each in
  its own transaction. A failure is logged and skipped, the rest still settle,
  and the command exits non-zero. A second run with nothing due changes nothing.

Settling on read means a winner is paid only once someone looks at the
competition or the list after the deadline. That trades payout latency for
having no scheduled job keeping the database awake. If timing matters more
later, run `settle-due` on a schedule; the command is ready for it.

## Errors, logging and lifecycle

**Error mapping** lives in `respond` (`internal/httpapi/server.go`). The store's
sentinel errors map to their status codes; anything else falls through
`translatePgError`, which turns the constraint violations a bad request can
provoke into the 4xx they are — check/not-null/invalid-text/truncation/numeric
range to `422`, foreign key to `404`, unclaimed unique violation to `409`.
Validators in `internal/store` should catch each of these first; this is the
backstop for the one that gets missed, and it matters because an
attacker-triggerable 500 poisons the error rate operators alert on. Client
bodies stay generic — the detail goes to the log.

**Request logging** (`internal/httpapi/logging.go`) is the outermost
middleware, so throttled and CORS-rejected requests are logged too. One JSON
line per request: request id, method, path, status, duration, uid, `auth`,
client address, and the underlying error when the response was a 500. `auth`
says which credential proved the uid — `firebase`, `service` (a backend
asserting the uid, with the verified account in `caller`) or `dev` — and is `anonymous` when
none did. `/health` is skipped. Every response carries `X-Request-ID`; an inbound `X-Request-ID` or
`X-Cloud-Trace-Context` is preserved so a trace survives across services.
`cmd/api` installs `slog`'s JSON handler on stderr, which is what Cloud Run
parses into structured entries.

**Server lifecycle** (`cmd/api/main.go`). `newServer` sets
`ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` and
`MaxHeaderBytes` — a bare `http.ListenAndServe` leaves all of them at zero,
which lets one slow client hold a goroutine indefinitely. `serve` drains on
`SIGTERM` with a 20s grace period, so an in-flight ledger transfer commits
before an instance goes away. Both are covered by tests in `cmd/api`, since
`go vet` does not catch either.

**Time and memory per request.** A request has 30 seconds, waiting for a
database connection included (`requestTimeout`). The serving pool also sets
`statement_timeout` 15s, `lock_timeout` 5s and an idle-in-transaction limit
(`store.ServingLimits`); `migrate`, `sync-recs` and `settle-due` do not get
them, nor does a Neon `-pooler` host, which refuses them. Running out of any
answers a `503` with `Retry-After`, and nothing was committed. Lists are
encoded one element at a time (`write`), and the image sets
`GOMEMLIMIT=400MiB` for the 512 MiB instance. Cloud Run sends an instance at
most 20 requests at once.

## Input validation

`internal/store/validate.go` holds the ceilings and the URL rule; every write
path applies them and returns `422` (`ErrValidation`) rather than letting the
database decide or storing the value.

- **URL-shaped fields** — story `coverImageUrl`/`thumbnailUrl`, profile
  `photoUrl`, book-club `image`, character `artUrl`, place `imageUrl` — accept
  only absolute `http`/`https` URLs, by allowlist. That rejects `javascript:`,
  `data:`, `vbscript:` and their obfuscations in one predicate instead of
  enumerating them. Empty is still "not set".
- **Text ceilings**: title 500, description 5 000, names 200, short fields
  (category, language, copyright, audience) 100, long-form worldbuilding prose
  20 000, tags 20 per record at 100 each, JSON blobs 16 KB. Counted in
  **runes**, matching the SQL `char_length`, so a limit means the same thing in
  every script.
- **Chapters**: 5 000 words and 100 000 characters of stored HTML each, and
  8 000 characters for a summary.
- **Per-story entity ceilings**: 200 characters, places, plot lines, and events
  per plot line, 1 000 events in all, alongside the existing 50 chapters and
  100 stories per user.
- **Collection sizes** (`internal/store/budget.go`). A story's characters, its
  places and its plot lines each hold at most 4 MB of text, its plot events
  another 4 MB, and its chapters 8 MB, since the owner's lists return them in
  one response. Each is checked after the write, inside a transaction that
  locked the story, so concurrent writes cannot pass together. A new
  collection that a list returns whole needs an entry there.
- **Assistant conversations**: 100 threads per story; 2 000 messages and 20 MB
  as stored per thread; 200 checkpoints and 4 MB of them per thread. A member
  can write 256 MB of conversation a day, edits included (`429` past that). A
  page of messages also ends at 4 MB, so it may hold fewer than `limit`;
  follow `nextCursor` rather than counting.
- These are the outer wall, deliberately looser than the editor and the MCP
  write tools (`taleTribe-agents/mcp_server/writes.py`), which carry the
  product contract. Nothing a client legitimately produced is rejected.

Migration `000016_field_ceilings.sql` mirrors the same rules as SQL `CHECK`
constraints, added `NOT VALID` — enforced on write, but no table scan at
deploy, because migrations run at startup and a scan that failed on one legacy
row would take the service down instead of protecting it.

## Abuse controls

The service is invokable by anyone — Cloud Run grants `roles/run.invoker` to
`allUsers` and `/v1/public/*` needs no credential — so throttling is part of
the contract, at two layers.

**Per-caller request budget** (`internal/httpapi/ratelimit.go`), defaulting
to 300 reads and 60 writes per minute, in two steps:

- *Before authentication*, middleware keys on the client address only. An
  anonymous request spends from that address's bucket. A request presenting any
  credential header spends from a second per-address bucket four times the
  size, so several signed-in people behind one address are not held to one
  visitor's budget. Header text is never part of a key: varying an unverified
  `Authorization` or `X-User-ID` buys nothing, and the bucket map cannot be
  grown with invented values. An IPv6 address counts as its `/64`.
- *After authentication*, `Server.user` and `Server.admin` spend from the
  verified uid's own bucket, which follows the user across addresses. Routes
  that only resolve an optional viewer are held to the address buckets alone.

A request with a verified service credential skips the address buckets, because every
service call arrives from the caller's shared egress addresses. It spends from
one bucket shared by all service calls (twenty times the base rate) and then
from the asserted uid's bucket.

Override the base rate with `RATE_LIMIT_READS_PER_MINUTE` /
`RATE_LIMIT_WRITES_PER_MINUTE`; `0` disables that half, which is what the
local stack does. Over budget is `429` with `Retry-After`. `GET /health` is
exempt so a flood cannot fail the liveness probe. Buckets are per instance and
in memory: this bounds a burst, it is not a platform-wide quota. `clientIP`
reads the **last** `X-Forwarded-For` entry, the one Google's front end appends
— putting a load balancer in front of the service invalidates that assumption.

**Durable daily budgets** (`internal/store/quota.go`, table
`user_daily_usage`). Per user, per action, in UTC days, spent in the same
transaction as the write they meter: comments (100), ratings (50), competition
drafts (10) and book clubs (5). The guestbook and book-club discussion domains
predate this and keep their own tables. Over budget is `429`.

Two related bounds: `POST /v1/public/stories/{id}/views` counts one reader per
story per day (`public_story_view_hits`, keyed on uid or a salted hash of the
address — never a raw IP), and `GET /v1/competitions` is paged with a constant
query count rather than selecting the whole table and hydrating row by row.

Not covered here: there is no edge rate limiting. Attaching Cloud Armor needs
an external load balancer in front of Cloud Run, which the service does not
have today.

## API conventions

- `GET /health` is the service health check.
- Full route definitions and request schemas are in
  [`openapi/openapi.yaml`](../openapi/openapi.yaml).
- Collection endpoints return JSON arrays, including `[]` when no records
  exist; they should never return `null` for an empty collection.
- Public listings are paged. `GET /v1/public/stories` carries its cursor in the
  body (`nextCursor`). `GET /v1/competitions` keeps a bare array — clients map
  over it directly — and returns its continuation token in the `X-Next-Cursor`
  response header. Both accept `?limit=` and `?cursor=`.
- `GET /v1/public/stories` also filters by `?tag=` (the tag's URL form:
  lower-cased, spaces as hyphens — `store.TagSlug`, served by
  `story_tags_slug_idx`) and `?author=<uid>`. `GET /v1/public/sitemap` walks
  the same published set with the same cursor but returns only `id`,
  `authorId`, `title` and `updatedAt`, up to 1000 a page; the frontend's
  `seoRender` Function builds `sitemap.xml` from it.
- `GET /v1/public/stories` filters by `?status=ongoing|completed` too. A
  story's completion status is separate from `is_published`: a serial is public
  long before it is finished. The author sets it, with an optional
  `nextChapterOn` date and a `readerNote` of up to 280 characters, through
  `PUT /v1/stories/{id}/reader-update` (`internal/store/reader_update.go`).
  That endpoint is the one story write that takes no `If-Match` and bumps
  neither `revision` nor `updated_at`, so a note edit cannot conflict with a
  story edit the author has open. A story `PATCH` does not carry these fields
  and cannot reset them.
  Public responses omit `nextChapterOn` once the date is more than a day past
  (the day of grace covers authors west of UTC); the owner still sees it.
- **A chapter is a draft until its author releases it.** `chapters.published_at`
  is null for a draft. New chapters start as drafts;
  `PUT /v1/stories/{id}/chapters/{chapterId}/publication` with
  `{"published": true|false}` and the chapter's `If-Match` revision releases one
  or pulls it back (`internal/store/chapter_publication.go`). It does not bump
  the chapter revision, since the text is unchanged, and it refuses to release
  an empty chapter. A release also clears the story's `nextChapterOn`.
  Publishing a story for the first time releases every chapter that has text,
  but only if the author has released none themselves.
- **Every non-owner chapter read must exclude drafts.** That is the public
  manifest, the public chapter read and `chapterCount`, and also the
  authenticated `ListChapters`, `ListChapterIndex`, `GetChapter` and
  `StoryContext`, which serve a published story to any caller (`draftFilter` in
  `store.go`). Reading progress can only be saved on a released chapter, and
  history and the recommendations completion rule count released chapters
  only. Any new query that returns chapter rows to someone other than the owner
  needs the same condition; `TestDraftChaptersAreHiddenFromEveryoneButTheAuthor`
  is the guard.
- **Discovery orders by `stories.public_updated_at`, not `updated_at`.**
  `updated_at` moves on every draft save and orders the owner's shelf.
  `public_updated_at` moves only on a change readers can see: a story `PATCH`,
  a chapter release or pull-back, an edit to or deletion of a released chapter,
  and a change of completion status (`touchStory` in `store.go`). The public
  listing, the sitemap, their shared cursor and the `updatedAt` on public
  responses all use it.
- Story, chapter, and worldbuilding mutations use optimistic concurrency.
  Clients send `If-Match: <revision>` for writes that update/delete an existing
  record. A stale revision returns `409 Conflict`.
- Public endpoints expose only published/safe data. Mutating and private reads
  require authentication.
- Handlers return consistent JSON errors; do not leak database or internal
  implementation details.

### Story reviews

`GET /v1/reviews?story={id}` and `?reviewer={uid}` return newest-first pages
of ten reviews with `items` and an optional `nextCursor`. Combine the filters
to load a reader’s own review. Pass the next cursor as `cursor`. All surfaces
read the same record and require a published story. Spoilers are public text.
Clients conceal the entire review, including headline and discussion, until
the reader explicitly reveals it.

Use POST on `/v1/reviews/story/{storyId}` to create one review per reader,
and PUT with the current `If-Match` revision to edit. Story owners cannot
review their own work. Send headline (1–140 characters), body (1–5000),
optional progress (up to 80), tags (up to five distinct labels of 32
characters each) and spoiler. Set `share` to true to add a guestbook
reference or false to remove it. Omit it to leave sharing unchanged.
Sharing checks posting permissions and quota in the same transaction.
A failed share rolls back the save. Retry without sharing to publish just
on the story and profile. Removing a guestbook entry leaves its review
intact, and a later ordinary edit does not restore that entry.

GET and POST `/v1/reviews/{reviewId}/replies` read and append to the single
discussion. Replies contain a body of up to 1500 characters. DELETE a reply
at `/v1/reviews/{reviewId}/replies/{replyId}` or the review itself at
`/v1/reviews/{reviewId}` (with `If-Match`). Each writer controls their own
content. The admin equivalents under `/v1/admin/reviews/` verify the admin
claim and audit successful removals. Deleting the review cascades to the
discussion, guestbook reference and pin. Reports use the support email
with a story link and content IDs.

### Guestbook discovery

`GET /v1/me/wall` supports an optional `kind` filter before pagination.
`filter=community` returns only self-posts explicitly opted in with
`discovery.community=true`. Following and Community exclude blocked accounts
in either direction. DELETE `/v1/guestbooks/{owner}/entries/{id}/community`
withdraws a post without deleting it. PUT `/reaction` on an entry with
`reaction` equal to inspiring, beautiful, encourage or an empty string to
clear. Counts and the viewer's reaction are independent of votes.

A recommendation requires a published story and a written reason. Self-posts
also support writing, reading, milestone, behind, feedback, excerpt, club and
list. The optional discovery object accepts a signature, stamp, chapterId
and quote, clubId, or books (2–5 distinct published IDs). Chapter quotes
must match released text and disappear on revision change. Resolve all
references at read time. List selections never come from saved stories.

GET `/v1/me/saved-stories` lists private saves. PUT or DELETE `/{storyId}`
on that path changes only the authenticated user's shelf. Neither saves
nor progress writes generate posts. The daily counters added in migration
60 track next-chapter actions, report link clicks (not sent emails), and
first notes among retained entries. They have no historical baseline.

### Guestbook feed and reply pages

`GET /v1/me/wall` (`ListPersonalWall`) builds its page from up to three
branches — the viewer's wall, the viewer's authorship, and one bounded probe
per followed author — each read newest-first through an index and limited
before they are merged. Do not collapse them back into one scan filtered by
`owner OR author OR author IN (follows)`: without a time index that reads every
entry, and with one it walks past every entry that is not the viewer's, which
for an account with a quiet feed is the whole table. Cost scales with the
viewer's follow count, not with the number of entries.

Guestbook entries accept optional `storyId` and `spoiler` fields. A story must
be published. Reads resolve `story` (id, title, author and optional cover)
only while published. Spoilers are public and collapsed by the client.
Authenticated owners list their posting blocks with
`GET /v1/guestbooks/me/blocks` and use PUT or DELETE on that path followed by
`/{userId}` to prevent or restore new entries and replies. A block does not
hide existing public notes. Single-owner pages flag blocked viewers with
`viewerBlocked`.

Read personalization with `GET /v1/public/guestbooks/{owner}/settings`.
Only that owner may PUT `/v1/guestbooks/{owner}/settings` with a welcome
(up to 400 characters), feedback codes, optional published story ID and
introduction (up to 240 characters). Feedback preferences do not grant posting
access. PUT or DELETE `/pin` on a guestbook entry replaces or removes the
owner's pin. Deleting the entry clears the reference. An unpublished feature
and its introduction are omitted from public display.

Entries default to `kind=note`. Pass `?kind=question`, `?kind=appreciation` or `?kind=review`
to filter before pagination. The total counts all entries. A matching pin is
returned separately as `pinned` on page one. Display it once, suppressing its
chronological copy, and honor the spoiler flag.

The last-chapter invitation checks `GET /v1/guestbooks/{owner}/access`
with the signed-in viewer. The write checks that same policy again. Reader
notes send a UUID `readerRequestId` on creation. Retrying an identical note
with that ID returns the original entry without charging quota twice.
Only the guestbook owner can PUT or DELETE `/thanks` on another reader's
entry. This sets the public `thanked` flag without adding a reply.

`GET /v1/me/story-follows` returns the viewer's followed public stories
ordered by public update time. PUT or DELETE `/{storyId}` on that path to
follow or unfollow. Follows are independent of author follows and history.
Daily totals in `guestbook_daily_events` contain no content or identifiers.
A new reader note increments `note` in its transaction. Invitations and
card clicks use best-effort POSTs to `/v1/public/guestbooks/events/{event}`
(`invitation` or `story-open`), so these are approximate, not unique readers.

Each feed entry carries `viewerCanPost`: whether the viewer may reply on the
wall that entry sits on. The wall policy exists once, as the SQL expression
`guestbookCanPostSQL`; `canPostGuestbook` (the write gate) and this flag both
evaluate it. Change the policy there, never in one caller.

`GET /v1/public/guestbooks/{owner}/entries/{id}/replies` returns the whole
thread as a bare array, which is what already-deployed clients read. With
`?limit=` (1–50) it returns `{ replies, nextCursor, totalCount }` instead,
paged by **top-level** reply and carrying every descendant of the replies on
the page, so a reply never arrives without its parent. `limit` bounds the
top-level replies, not the rows.

## AI context and pgvector

When a chapter, character, place, or plot event changes, story-data records an
outbox event. `taleTribe-agents`, started with both
`STORY_DATA_DATABASE_URL` and `INDEXING_WORKER_ENABLED=true`, claims events,
loads canonical story context, chunks text, generates 768-dimension embeddings,
and replaces the corresponding rows in `story_vector_chunks`.

This is intentionally asynchronous: the author-facing write succeeds without
waiting for an embedding provider. Failed events retain an error and are made
available for retry. JSONB metadata must be JSON serializable; PostgreSQL
numeric values can arrive in Python as `Decimal` values and must be converted
by the worker before insertion.

## The recommendations schema

`taleTribe-recs` is a separate service, but its schema is not a separate
database: `recommendations.*` lives here and is created by
`migrations/000019_recommendations_schema.sql`. recs does not migrate anything,
so schema changes for it are ordinary story-data migrations.

The boundary that matters is which service reads what. recs pulls its catalog
from `stories` — published stories are public data that `ListPublicStories`
already serves to any caller — but it must **never** read `reading_progress`,
which is strictly private per-user history. So story-data derives the reader
signals instead:

```bash
story-data sync-recs      # or: go run ./cmd/api sync-recs
```

`internal/store/recommendations.go` rebuilds `recommendations.interactions`
from `story_likes`, `story_ratings` and `reading_progress` in one transaction,
and copies `stories.views` into `item_stats.views`. It is a full re-derivation
each run rather than incremental, because these are current *state* rather than
an event log — un-liking a story deletes the row, and an incremental pass has
nothing to observe. Rows for `synth_`-prefixed users are left alone; those are
generated readers recs writes itself.

Two details are implemented here **and** in recs, because recs cannot compute
them without reading the private table: the engagement weight per signal kind,
and the completion rule (last released chapter, scrolled past 0.9).
`TestRecommendationSignalWeights` and
`TestCompletionNeedsLastChapterAndDeepScroll` pin both to recs's Python values,
so drift fails a test rather than silently re-ranking the catalog.

Everything downstream of `interactions` belongs to recs and never leaves the
schema. recs logs in as `recs_app`, a member of the `story_data_recs` group
from migration `000048`, which carries the grants described below. The older
`recs_service` grants in `000020`/`000021` remain for history; that role was
created in the Neon console and so also inherited `neon_superuser`'s read and
write on every table, which is why it is being replaced.

Migration `000020` grants a `recs_service` role usage on
`recommendations` only — and on `public` solely so it can resolve the `vector`
type, with no table grant. The grant is a no-op where that role does not exist,
which is every local and test database.

Catalog ingest also needs read-only access to `stories`, `story_tags`, `chapters`
and `chapter_summaries`; migration `000021` grants exactly those four tables.
This is broader than row-level public visibility—the role can technically read
draft rows—but is the deliberately small deployment fix, and the ingest query
still selects only published stories. It does not grant access to
`story_likes`, `story_ratings` or `reading_progress`.

The role grants are guarded because the production role is absent in ordinary
local databases. Create `recs_service` **before** applying migrations `000020`
through `000023`. Goose records a guarded migration as applied even when the
role is absent, so creating the role afterward does not apply the grants
retroactively. CI creates a `NOLOGIN` role in its ephemeral PostgreSQL cluster
and asserts both the required grants and the prohibited private-table reads.

### `recommendations.llm_usage` — the daily spend ceiling

Migration `000022` adds `recommendations.llm_usage (user_id, day, kind,
call_count)`, the same shape as `indexing_usage` (`000013`) and for the same
reason. recs calls Gemini directly, so **creditProxy is not in that path**:
neither `PLATFORM_DAILY_REQUEST_LIMIT` nor the per-user `MAX_AI_USAGE` bounds a
HyDE search or an explanation. Its in-process token bucket bounds bursts but not
spend — the real ceiling is `instances x limit`, and it resets on every deploy.

recs owns the reads and writes (`recommendation_engine/usage.py`); story-data
owns the table only because it owns every migration in this database. The two
`kind` values are `search` and `explain`, budgeted separately so a reader
clicking "Why this story?" cannot consume their search allowance. Defaults are
10 searches and 30 explanations per user per UTC day.

Migration `000023` adds `recommendations.llm_platform_usage (day, kind,
call_count)` — the same counter with no user in the key. Per-user budgets
multiply by the user count, so alone they bound nothing in total; this is the
ceiling `PLATFORM_DAILY_REQUEST_LIMIT` would give these routes if creditProxy
were in them. Defaults are 1000 searches and 1000 explanations per UTC day.

Both counters move in **one statement**, and its ordering is load bearing: the
platform insert selects `FROM charged_user`, so it increments nothing when the
user's own guard already refused. The other order would let a single user who
had spent their own allowance keep driving the platform counter with requests
that are refused anyway — denying the feature to everyone else.

Note this is the one place recs writes on the **primary** rather than its
read-only compute: a counter has to be durable and shared across instances to
mean anything. The write is one upsert per metered request, which the ceilings
themselves bound. The platform row is a hot row by construction — one per kind
per day — and deliberately so, since the contention is bounded by the ceiling
that row enforces.

### Documentation

recs is documented in `repos/taleTribe-recs/recommendation_engine/docs/`, indexed
by `README.md` there. The two most relevant from this side:

- **`jobs.md`** — how `sync-recs` fits with recs's two jobs, why the order is
  fixed (`sync-recs` joins `recommendations.items`, so a like on a story that has
  not been ingested yet produces no row), and the `item_stats.views` column split
  that lets both services write that table safely.
- **`security-and-roles.md`** — the full privacy argument behind this section,
  the threat table, and the pseudonymisation decision that must be made before
  the first real sync.

## Local development

The easiest integrated startup is from the workspace root:

```sh
./dev-new.sh
```

For story-data alone:

```sh
docker compose up --build
```

This starts PostgreSQL with pgvector at `localhost:5433` and the API at
`localhost:8084`.

| Setting | Value |
| --- | --- |
| Host | `localhost` |
| PostgreSQL port | `5433` |
| Database | `story_data` |
| Username | `postgres` |
| Password | `postgres` |
| API health URL | `http://localhost:8084/health` |

To run the API outside Docker, point `DATABASE_URL` at a local PostgreSQL
database and use `AUTH_MODE=dev`:

```sh
DATABASE_URL='postgres://postgres:postgres@localhost:5433/story_data?sslmode=disable' \
AUTH_MODE=dev \
go run ./cmd/api
```

## Development checklist

`make` lists the common commands; every one is a thin wrapper around the tool
it names, so nothing here is available only through make.

Before handing off a change:

1. Run `make fmt` (`gofmt -w internal cmd`) for Go changes.
2. Run `make test` (`go test ./...`), which needs PostgreSQL — `make db`
   starts one. `make check` does steps 1 and 2 plus `go vet` in one pass.
3. Start the service and check `GET /health`.
4. Exercise changed authenticated endpoints with a Firebase token or the local
   `X-User-ID` development header.
5. If a domain feeds AI context, verify an outbox event can be indexed by
   taleTribe-agents.

## Production notes

Production uses Neon/PostgreSQL and Firebase token verification. Configure
secrets through the deployment environment, not source control. Terraform sets
`SERVICE_ACCOUNTS` to the agents runtime account and `SERVICE_AUDIENCES` to
this service's two `run.app` URLs; agents uses its `STORY_DATA_URL` as the
token audience, so that URL must be one of them. Terraform
configuration lives in `terraform/`; inspect it before changing deployment
resources. Apply migrations through the normal application startup/deployment
path so the advisory lock protects concurrent instances.

Terraform also deploys `novelsync-story-data-sync-recs`, a single-task Cloud Run
Job using the API image and the owner database credential. The recommendations
stack invokes it between its catalog-ingest and aggregate-refresh jobs; this
repository deliberately owns no independent schedule because three separate
cron triggers would not enforce that ordering. Operators can run it directly:

```sh
gcloud run jobs execute novelsync-story-data-sync-recs \
  --project=story-6f89f --region=us-central1 --wait
```

The job performs a transactional full derivation and is safe to retry. Do not
run overlapping executions: they do redundant full scans and contend while
replacing the same interaction rows.

## Private story voice profile

`GET /v1/stories/{id}/voice-profile` returns the owner's prose preferences,
or an empty default profile at revision 0. `PUT` replaces point of view,
tense, the passive-learning switch, up to three chapter reference ranges, and
at most 12 structured notes with `If-Match: 0` for creation or the
latest revision for an update. Notes carry stable UUIDs, text, origin and pin
state. New notes are writer-authored; an existing note's origin cannot change.
Migration `000044` preserves the first slice's free-text note as a writer note.
Each reference identifies a chapter, its revision, and a range of at most 1600
characters of the chapter's HTML. When a reference is added or changed, the API
checks ownership, revision and range, then copies the passage as plain `text`
into the reference; text sent by the client is ignored. A save that repeats a
stored reference keeps its copied text, and undo restores it from the snapshot,
so editing or deleting the chapter later does not invalidate it. Prose tools
use the copied text and never re-read the chapter.

`GET /v1/stories/{id}/voice-profile/history` lists the latest 20 changes with
before/after snapshots; the table retains the latest 50. `POST` to
`/history/{changeId}/undo` with the current `If-Match` restores only the most
recent change, as a new revision. This prevents an old undo from erasing later
writer edits. History and profile are story-scoped, owner-only, use
`Cache-Control: no-store`, and cascade on story deletion. An agent may call
`POST /v1/stories/{id}/voice-profile/agent-note` with a verified service credential,
asserted owner, current If-Match revision and story-scoped UUID idempotency
key. It can add, revise or retire only an agent-authored note, never change
writer notes, pin state, references, narration settings or the learning switch.
Passive updates additionally need three current evidence ranges from at least
two chapters and are refused when learning is off. History records the actor,
reason and evidence and permits undo of the latest agent change. They are omitted
from public and reader APIs. Prose tools may read the profile through the
authenticated service API. After a successful editor save, the authenticated
Functions gateway can start a bounded learning pass through the agents service,
forwarding the writer's Firebase identity and BYOK choice to creditProxy. A
preflight checks chapter revisions, the learning switch and evidence
availability, then atomically claims the story's rate slot in
`story_voice_learning_state` (30-minute spacing, three analyses per story per
UTC day) and returns a one-time `claim_id`. The Function consumes AI quota only
after a successful claim, and the pass runs only with that claim, so concurrent
saves cannot each spend quota. There is no chapter-save job queue: the editor
starts learning, throttled per story. Malformed, weak or stale proposals leave
the profile unchanged.

## Private story memory

`GET /v1/stories/{id}/memory` returns the owner's story memory, or an empty
list at revision 0. `PUT` replaces the whole list with `If-Match: 0` for the
first save or the latest revision after that. Each entry has a UUID, a
`section` (`rules`, `world`, `timeline`, `style`, `notes`), 1–500 characters
of `text` and an `origin` (`writer`, or `assistant` for an accepted
suggestion); at most 50 entries and 6,000 characters in all. An existing
entry's origin cannot change. The server assigns each entry a `revision`: the
document revision of the save that added it or last changed its text or
section. That never repeats for an ID, even one deleted and added again. The
assistant binds a proposed update to it, so the browser can refuse a stale
one without the whole document's revision. Memory is owner-only, `no-store`, and
cascades on story deletion; it is not in any public or reader API and recs
never reads it. Agents may `GET` it with a service credential; nothing but the
writer's own token writes it.

## Assistant checkpoints

A checkpoint records what one approved assistant change wrote, so the writer
can rewind it. The browser posts it after applying the change:
`POST /v1/stories/{id}/assistant-threads/{threadId}/checkpoints` with the
assistant message's idempotency key (`messageKey`), the `approvalId` and 1–10
`items`. Each item names a `kind` (`chapter`, `character`, `place`, `plot`,
`event`, `memory`), `op` (`create` with `before: null`, or `update` with the
whole prior record as an object), `entityId`, `plotLineId` for events, a
`label` and the `afterRevision` the write produced; at most 512 KiB of items.
The server checks the shape only and never interprets `before`. A repeated
approval returns the first record (200, not 201). The message must be
stored: a `messageKey` naming no message of the thread, such as one a
truncate already removed, is 404. Creating a checkpoint and truncating take
the same thread lock, so neither can slip in between the other's steps. `GET …/checkpoints` lists a
thread's checkpoints oldest first. Rewinding happens in the browser, which
re-reads each record and restores it only if it is still at `afterRevision`;
`POST …/checkpoints/{checkpointId}/rewind` then records the per-item results,
which replace any earlier ones. It needs exactly one result for each item
index, or it is 422. A call with no `failed` result settles the
checkpoint (`rewoundAt`), and a call after that is 409. A `failed` result
leaves it open, so the browser can retry that item and send every item's
status again. `POST …/assistant-threads/{threadId}/truncate` with
`fromMessageKey` deletes that message, every later one and their checkpoints
in one transaction. It answers 409 while any of those checkpoints is still
open, on any reply branch, since deleting it would leave its change in the
story with nothing left to undo it. All of it is owner-only and cascades with
the thread.

## Assistant thread summary

`PUT /v1/stories/{id}/assistant-threads/{threadId}/summary
{summary, throughSequence, historyGeneration}` stores what the assistant's `/compact` folded the
conversation into, up to that message sequence. taleTribe-agents calls it with
the service token (it is on the service allowlist). It does not bump the
thread revision, refuses a summary over 8,000 characters, and answers 409 if
`throughSequence` moves backwards or past the last message. Truncating a
thread clears a summary that covered a deleted message, and resets
`next_message_sequence` so sequences stay contiguous: the agents' history
window is computed from `messageCount`.

Because a truncation reuses sequence numbers, a sequence alone cannot say
which messages a summary covers. Truncating also increments the thread's
`historyGeneration`, and the summary PUT must send back the generation the
caller read with the messages it summarised; any other answers 409. Without
it, a `/compact` still waiting on its model call when another tab truncates
and posts replacements would save a summary of the deleted branch and hide
the new messages from replay.

## Paragraph comments

A paragraph comment is a `story_comments` row with a `chapter_id` and an
anchor; story comments have neither, and the story comment list filters on
`chapter_id IS NULL`. Likes, the comment quota, edit and delete are shared.

- **Paragraphs** are the chapter's top-level `p` and `blockquote` elements whose
  text is non-blank under JavaScript's `String.trim` (`ParagraphsOf` in
  `internal/store/paragraphs.go`). The reader numbers them the same way in
  `useChapterModel.ts`; KEEP IN SYNC, checked by the shared fixture
  `internal/store/testdata/paragraphs.json`, which the frontend copies.
- **Anchors.** A comment stores its paragraph's fingerprint (SHA-256 of the
  NFC, whitespace-collapsed text, 16 hex characters), its index, which copy of
  a repeated paragraph it was (`anchor_occurrence`) and a short excerpt. Every
  read matches anchors against the current text, by occurrence first and then
  the nearest index, so comments follow a paragraph when text moves around it.
  A comment whose fingerprint is gone is *detached* and listed under
  `?detached=true`. The browser never hashes: it posts the index and the anchor
  the summary gave it, and a mismatch is a 409.
- **Reads** are public and uncached:
  `GET /v1/public/stories/{id}/chapters/{chapterId}/paragraph-comments/summary`
  (every paragraph with its anchor and count, plus `detachedCount`) and
  `.../paragraph-comments?anchor=&index=` or `?detached=true`.
  `POST /v1/stories/{id}/chapters/{chapterId}/paragraph-comments` writes, and
  is exempt from the writer agreement like story comments.
- **Drafts.** Every paragraph comment route, including like/edit/delete through
  the shared comment routes, needs a published story and a released chapter,
  otherwise 404. Unreleasing hides a chapter's comments; releasing shows them again.
- **Closing.** `stories.paragraph_comments_open` (the story PATCH's
  `paragraphCommentsOpen`, omitted to keep it) stops new comments and replies
  with 403; existing ones stay readable.
- **Removal.** A comment's author or the story's owner may delete it. A comment
  with replies becomes a tombstone (`removed` is `author`, `owner` or `admin`;
  message, author and likes are blanked) and is deleted with its last reply.
  This applies to story comments too.

## Writer agreement

`GET /v1/me/writer-agreement` returns the current terms/privacy/attestation
versions, the attestation text, and the authenticated user's acceptance status.
`POST` requires exact current versions and explicit true values for `agreeTerms`,
`acknowledgePrivacy`, `attestRights`, and `adult`. The server records the Firebase
UID and its own timestamp; retries preserve the first timestamp. Records are
independent of story deletion. Do not auto-accept for real users or let MCP/AI
clients attest on behalf of users; direct them to the frontend agreement screen.

`CreateStory` requires acceptance in the store, including for imports and service
clients. The HTTP story workspace also requires it for POST/PUT/PATCH writes to
stories, chapters, worldbuilding, and assistant threads. Reads, reader social
interactions, and DELETE operations remain available. A new version leaves old
records intact but requires renewed acceptance for writing. Changes to policy
text must bump the matching constants in `internal/store/writer_agreement.go`
and the published frontend version, and preserve the old documents and
attestation text in the frontend's `docs/legal` archive.

Deploy the API/migration and frontend together. Older clients that create stories
without first recording agreement will receive 403. Local seeding records
agreement only for synthetic fixture accounts through the dev-auth API.

## Onboarding tour progress

`GET /v1/me/tours`, `PUT` and `DELETE /v1/me/tours/{tourId}`
(`internal/store/tours.go`) keep how far a member got through the web app's
onboarding tours, so a tour finished on one device does not start again on
another. It is private UI state: only the member reads or writes it, service
callers are refused (it is not in `serviceRoutes`), and nothing else in the
service reads it.

- `tourId` is a pattern (`^[a-z][a-z0-9_-]{0,31}$`), not an enum, so the
  frontend adds tours without a migration. `MaxToursPerUser` (20) bounds the
  rows; updating a tour already recorded never counts against it.
- `PUT` is last-write-wins with no `If-Match`: the record is a bookmark, and a
  lost update only means a tour resumes one step off.
- `DELETE` is idempotent and is how the frontend's "take the tour again" resets
  one.

## Standalone iOS reader CORS

The bundled Tauri iOS reader uses `tauri://localhost`; it is an explicit allowed
origin in Terraform defaults. Preserve the existing website origins when
overriding `CORS_ORIGINS`. Never grant the opaque `null` origin or use a wildcard.
Requests still require the normal Firebase bearer token for private data.

Docker Compose also lists the standalone mobile dev server on 5174. For an
isolated local bundled check without restarting the shared stack, start a
separate API process on an unused port with `AUTH_MODE=production`, the project
ID, `FIREBASE_AUTH_EMULATOR_HOST=127.0.0.1:9099`, and
`CORS_ORIGINS=tauri://localhost`. This exercises token verification rather than
the development user header; keep the emulator setting local only.

These configuration changes do not update a running deployment or container.
Apply the verified allowlists during the coordinated mobile cutover.
