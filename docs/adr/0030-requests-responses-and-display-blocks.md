# 0030. Requests, responses and display blocks

- **Status:** Proposed; amended by ADR-0034
- **Date:** 2026-12-01

## Context

ADR 0024 items 11 and 12 decided the shape of the generic
request/response model and its display blocks, and item 14 a module's
`Bundle`; [docs/contract.md](../contract.md) section 4 gave the first
JSON. No agent defines the model, the intake agent included: it has to
serve a Maestro coding-agent port (an architect agent answers the
coder), the Sage-to-Addepar pipelines (row-by-row choices over unmatched
accounts), a SharePoint research agent (citations to documents the host
resolves) and the intake agent's review alike. ADR 0024 left the exact
JSON, the per-row answer's schema form, and how agent code opens a
request to the issue that builds it (#31).

The pattern is ADR 0029's: agent code writes only through its step's
commit (ADR 0005, ADR 0007), and a status is bounded by its run, never
by its instance's history (ADR 0024 item 7).

The human operator decided, on #31:

- `Bundle` moves to #32, the multi-agent host, its only consumer.
- Declaring a host headless waits for the in-run wait (#34, STM-8):
  before it, declaring one changes nothing, since a between-runs request
  stays open and visible either way.
- An instance's status lists the open requests of its newest runs,
  bounded by one page of runs and saying when it is truncated, rather
  than the store gaining a request record and index.
- The handler's run gets the whole request in its payload, not only its
  ID.

Codex reviewed the plan before code (three rounds); its findings are
items 6, 13 and 17 below.

## Decision

### Opening a request

1. **A request is `agent.Request`**, JSON as docs/contract.md section 4
   gives it: `id`, `run`, `instance`, `kind`, `title`, `prompt`,
   `blocks_version`, `body`, `response_schema`, `handler`, and
   `opened_at` when read. The agent sets the kind, title, prompt, body,
   schema and handler; the runtime sets the ID, run, instance and blocks
   version, replacing whatever they held.
2. **Agent code opens requests the way it publishes** (ADR 0029):
   `Transition.Requests` from a code state, `Result.Requests` from a
   tool whose contract is `atomic_local` (any other tool returning one
   fails the run with `tool_error`). The runtime appends one
   `request_opened` entry per request (payload `{"request": ...}`, the
   request without `opened_at`) after the transition or result entry
   and after that step's `artifact_published` entries, in the step's
   commit.
3. **The ID is `<run>.<step>.<n>`**, `n` counting the requests the step
   has opened, across a model turn's several result commits: unique in
   the store, because run IDs are, and stable across recovery, because
   only a committed step's entries exist and a re-run step opens the
   same requests at the same positions. It reads from the right (two
   decimal fields after the run ID), so a host finds the run from the ID
   alone; `agent.FindRequest` does. A hashed fixed-length ID was
   rejected: the host would need the run beside it.
4. **The manifest declares the kinds a type opens** (ADR 0024 item 11):
   `Type.Requests`, a list of `RequestKind{Kind, Handler}`, each kind one
   of `approval`, `choice`, `input` and `review`, declared once, with a
   handler. Registration refuses anything else. The manifest lists them
   (`requests`, omitted when empty, so existing manifests' digests do not
   change). A request whose (kind, handler) the type does not declare
   fails the run. Whether the handler is a type the host can submit is
   the host's check (item 14).
5. **The runtime checks every request when it opens** (else
   `state_error` from a code state, `tool_error` from a tool):
   - a title of 1 to 200 bytes, a prompt of at most 4 KiB, valid UTF-8,
     with no control characters except newline and tab in the prompt;
   - a response schema, required, that compiles in ADR 0011's subset,
     with no key repeated in any object (`DecodeResponse`, which reads
     the payload that embeds it, refuses one);
   - a body that version 1 accepts (item 8);
   - every artifact the body names published by the run, in this step or
     before: that links it to the instance (ADR 0024 item 9), so the host
     can read it, and gives the host its name and media type;
   - at most `MaxRequests` (100) per run, each at most `MaxRequestBytes`
     (1 MiB) encoded.
6. **The ID is checked with the store's own rule.** The file store
   encodes every byte outside `[a-z0-9_-]` as `%xx`, `.` included, and
   holds at most 240 encoded bytes in a component (ADR 0006 item 12).
   The runtime checks each generated ID, separators included, with
   `storecore.CheckID`, the function the store itself uses, so the rules
   cannot drift; a run ID within about ten encoded bytes of the limit
   makes requests that are refused at open rather than requests no store
   could answer. The file store's limit is the strictest of the reference
   stores; a host store stricter still refuses the response's
   `CreateRun` with `ErrInvalid`.
7. **The checkpoint carries the run's requests** (`id`, `kind`, `title`,
   `handler`), as it carries publications; recovery adds the tail's, and
   a status reads the checkpoint and the entries after it. The full
   request lives only in its entry. A `request_opened` entry past a
   checkpoint follows its tool's result in the turn, as a publication
   does.

### Display blocks

8. **The vocabulary is the public package `blocks`**, version 1, with
   no dependency in the module, so hosts, renderers and other languages
   read the same shapes. A `blocks.Block` has a `type` and only that
   type's fields:
   - `text` {`text`};
   - `fields` {`fields`: [{`label`, `value`}]};
   - `table` {`id`, `columns`: [{`id`, `label`, `align`}], `rows`:
     [{`id`, `cells`, `citations`}], `answer_per_row`};
   - `list` {`items`};
   - `code` {`language`, and exactly one of `text` or `artifact`};
   - `citation` {`id`, `source`, `label`}, the source exactly one of an
     artifact (with an optional `page` from 1 and `boxes`, each
     `[x0, y0, x1, y1]` in PDF points from the page's top-left corner),
     a `document` the host resolves, or an absolute http or https
     `url`.

   `blocks.Validate` refuses an unknown type, a field another type
   uses, empty required text, invalid UTF-8, IDs outside
   `[A-Za-z0-9._-]{1,64}`, a table or citation ID used twice in a body,
   a repeated column or row ID, a cell for an undeclared column, a row
   citing a citation the body lacks, a malformed digest or URL, a box
   that is not finite and ordered, and bodies over 256 blocks, tables
   over 1000 rows or 50 columns. It returns the digests the body names
   and the tables answered row by row.
9. **A table answered row by row has its property in the response
   schema** (the form ADR 0024 left open): `properties.<table id>` is an
   object schema whose `properties` are exactly the table's row IDs, and
   both it and the schema's top level admit an object (a `type`, if
   given, including `object`, and no `enum` or `const`), and the table's
   `required`, if any, names only row IDs, so the answer a
   renderer builds is one the schema can accept. A
   renderer offers an answer per row, and the schema still decides what
   each row accepts, so a pipeline's batch of unmatched accounts and a
   batch of records to review are one shape.

### Answering

10. **A request is open until its handler's run exists**: no run for
    (instance, request ID) as the trigger ID. The reader gains
    `RunByTrigger(instance, triggerID)`, the run `CreateRun` returns for
    that trigger whether or not the trigger is still queued: the memory
    and file stores read their trigger index, the Postgres store its
    unique index on (instance, trigger ID) with no migration, the wire
    form serves `GET /v1/instances/{instance}/run-by-trigger/{trigger}`
    (`OpRunByTrigger`, authorized on the instance), and `storetest`
    checks it. `agent.RequestOpen` asks it.
11. **A response is checked against its request's schema**,
    `agent.CheckResponse`, the authority on what may be answered. A
    host checks every response with it before submitting the handler's
    run. It also refuses a value with a key repeated in any object,
    which the schema's validator would pass but the handler's
    `DecodeResponse` could not read.
12. **The handler's payload is `agent.Response`**: the whole request as
    opened, the value, `by` (the principal the host authenticated),
    `at`, and `operator`, a typed name kept as attribution only. The
    handler reads it with `agent.DecodeResponse`. The request is bounded
    by item 5's 1 MiB.
13. **No principal travels in a standalone submission.** ADR 0024 says
    the standalone and app hosts pass none, and a principal held only in
    memory would be lost if the run were made but the host stopped
    before `run_started`: the scheduler and `Submit`'s drain would then
    activate it under the configured principal. ADR 0021 item 1's
    amendment stands as a rule for a host that authenticates responders
    (Morris): the responder's principal is durable with the run before
    its first activation (in the host's own run index, or derived on
    every activation from the run record's trigger, whose payload the
    host built and whose `by` it authenticated), and every activation
    path restores it. The library adds a field when a host of its own
    needs one, with a shutdown and reopen test.
14. **The standalone host answers in process.** `Submission.TriggerID`
    is the caller's trigger identity (ADR 0021 item 2, as ADR 0024
    amends it): with one, a trigger that already has its run makes none
    and reports that run (`Activated` false), looked up before any
    unrelated run on the instance is drained, so a repeated answer is
    never `ErrBusy` and does no other work (the trigger's own run, if
    unfinished, is drained and then reported); one the store cannot
    hold is `ErrInvalid` before anything is written; without one, the
    host draws `submitted:<hex>` as before. `Host.Respond(ctx, Answer)`
    finds the request (`ErrNoRequest` if none), refuses a handler the
    program does not submit, reports the handler's run if it already
    exists, whatever the new answer holds, checks the value (`ErrInvalid` wrapping
    `agent.ErrInvalidResponse`), and submits the handler on the
    request's instance with the request's ID as its trigger ID, `by`
    the configured principal and `at` the host's clock. A second answer
    reports the first one's run. `ErrBusy` leaves the request open.
    Validation refuses a configuration whose configured or submitted
    types declare a handler not in `Program.Submitted`.

