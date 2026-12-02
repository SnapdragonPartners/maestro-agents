# Plan for #31: requests, responses and display blocks

This file is the plan to review before work starts. It is deleted before
the branch is pushed; the decisions move into ADR 0030.

Design sources: ADR 0024 items 11 to 13 and their amendments (ADR 0003,
0005, 0006, 0021 items 1 and 2), docs/contract.md section 4, ADR 0029 (the
pattern this follows), ADR 0011 (schema subset), ADR 0016 (telemetry).

## Decisions agreed with the human operator (2026-12-01)

1. **Scope:** one PR for requests, responses and display blocks v1.
   ADR 0024 item 14's `Bundle` moves to #32 (the multi-agent host, its
   only consumer); ADR 0030 says so, and the contract's section 5 stays
   planned under #32. No release before #32.
2. **Headless** (ADR 0024 item 11, "declared when configured") is
   deferred to #34 (STM-8): before the in-run wait it changes nothing,
   since between-runs requests stay open and visible either way.
3. **`InstanceStatus.requests`** is bounded by a run: the open requests
   of the instance's newest page of runs (`Runs`, `Newest`, the store's
   default limit), plus `requests_truncated: true` when more runs
   follow. No request record or index in the store. A host that needs
   every open request ever (Morris) keeps its own index, built and
   reconciled from the record with `agent.OpenRequests` (item 11a), never
   from telemetry alone: telemetry is best-effort (ADR 0016: no retry,
   no replay of an event lost to a crash or a failing sink), so a
   `request_opened` event is only a hint to refresh.
4. **The handler's trigger payload carries the full request**, not only
   its ID: `{"request": <Request>, "value", "by", "at", "operator"?}`.
   The handler needs no read of another run's record, and its own record
   shows what was asked. Bounded by the request's size cap (item 9).
   This changes docs/contract.md's `request` field from an ID to the
   request.

## What gets built

### Agent API (package `agent`)

5. **`agent.Request`** (JSON shape as contract section 4): `ID`, `Run`,
   `Instance`, `Kind`, `Title`, `Prompt`, `BlocksVersion`, `Body
   []blocks.Block`, `ResponseSchema json.RawMessage`, `Handler`,
   `OpenedAt`. The agent sets kind, title, prompt, body, schema and
   handler; the runtime sets ID, run, instance, blocks version and
   `OpenedAt` (the commit's store time is not known before the commit,
   so `OpenedAt` is the entry's `store.Entry.At`, filled on read; the
   entry itself does not carry a time).
6. **Opening:** `Transition.Requests []Request` (code states) and
   `Result.Requests []Request` (tools whose contract is
   `atomic_local`; any other tool returning one is `tool_error`), as
   ADR 0029 does for `Publish`. The runtime appends one
   `request_opened` entry per request after the transition or result
   entry (and after any `artifact_published` entries of the same
   transition, so a citation may name an artifact published in the same
   step), in the step's commit.
7. **Request ID:** `<run>.<step>.<n>`, `n` the request's position among
   the step's requests (0-based, counted across the step's results and
   transition in record order), so it is unique in the store (run IDs
   are) and stable across recovery (only a committed step's entries
   exist). Read from the right, it names its run. The ID is also the
   handler run's trigger ID, so it must be a trigger ID every store
   holds. The runtime checks every generated request ID, separators
   included, at open with the file store's actual rule (ADR 0006 item
   12: the identifier percent-encoded byte by byte, every byte outside
   `[a-z0-9_-]` as `%xx`, `.` included, at most 240 encoded bytes),
   exported from `internal/storecore` to `agent` as one function shared
   with the store's own `component` check, so the two cannot drift. A
   request whose ID fails it fails the run (`state_error` /
   `tool_error`) rather than opening a request no store can answer. The
   file store's limit is the strictest of the reference stores (pgstore
   allows 1024 bytes raw, the wire form what its store allows); a host
   store stricter still refuses at `CreateRun` with `ErrInvalid`, which
   `Respond` reports. The readable ID is kept over a hashed fixed-length
   one (`req-<hex>`) so a host can find the run from the ID alone; a run
   ID long enough to fail the check (its encoded form within about 10
   bytes of 240) is pathological.
