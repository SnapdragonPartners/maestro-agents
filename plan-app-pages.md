# Plan: #32 PR B2, the app host's pages (ADR 0032)

Review-only file: deleted before push. Branch `feat/app-pages`, off main
at f558dca. PR A (#61) and B1 (#64) are merged. This is the last part of
#32. No release until it is in, and until #65 (its own PR) is.

Please review this commit's ADR 0032 changes (items 2, 16 and 20 to 22)
and whether the plan builds items 2, 14 (the operator's name), 16 and 19.

**Threat model:** unchanged from B1. Against other sites' pages and other
processes that can reach loopback, the server's checks are guarantees.
New here: a page shows text that agents wrote from documents they read, so
every title, prompt, block, file name and artifact is **untrusted
content**. A bundle's renderer is linked code in the same process and is
trusted as the rest of the program is.

**Decided by the human operator (2026-12-17):** the operator's name is
asked for where an answer is given, not "before anything else" as ADR 0022
item 7 has it (section 5). Stopping a run from a page is not in this PR,
but must be in before the release.

## Codex round 1 dispositions

| # | Finding | Disposition |
|---|---|---|
| 1 | acceptance and trigger cleanup | section 2, Making the run |
| 2 | an answer being recorded | section 2, steps 1 to 3 |
| 3 | wake when a slot frees | section 2, Waking the watch |
| 4 | answers at shutdown | section 2, One way in |
| 5 | join the walk | section 3 |
| 6 | requests of a run still active | section 3, Reading |
| 7 | pruning without a reader | section 3, Closing |
| 8 | verify before the last bytes | section 4, Downloads |
| 9 | total inline content | section 5, Blocks |
| 10 | omitted or empty | section 5, The form |
| 11 | per-row tables without a type | section 5, The form |
| 12 | one name flow | section 2, One way in; section 5 |
| 13 | a renderer answering from a GET | section 6 |
| 14 | renderer response headers | section 6 |

Round 2, all accepted: a poisoned store, leftover triggers, the handler
checked before a repeat, waking on every unlock, admission at the signal
(section 2); the walk's own context, keys, one listing (section 3); empty
artifacts (section 4); output bounded (section 5); headers of a response
never written (section 6).

Round 3, all accepted: no trigger is queued for an answer, so none can be
left (section 2, replacing round 2's cleanup); runs the host does not
serve, and reads that do not hold up writes (section 3); answer sizes
(section 4); a final response after a 1xx (section 6).

Round 4, all accepted: records scanned without holding them whole
(sections 1 and 3), the served-type filter inside the store's one
traversal (section 1), a paged list of open requests (section 4), and
requests whose handler is gone (section 5). Implementation starts here.

## 1. The run list: `store.RunLister` (ADR item 19)

    type RunLister interface {
        RunsByPrefix(ctx context.Context, prefix string, types []string, q RunQuery) ([]Run, bool, error)
        RunIDs(ctx context.Context) ([]string, error)
    }

`prefix` is an instance prefix (`<agent>.`), not empty; the store knows
nothing of agents. Built in `internal/storecore`, so the memory and file
stores have it together, over `runs/*/run.json`, sharing `Runs`'s order,
cursor and limit code. `After` naming an unknown run is `ErrNotFound`, and
one whose instance lacks the prefix `ErrInvalid`. `storetest` gains cases
that run when a store implements it: order, ties, status filter, cursor
past a run whose status changed, two agents where one name begins with the
other (`a` and `a-b`, and `ab`), the cap, and a newer run made between two
pages. `storehttp` and `pgstore` are unchanged.

`RunIDs` is every run's ID, unordered, in one listing that reads no run
record. It is for section 3's walk: paging the whole history would read and
sort every record once per page.

`types` keeps only runs of those agent types (none keeps all), applied like
the status filter: after the cursor, in the same traversal.
`Workspace.Runs(ctx, agent, q)` wraps it with the types the host serves for
that agent, so a page costs one traversal however many runs are not served.

A second optional interface reads a record without holding it whole:

    type RecordScanner interface {
        ScanEntries(ctx context.Context, run string, after uint64, fn func(Entry) error) error
    }

Built in `storecore` over bounded batches; `fn` runs with no lock held.
`Entries` is built on it. `agent.RunRequests` uses it when the reader has
it, keeping only the requests.

## 2. Answering without waiting (ADR item 20)

`Workspace.Respond` runs the handler to its end, which can take minutes: a
request cannot wait on it. New:

    func (ws *Workspace) Accept(ctx context.Context, a Answer) (Accepted, error)
    type Accepted struct { Run string; Created bool }

It shares `Respond`'s checks (one function), activates nothing, drains
nothing and takes no admission slot (item 4). In order:

1. Read the request (`ErrNoRequest`), and check that this host serves its
   run and submits its handler.
2. Look up the run of (instance, request ID). If it exists it must be of
   the request's handler, else `ErrInvalid`, as `existingRun` has it: a
   `Submit` may have used that trigger ID. Then return it, `Created` false,
   whoever holds the instance: a repeat is answered while the handler runs.
3. Check the answer, then try the instance's lock **without waiting**.
   Held: `ErrBusy`. So a second answer that arrives while the first is
   being recorded is told to retry, and a retry gets the first one's run.
4. Under the lock, look up again as in step 2, then refuse with `ErrBusy`
   if the instance has an unfinished run. The request stays open.
5. Make the run.

**Making the run.** Acceptance is the run's existence, nothing after it.
The run is made on a context a departing browser does not cancel, by
`CreateRun` **alone**, with no trigger queued first. The queue holds a
trigger until its run exists; an answer has nowhere to wait: it becomes a
run now or is refused. `CreateRun` is one atomic write, conditional on
(instance, trigger ID), and never reads the queue, so there is no moment
between two writes to recover from and no payload that can be left behind.
(The Outputs ledger's pending entry is still written first, and swept as
today when no run follows.) On an error, the run is looked up again:

- found: accepted;
- certainly absent: the error is returned and the request stays open;
- the lookup fails too: `ErrUnknownOutcome` (503): the answer may have been
  recorded, so look at the request again. If the store must be reopened
  (`store.ErrUnusable`, the file store after a failed journal), no reload
  of this process can tell: the watch is woken, its next read is fatal as
  today, the process exits 1, and the store recovered by the next start
  says whether the run exists. The page says to open the app again.

File runs, `Submit` and `Respond` keep `makeRun` and its queue unchanged.

**Waking the watch.** The watch gets a wake channel holding one pending
wake. Every release of an instance's lock by anything but the watch itself
signals it, after the unlock, in the one `unlock` function. Slots are only
ever held under an instance's lock and given back before it (item 4), so
that one signal follows both, also for a caller cancelled while it waited
for a slot. The watch's own unlocks (a scan, the Outputs sweep) do not
signal, or it would wake itself forever; its own activations already return
a result, which dispatches.

**One way in.** The page, the API and every renderer answer through one
process function. Under the process's mutex it admits an answer only while
the state is `running` **and the process's context has not ended** (a
signal ends that context, and so the watch, before `stop` sets the state),
counts it, and `stop` waits for the count before it
closes the workspace. Not admitted when stopping begins: 503, nothing made.
Admitted: it finishes, and its run is durable for the next start. The same
function settles the operator's name: the one given, else the session's;
under a session, neither is an error (422) on all three paths, and one
given is kept for the session once the answer is accepted. With a bearer
token there is no session and the name is optional.

Tests: failures injected before the create and after it commits (its error
indeterminate); a real file store poisoned after its journal is renamed,
then reopened; no trigger queued at any point; a trigger ID another type's `Submit` used; a repeat while the handler
holds the lock; a `Submit` cancelled while it waits for a slot, with a
one-hour poll interval; a POST that reaches admission after the signal and
before `stop`; two simultaneous answers make one
run, the loser getting its ID at once or on retry; every slot held by
`Submit` with a one-hour poll interval; a POST paused before admission and
one after it, at a stop; a crash between the run and its activation.

## 3. Open requests (ADR item 21)

A pending approval must not be buried under newer runs, and reading every
record for each page is too slow. `standalone` keeps an index in memory,
built from the record and never stored:

- At `Run`, one goroutine takes `RunIDs` once and reads each run and its
  requests, one at a time.
  It runs on a context `Run` owns, which `Run` cancels and then joins on
  every return, a fatal one included: the caller's context may still be
  live then.
- `activate` indexes its run when it ends, whatever the outcome, before it
  takes the run off the set of active runs.
- Both call one idempotent function, which passes over a run the host does
  not serve (`serves`, as the run list and `Accept` use it: a removed
  agent's requests could not be answered), checks that a request is open
  before adding it and once more after, so it cannot add back one that was
  answered meanwhile.

**Reads that do not hold up writes.** `storecore.Entries` reads a whole
record under the store's lock and looks at its context only once, so one
long record would delay every agent's writes and a stop. It will read in
batches, letting go of the lock and checking the context between them. A
record is append-only, so what it returns is still the record as it stood
at one moment of the read. Every reader gains, `agent.Status` included; the
interface does not change. Tests: a write completes, and a cancelled read
returns, in the middle of a long record; `storetest` unchanged and passing.

**Closing.** `makeRun` and `Accept`, the two places a run is made, call one
function that drops the index entry
of that run's **instance and trigger ID** once the run exists, the pair
`RequestOpen` asks about: another instance may use the same trigger ID. So entries go when they are
answered, by any path (a page, the API, `Respond`, `Submit`), with nobody
reading the list, and the index holds open requests only.

**Reading.** `Workspace.OpenRequests(ctx) (reqs []agent.Request, complete
bool, err error)`, oldest first (the walk's order does not matter). A run can open a request and go on for
minutes, so a read first takes the set of active runs (at most
`concurrency`) and reads their records too, then the index; since an
activation is indexed before it leaves the set, none is missed between the
two. Each result is checked open as it is returned. `complete` is false
until the walk has ended and while any run's read has failed; a failed
read is kept and retried at each poll. The page says when the list is not
complete.

The index holds summaries only (no body), so its memory is bounded by the
open requests; the body is read when one is opened.

Tests: a request older than a page of runs; one opened while the walk runs;
one committed by a run still active; answers through `Respond` and the API
with no list read, leaving the index empty; a stop and a fatal exit during
the walk, the fatal one with the caller's context live; a failed read then
a good one; a restart; the same trigger ID submitted on another instance.
A counting backend checks the walk reads each run record once.

## 4. Routes

The table gains paths with parameters. A path is still matched as sent,
segment by segment, with no decoding: a parameter is 1 to 255 bytes of
`[A-Za-z0-9._-]`, not `.` or `..`, and anything else is 404. Every ID the
app host makes fits that. The generated tests run every check on every row,
the new ones included.

| Route | Methods | Policy |
|---|---|---|
| `/` | GET | page: agents, open requests, recent runs |
| `/requests?after=` | GET | page |
| `/runs?agent=&status=&after=` | GET | page |
| `/runs/{run}` | GET | page |
| `/runs/{run}/artifacts/{digest}` | GET | page |
| `/requests/{request}` | GET, POST | page |
| `/agents/{bundle}/...` | any | page, then the renderer |
| `/api/runs?agent=&status=&after=&limit=` | GET | api |
| `/api/runs/{run}` | GET | api |
| `/api/runs/{run}/artifacts/{digest}` | GET | api |
| `/api/requests?after=&limit=` | GET | api |
| `/api/requests/{request}` | GET | api |
| `/api/requests/{request}/response` | POST | api |

- Open requests are paged, oldest first by opening time and then ID, 50 a
  page; the home page shows the first 10 and how many there are, with a
  link to the rest. The cursor is a request ID, and one answered meanwhile
  still continues the page: its place is read from its record.
- Queries: known names once each, else 400.
- A run or request of no configured agent is 404, as an unknown one is.
- Run answers are `agent.RunStatus` as contract.md section 2 gives it,
  plus `agent` and `input` (the file's name, from the trigger's reference).
  Pages of 25, at most 100: a status reads its run's whole record.
- The response route takes `{"value": ..., "operator": "..."}`
  (`operator` optional), decoded strictly, and answers 202
  `{"run","created"}`; 404 unknown, 409 busy, 422 refused by the schema,
  503 stopping or not set up. Under a session, `operator` defaults to the
  session's name.
- A run page refreshes itself (`<meta>`) while the run is not terminal. A
  page with a form never does.
- **Answer sizes.** An answer's value is at most 1 MiB of JSON, the bound a
  request itself has; contract.md will state it for the app host. The two
  answering routes and the renderers' mount take bodies of 4 MiB, since
  URL encoding can triple a value, so what fits one way in fits all of
  them, and the value is measured once decoded, in the one way in (413).
  A schema whose smallest answer is larger cannot be answered from a page:
  the page says so when an answer is refused for its size, and
  `Workspace.Respond` in process has no such bound. Other routes: 64 KiB.

**Downloads.** Only a digest the run **published**, not any artifact its
instance is linked to. Streamed through `store.ArtifactOpener`, always
`Content-Disposition: attachment` with the published name (encoded by
`mime.FormatMediaType`), `application/octet-stream` and nosniff whatever
media type the agent claimed, so agent content is never a page of this
origin. `Content-Length` is set, so a client could take the download as
finished at its last byte: the copy holds back the last chunk it has read
until the reader reports a verified EOF, and a content error aborts the
connection with the download short. The headers wait for the first chunk
held back, so an artifact read whole by then (an empty one always is) is
verified before a 200 is sent, and a bad one is a 500. Tested with
corruption that keeps the size, and with bytes where an empty artifact
should be. The write deadline moves forward with each write, so
a long download lives and a stalled client does not.

## 5. Requests as pages

**Blocks.** Every v1 block: text (whitespace kept), fields, table
(alignment, citations as links), list, code, citation. All through
`html/template`. Artifacts of code blocks are shown inline while they are
valid UTF-8 and the **page's** total stays within 256 KiB, counting a digest
each time it is shown; the rest are links.

A page must not repeat long content either: each citation is drawn once, at
the end, and a row refers to it by number, with an anchor made from its
position. As the bound that does not depend on finding every such case,
`render` writes into a buffer of at most 16 MiB; a page past it becomes a
short one that says so and names the request's `/api/` route. Tests: a
long citation cited by every row; a page past the bound. A citation's URL is a link only as http
or https, with `rel="noreferrer noopener"`; its host is shown, since an
agent chose it. An artifact citation links the download and states the
page. A `document` is shown as text: this host resolves none. An unknown
`blocks_version` shows title and prompt, says a newer host is needed, and
offers no form.

**The form** is built from the response schema, read in its own key order.
Tables answered per row are recognized first, by the body's
`answer_per_row` and `properties.<table id>`, whether or not the schema or
the table's property states a `type` (ADR 0030 item 9): each row's control
is drawn in its row. Otherwise it draws:

- a value that is a boolean, a string, a number or integer, or an `enum`
  or `const` of scalars;
- an object of such properties.

Any other schema (arrays, deeper objects, type lists, no type outside the
per-row case, boolean schemas), and a form of more than 2000 controls, gets
one raw-JSON field with the schema shown. The limit is there because a
browser and the 4 MiB body must carry the form. **Every** form also links
to its raw-JSON version, since a schema may accept values no control
offers.

Values say exactly what was entered:

- A choice is never preselected, whatever `default` says. An optional one
  has a "no answer" option.
- Strings are text areas, line ends normalized to LF, otherwise sent as
  typed, never trimmed. A blank **required** string is sent as `""`. A
  blank **optional** one is left out, and its label says so; where the
  schema accepts `""`, a "send as empty" box beside it sends that instead.
  That box with text typed is refused as contradictory.
- Numbers are sent as the JSON number typed, never through a float.

Field names are positions, never names from the schema.
`agent.CheckResponse` is the only judge of the
value: the form never offers what it refuses on purpose, and never
replaces it. A refused or busy answer shows the page again with everything
typed. A repeated or unknown field is 400.

A request whose handler this program no longer submits (a module upgraded
since) stays in the lists, marked as one that cannot be answered here, and
its page says so and offers no form. The JSON says `"answerable": false`.

After an answer: redirect to the handler's run. An answered request's page
says so and links that run.

**The operator's name** is a field on the answer form, prefilled from the
session once given, trimmed, 1 to 100 bytes of printable UTF-8, and
required as section 2's one way in has it. It is attribution only.

## 6. Renderers (ADR item 2)

    type RendererEnv struct {
        Store   store.Reader
        Agents  []AgentInfo // the configured agents of this bundle
        Base    string      // "/agents/<bundle>/"
        Respond func(r *http.Request, a Answer) (run string, err error)
        Operator func(ctx context.Context) string
        CSRF     func(ctx context.Context) string
    }
    type Answer struct { Request string; Value json.RawMessage; Operator string }

`bundle` gains imports of `store` and `net/http`, still no host. `Respond`
is section 2's one way in, limited to requests of this bundle's agents. A
renderer collects a missing name in its own form and passes it as
`Operator`. `Respond` works only for the request the renderer is handling,
which must have passed the checks of an unsafe method: from a GET or HEAD,
from another request's context, or after the handler has returned, it is
`ErrNotAllowed` and nothing is made. `bundle` exports the errors a renderer
needs to tell apart: `ErrNotAllowed`, `ErrNoOperator`, `ErrNoRequest`,
`ErrBusy`, `ErrInvalidAnswer`, `ErrStopping`, `ErrUnknownOutcome`.

- Built once, after the workspace opens. A nil handler, or a panic, is
  logged and that bundle has the generic pages alone.
- Mounted behind the host's checks: Host, session, and, for any method but
  GET and HEAD, Origin and CSRF from the `X-CSRF-Token` header or a
  urlencoded form's `csrf` field. The host reads that form to check it,
  within 4 MiB, and hands the renderer the same bytes. Another content type
  needs the header.
- Its path must be clean as sent (no empty, `.` or `..` segment, no `%2F`),
  else 404; the mount is exact, so `/agents/a` and an unknown bundle are
  404.
- The request it gets has no `Cookie` and no `Authorization`, so a module
  never holds the session's credential.
- It writes through a host-owned `http.ResponseWriter`. Every time
  headers go out (a 1xx, the final `WriteHeader`, the first `Write`, a
  `Flush`), that writer sets the host's security headers over whatever the
  renderer put there and drops a `Set-Cookie` of the session's name. What it
  tracks is whether a **final** status went out, not whether any header
  did: if the renderer returns without one, after a 103 too, the host
  writes the 200 itself through the same step. It
  offers `Flush` and write deadlines, not `Unwrap` or `Hijack`, so nothing
  passes it by.
- A panic is logged without its value, which could quote content. Before
  the headers went out the answer is a 500; after, the connection is
  aborted, so a partial page never looks whole.
- The generic pages stay for every request: no answer needs a renderer.

Also written to contract.md: a renderer ends when its request's context
does, or it holds up the process's stop.

## 7. Order of work

Store interface and `storetest`; `Accept`, wake and index; routes with
parameters and the JSON; pages and forms; downloads; renderers; docs
(contract.md sections 4 to 6, CLAUDE.md, ADR as-built). Then the pages
checked in a real browser with a demo bundle.

**Not in this PR:** stopping a run from a page (the store supports it; its
own PR after this one, required before the release), an index for the run list, inline PDF views,
#33, #34, #65.