### Listing

15. **A run's status lists its open requests** (`id`, `kind`, `title`,
    `handler`) in record order: from the checkpoint and the entries
    after it while the run is not terminal, from the whole record once
    it is, each checked with `RunByTrigger`, at most 100.
16. **An instance's status lists the open requests of its newest page of
    runs** (`Reader.Runs`, newest first, the store's default page size),
    the active run's from its status, and `requests_truncated` when
    older runs exist. It is bounded by that page, never the instance's
    history.
17. **A host's complete index is built from the record**, never from
    telemetry alone, which is best-effort (ADR 0016: no retry, and no
    replay of an event lost to a crash or a failing sink).
    `agent.RunRequests(run)` returns every request a run opened, and
    `agent.OpenRequests(instance, RunQuery)` pages an instance's runs
    exactly as `Reader.Runs` does, returning a `RequestPage` of the page's
    open requests, `Next` (the last run scanned, the next query's
    `After`, set even for a page with no open requests) and `More`. A
    `request_opened` event (request ID, kind and handler; the title in
    `Detail`, through the redactor) is a hint to refresh.

### Amendments

- **ADR 0004, items 2 and 3; ADR 0007, item 8:** the record gains the
  `request_opened` entry kind, and the checkpoint the run's requests
  (items 2 and 7).
- **ADR 0006:** the reader gains `RunByTrigger`, as ADR 0024's
  amendment to it named (item 10).
- **ADR 0007, item 10:** a code state's `Transition` carries requests
  (item 2).
- **ADR 0008, items 4 and 8:** an atomic local transaction's `Result`
  may carry requests, committed with its result (item 2).
- **ADR 0011:** a manifest declares its request kinds and their
  handlers (item 4).
- **ADR 0016, items 1, 2 and 3:** a `request_opened` entry has its
  event, carrying the request's ID, kind and handler; its title joins
  the free text in `Detail` (item 17).
- **ADR 0021, items 1 and 2:** a submission carries a trigger identity
  (item 14); the principal stays the configured one in the standalone
  host, and item 13 states the rule for hosts that pass a responder's.
- **ADR 0024, items 11, 12, 14 and 18:** items 11 and 12 are built as
  decided here, with the response's `request` the whole request, not
  its ID (item 12); item 14's `Bundle` moves to #32; headless moves to
  #34; item 18's gap list: requests and blocks are built.
  docs/contract.md section 4 is no longer planned, and its "Not decided
  here" entries on the blocks' JSON and the per-row schema are decided.
- **ADR 0026:** the wire form gains the `RunByTrigger` route (item 10).

## Consequences

- An agent asks for something without knowing who answers or how it is
  drawn: Morris, the app host and a CLI render the same blocks.
- A host answers with three calls it already has the pieces for: read
  the request, check the value, submit the handler with the request's
  ID as its trigger ID. A repeated answer costs nothing.
- Host stores implement one more reader method (breaking before v1,
  noted in the release notes); the Postgres store needs no migration.
- An instance's status reads up to a page of runs' records for its
  requests, so it costs more than before for instances with many runs;
  a host that polls it often for a busy pipeline keeps its own index.

## Rejected alternatives

- **A store record and index of requests.** It would make an instance's
  open requests one query, at the price of a schema change, a migration
  and a second record of what the execution record already holds. The
  human operator chose the bounded scan.
- **Telemetry as the host's index.** Events are best-effort.
- **The response's `request` as an ID only.** The handler would need a
  read of another run's record, and its own record would not show what
  was asked.
- **A per-row answer as an array of `{row, value}`.** The schema could
  not then give each row its own constraint, and every renderer would
  have to match rows by value.
- **Requests from any tool.** Opening a request is a durable write; only
  an atomic local transaction's writes ride its result's commit.

## Not decided here

- `Bundle` (#32) and the app host's generic request pages (#32).
- Headless hosts and the in-run wait (#34, STM-8).
- A CLI to answer requests in the standalone host.
- Purging answered requests (ADR 0024's purging entry).

## References

- ADRs [0024](0024-the-external-contract.md) items 11 to 14,
  [0029](0029-published-artifacts.md), [0006](0006-store-interface.md),
  [0011](0011-manifests.md), [0016](0016-telemetry-logging-and-credentials.md),
  [0021](0021-review-writes-approval-and-export.md),
  [0026](0026-the-store-wire-form.md)
- [docs/contract.md](../contract.md) section 4
- Issue [#31](https://github.com/SnapdragonPartners/maestro-agents/issues/31)
- Maestro ADR 0030 (the requester declares what may be answered)