8. **Manifest:** `Type.Requests []RequestKind{Kind, Handler}`; at most
   one handler per kind. Kinds are the closed set `approval`, `choice`,
   `input`, `review` (others refused at registration). The manifest
   lists them and they enter the manifest digest. A request whose
   (kind, handler) the type does not declare fails the run
   (`state_error` / `tool_error`). Whether the handler is a type the
   host can submit is the host's check: standalone refuses at `Open` a
   program whose type names a handler not in `Program.Submitted`.
9. **Checks at open** (else `state_error` from a code state,
   `tool_error` from a tool):
   - title 1 to 200 bytes, prompt up to 4 KiB, UTF-8, no control bytes
     except `\n` and `\t` in the prompt;
   - `ResponseSchema` compiles in the ADR 0011 subset
     (`internal/jsonschema`); required (no schema-less request);
   - the body validates as blocks v1 (below);
   - each artifact a block names (citation `artifact`, code `artifact`)
     is published by the run, in this step or before (checkpoint plus
     tail), which guarantees it is linked to the instance (ADR 0024
     item 9) and gives the host its name and media type;
   - at most `MaxRequests` (100) per run; the encoded request at most
     `MaxRequestBytes` (1 MiB).
10. **Checkpoint** carries the run's opened requests' summaries
    (`id`, `kind`, `title`, `handler`) like `published`; recovery adds
    the tail's. The full request lives only in its entry.
11. **Reading a request:** `agent.FindRequest(ctx, reader, id)
    (Request, error)` parses the run from the ID, reads the run and its
    entries and returns the request with `OpenedAt` filled
    (`ErrNotFound` if none). `agent.RequestOpen(ctx, reader, req)`
    reports whether it is open: no run on (instance, request ID).
