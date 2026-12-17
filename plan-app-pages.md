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

**Pending the human operator:** the operator's name is asked for where an
answer is given, not "before anything else" as ADR 0022 item 7 has it
(section 5). The rest of the plan does not depend on it.

## 1. The run list: `store.RunLister` (ADR item 19)

    type RunLister interface {
        RunsByPrefix(ctx context.Context, prefix string, q RunQuery) ([]Run, bool, error)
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

`Workspace.Runs(ctx, agent, q)` wraps it and keeps only runs the host
serves, by the existing `serves`, continuing until the page is full or the
history ends, so a filtered page is never short with more still true.

## 2. Answering without waiting (ADR item 20)

`Workspace.Respond` runs the handler to its end, which can take minutes: a
request cannot wait on it. New:

    func (ws *Workspace) Accept(ctx context.Context, a Answer) (Accepted, error)
    type Accepted struct { Run string; Created bool }

It makes every check `Respond` makes (one shared function), takes the
instance's lock **without waiting**, and makes the handler's run. It
activates nothing and drains nothing, so it takes no admission slot (item
4). The watch activates the run; a wake channel makes that prompt instead
of at the next poll. An instance locked or with an unfinished run is
`ErrBusy` and the request stays open. Once the run exists the answer is
durable: a crash after it changes nothing. A request already answered
returns that run, `Created` false, also when that run is executing.

The run is made on a context a departing browser does not cancel. The
trigger is removed if the run is refused, as in `submit`.

Tests: accepted while another agent's model call holds every slot; a held
lock; two simultaneous answers make one run and both name it; a crash
between the run and its activation; a wake with a long poll interval; an
answer during a stop.

## 3. Open requests (ADR item 21)

A pending approval must not be buried under newer runs, and reading every
record for each page is too slow. `standalone` keeps an index in memory,
built from the record and never stored:

- At `Run`, one goroutine walks every agent's runs, newest first, and
  reads each run's requests.
- `activate` looks at its run again when it ends, whatever the outcome.
- Both call the same idempotent function; the index maps request ID to its
  summary. An answered one is dropped when read: each read checks
  `agent.RequestOpen` for what it returns.

`Workspace.OpenRequests(ctx) (reqs []agent.Request, complete bool, err
error)`, oldest first. `complete` is false while the walk runs or after it
failed, and the page says so. A failed read is retried at the next poll.
Summaries only (no body), so memory is bounded by open requests; the body
is read when one is opened. Tests: a request older than a page of runs, one
opened while the walk runs, a restart, a failed read then a good one.

## 4. Routes

The table gains paths with parameters. A path is still matched as sent,
segment by segment, with no decoding: a parameter is 1 to 255 bytes of
`[A-Za-z0-9._-]`, not `.` or `..`, and anything else is 404. Every ID the
app host makes fits that. The generated tests run every check on every row,
the new ones included.

| Route | Methods | Policy |
|---|---|---|
| `/` | GET | page: agents, open requests, recent runs |
| `/runs?agent=&status=&after=` | GET | page |
| `/runs/{run}` | GET | page |
| `/runs/{run}/artifacts/{digest}` | GET | page |
| `/requests/{request}` | GET, POST | page |
| `/agents/{bundle}/...` | any | page, then the renderer |
| `/api/runs?agent=&status=&after=&limit=` | GET | api |
| `/api/runs/{run}` | GET | api |
| `/api/runs/{run}/artifacts/{digest}` | GET | api |
| `/api/requests` | GET | api |
| `/api/requests/{request}` | GET | api |
| `/api/requests/{request}/response` | POST | api |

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
- Bodies: 1 MiB on the two answering routes, 64 KiB elsewhere.

**Downloads.** Only a digest the run **published**, not any artifact its
instance is linked to. Streamed through `store.ArtifactOpener`, always
`Content-Disposition: attachment` with the published name (encoded by
`mime.FormatMediaType`), `application/octet-stream` and nosniff whatever
media type the agent claimed, so agent content is never a page of this
origin. `Content-Length` is set and a content error aborts the connection,
never ending cleanly. The write deadline moves forward with each write, so
a long download lives and a stalled client does not.

## 5. Requests as pages

**Blocks.** Every v1 block: text (whitespace kept), fields, table
(alignment, citations as links), list, code, citation. All through
`html/template`. A code block's artifact is shown inline up to 256 KiB of
valid UTF-8, and otherwise linked. A citation's URL is a link only as http
or https, with `rel="noreferrer noopener"`; its host is shown, since an
agent chose it. An artifact citation links the download and states the
page. A `document` is shown as text: this host resolves none. An unknown
`blocks_version` shows title and prompt, says a newer host is needed, and
offers no form.

**The form** is built from the response schema, read in its own key order:

- a value that is a boolean, a string, a number or integer, or an `enum`
  or `const` of scalars;
- an object of such properties;
- a table with `answer_per_row`, whose object of rows each hold one of the
  above, drawn in the table's rows.

Any other schema (arrays, deeper objects, type lists, no type, boolean
schemas) gets one raw-JSON field with the schema shown. A form over 2000
fields does too. Field names are positions, never names from the schema. A
choice is never preselected, whatever `default` says: the person chooses.
A blank optional field is left out; a blank required string is sent empty
and judged by the schema. `agent.CheckResponse` is the only judge of the
value: the form never offers what it refuses on purpose, and never
replaces it. A refused or busy answer shows the page again with everything
typed. A repeated or unknown field is 400.

After an answer: redirect to the handler's run. An answered request's page
says so and links that run.

**The operator's name** is a field on the answer form, prefilled from the
session once given, required there, trimmed, 1 to 100 bytes of printable
UTF-8. It is attribution only.

## 6. Renderers (ADR item 2)

    type RendererEnv struct {
        Store   store.Reader
        Agents  []AgentInfo // the configured agents of this bundle
        Base    string      // "/agents/<bundle>/"
        Respond func(ctx context.Context, request string, value json.RawMessage) (run string, err error)
        Operator func(ctx context.Context) string
        CSRF     func(ctx context.Context) string
    }

`bundle` gains imports of `store` and `net/http`, still no host. `Respond`
is `Accept` limited to requests of this bundle's agents, with the request
context's operator; with no name it is `bundle.ErrNoOperator`. `bundle`
exports the errors a renderer needs to tell apart: `ErrNoOperator`,
`ErrNoRequest`, `ErrBusy`, `ErrInvalidAnswer`.

- Built once, after the workspace opens. A nil handler, or a panic, is
  logged and that bundle has the generic pages alone.
- Mounted behind the host's checks: Host, session, and, for any method but
  GET and HEAD, Origin and CSRF from the `X-CSRF-Token` header or a
  urlencoded form's `csrf` field. The host reads that form to check it,
  within 1 MiB, and hands the renderer the same bytes. Another content type
  needs the header.
- Its path must be clean as sent (no empty, `.` or `..` segment, no `%2F`),
  else 404; the mount is exact, so `/agents/a` and an unknown bundle are
  404.
- The request it gets has no `Cookie` and no `Authorization`, so a module
  never holds the session's credential. The host's response headers are set
  first; CSP and frame denial are restored if it changes them.
- A panic is a logged 500 without its value, which could quote content.
- The generic pages stay for every request: no answer needs a renderer.

Also written to contract.md: a renderer ends when its request's context
does, or it holds up the process's stop.

## 7. Order of work

Store interface and `storetest`; `Accept`, wake and index; routes with
parameters and the JSON; pages and forms; downloads; renderers; docs
(contract.md sections 4 to 6, CLAUDE.md, ADR as-built). Then the pages
checked in a real browser with a demo bundle.

**Not in this PR:** stopping a run from a page (the store supports it; no
ADR item asks for it here), an index for the run list, inline PDF views,
#33, #34, #65.