11a. **Reconciling a host's index:** `agent.RunRequests(ctx, reader,
    run) ([]Request, error)` returns every request a run opened, from
    its whole record; `agent.OpenRequests(ctx, reader, instance,
    store.RunQuery) (RequestPage, error)` pages the instance's runs
    exactly as `Reader.Runs` does (same cursor, limit and order) and
    returns `RequestPage{Requests, Next, More}`: the open requests of
    that page's runs, `Next` the last scanned run's ID (the next call's
    `RunQuery.After`, set whenever the page scanned any run, whether or
    not it had open requests) and `More` as `Reader.Runs` reports it, so
    a host can walk an instance's whole history, at its own pace, and
    rebuild or reconcile its index. Bounded per call by the page.
12. **Answering:** `agent.CheckResponse(req, value) error` validates
    the value against the schema (and is the only path that should be
    used: the response schema is the authority). `agent.Response`
    is the handler's payload (decision 4), with `agent.DecodeResponse`
    for the handler to read `Env.Trigger()`.
13. **Status:** `RunStatus.requests` becomes the run's open requests
    (`id`, `kind`, `title`, `handler`), from the checkpoint and tail,
    each checked with `RunByTrigger`; bounded by `MaxRequests`.
    `InstanceStatus.requests` per decision 3, newest run first, each
    run's in record order. A terminal run's requests come from its
    whole record (as its artifacts do).
14. **Telemetry:** a `request_opened` event: request ID, kind, handler;
    title in `Detail` through the redactor.
15. **`ArtifactReferences`** needs no change: block artifacts are
    publications already referenced by `artifact_published`.

### Display blocks v1 (new package `blocks`, at the module root, public)

16. Closed vocabulary, `blocks.Version = 1`; Go types with strict JSON
    (`type` discriminator; unknown type or field refused when the
    runtime validates; a host decoding a newer version falls back to
    title and prompt):
    - `text` {`text`};
    - `fields` {`fields`: [{`label`, `value`}]};
    - `table` {`id`, `columns`: [{`id`, `label`, `align`?:
      `left`|`right`|`center`}], `rows`: [{`id`, `cells`: {col id:
      string}, `citations`?: [citation id]}], `answer_per_row`?};
    - `list` {`items`: [string]};
    - `code` {`language`?, exactly one of `text` or `artifact`};
    - `citation` {`id`, `source`: exactly one of
      {`artifact`, `page`?, `boxes`?: [[x0,y0,x1,y1]]} | {`document`} |
      {`url`}, `label`?}.
17. Validation (`blocks.Validate(body, schema)`): block IDs (table,
    citation) unique within the body, IDs `[A-Za-z0-9._-]{1,64}`;
    columns and row IDs unique per table; cells name only declared
    columns; row citations name citations in the body; boxes need an
    artifact and a page ≥ 1, finite coordinates with x0≤x1, y0≤y1 (PDF
    points from the top-left); URLs absolute `http`/`https`; a digest 64
    lowercase hex; a `table` with `answer_per_row` requires the response
    schema to have `properties.<table id>` an object schema whose
    `properties` keys are exactly the row IDs (so a renderer can offer a
    per-row answer and the schema still decides what each accepts).
    Limits: at most 256 blocks, 1000 rows per table, 50 columns.
18. `blocks` depends on nothing in the module except the schema check it
    is handed (it is given a decoded schema map, so `internal/jsonschema`
    stays internal).

### Store (ADR 0006 amendment named in ADR 0024)

19. **`Reader.RunByTrigger(ctx, instance, triggerID) (Run, bool,
    error)`**: the run made for (instance, trigger ID), whether or not
    the trigger is still queued. Memory and file stores (the file store
    has the index `instances/<instance>/runs/<trigger>.json`), pgstore
    (the `UNIQUE (instance, trigger_id)` index exists: a new sqlc query,
    no migration, `SchemaVersion` unchanged), the wire form (route
    `GET /v1/instances/{instance}/runs-by-trigger/{trigger}`,
    `OpRunByTrigger`, authorized on the instance), and a `storetest`
    case (found, absent, after trigger removal, other instance).
    Breaking for host stores: in the release notes.

### Standalone host

20. `Submission` gains `TriggerID` (caller-chosen; empty keeps
    `submitted:<hex>`; ADR 0021 item 2 amended as ADR 0024 says). With a
    `TriggerID`, an existing run for it is returned as the report (no
    new run) and a refused one (`ErrBusy`) leaves no trigger behind, as
    today. **No `Submission.Principal`:** ADR 0024 says the standalone
    and app hosts pass none, and a principal carried only in memory is
    lost if the run is made but the host stops before `run_started`
    (the scheduler and `drain` then activate it under the configured
    principal). ADR 0021 item 1's amendment is stated in ADR 0030 as a
    rule for hosts that authenticate responders (Morris): the
    responder's principal must be durable with the run before its first
    activation (in the host's own run index, or derived on every
    activation from the run record's trigger, whose payload the host
    built and whose `by` it authenticated), and every activation path
    must restore it; the library adds a field when a host of its own
    needs one (#32 if the app host does), with a shutdown/reopen test.
21. `Host.Respond(ctx, requestID, value, operator) (Report, error)`:
    `FindRequest`, check the request belongs to an instance this host
    serves and that its handler is in `Program.Submitted`, open
    (else returns the existing run's report, `answered` true),
    `CheckResponse` (else `ErrInvalid`), then `Submit` with
    `TriggerID = request ID`, payload decision 4's response, `by` the
    configured principal, `at` the host's clock. `ErrBusy` leaves the
    request open.
22. No CLI command or HTTP route in this PR (the app host's generic
    request pages are #32).

## Tests

- agent: open from code state and atomic_local tool; refused from other
  tools; undeclared kind/handler; every check in item 9 one case each;
  request ID across recovery (a step re-run after a crash commits the
  same IDs); checkpoint carries summaries; status open/answered;
  instance status bounded and truncated; telemetry event; CheckResponse
  accept/refuse; handler decodes payload.
- blocks: every block valid and each invalid case; answer_per_row
  schema match and mismatch; unknown type/field.
- store: storetest RunByTrigger over memory, file, wire (memory and
  file), pgstore (when the DSN is set).
- agent: RunRequests and OpenRequests paging (cursor, more, answered
  ones excluded; an empty intermediate page with more runs remaining
  returns its `Next`, and the walk continues to an older run's open
  request); request ID encoded-length check with a dot-heavy run
  ID (raw short, encoded over 240).
- standalone: Respond end to end (open, answer, repeat answer finds the
  run, busy leaves open, invalid value refused, unknown request).

## Docs

ADR 0030 (requests, responses, blocks; Proposed; amends ADR 0024 items
11, 12, 14 (bundle to #32), 18; ADR 0006; ADR 0021 items 1 and 2; ADR
0011 manifest listing); docs/contract.md section 4 marked built with the
final JSON; CLAUDE.md (current state, load-bearing bullet, layout
`blocks/`); docs/MVP.md if it lists the gap.

## Not in this PR

`Bundle` (#32); headless (#34); in-run wait (#34); generic request pages
and a CLI to answer (#32); TOOL-4 pending verdict.
