# The external contract

This is the reference for anyone who runs agents built on
`maestro-agents`: Morris's worker service, the macOS app
(`maestro-agents-macos`), and an agent's own CLI. It also covers what an
agent module exports. The decisions behind it are
[ADR 0024](adr/0024-the-external-contract.md). Where this document and
an ADR disagree, the ADR wins, and this document is fixed.

There is **one contract for every consumer**. Every value crossing a
seam is a Go type with one JSON form. In process it travels as a Go
value, and across a process boundary as that JSON.

Each part is marked:

- **exists**: in the library today, with the ADR that defines it.
- **planned**: decided in ADR 0024 but not built. Wire against the shape
  given here. The tracking issue is named beside it.

Contents:

1. [Running agents: what a host provides and calls](#1-running-agents-what-a-host-provides-and-calls)
2. [Run status](#2-run-status)
3. [Stores: Postgres and the wire form](#3-stores-postgres-and-the-wire-form)
4. [Requests and responses](#4-requests-and-responses)
5. [What an agent module exports](#5-what-an-agent-module-exports)
6. [The app process](#6-the-app-process)
7. [MCP tools](#7-mcp-tools)

## 1. Running agents: what a host provides and calls

### What the host provides

| Seam | Go type | Status | What it does |
|---|---|---|---|
| Store | `store.Store` | exists ([ADR 0006](adr/0006-store-interface.md)) | Every durable record. One fenced, atomic `Commit`, the control plane and the reader. Prove a host store with `store/storetest`. |
| Model client | `*agent.ModelClient`, from `agent.NewModelClient` | exists ([ADR 0014](adr/0014-model-client-and-attempt-admission.md)) | Wraps the host's `maestro-llms` client and its rate limiter. Admits and records every provider attempt. No other client compiles. |
| Policy | `agent.Policy` | exists ([ADR 0008](adr/0008-model-states.md), item 5) | Allows or denies every tool call. Holding a call for approval (TOOL-4) is **not built**: a `pending` verdict fails the run with `config_error` ([ADR 0011](adr/0011-manifests.md)). A run asks a person through a request instead (section 4). |
| Credentials | `agent.CredentialProvider` | exists ([ADR 0016](adr/0016-telemetry-logging-and-credentials.md)) | Serves a tool a credential at call time, keyed by the run context (run, principal). Never reaches agent code. |
| Telemetry | `agent.Sink`, `agent.Redactor` | exists (ADR 0016) | One event per committed record entry: IDs, names, counts and codes, never content. Free text leaves only through the redactor. |
| Model errors in the log | `agent.WithModelErrorLog(func(text string) string)` | exists (ADR 0033) | Optional. A model error's full text reaches the host's log only as this function leaves it; without it the log has the error's class. Records never keep a model error's text: a `model_failure` entry and a `model_error` outcome's detail carry a summary (a provider error's kind and HTTP status, else `canceled`, `deadline`, `network` or `other`). |
| Logging | `*slog.Logger` | exists (ADR 0016) | One logger for the runtime, agent types and tools. |
| Tool sources | `agent.ToolSource`, in `ActivationInput.ToolSources` | exists ([ADR 0025](adr/0025-mcp-served-tools.md)), with the MCP adapter `mcptools` | Serves an agent type's served tools (an MCP server, say). Built for the run's principal; the host owns its transport, token and renewal. See section 7. |
| Input sources | `agent.InputSource`, in `ActivationInput.Inputs` | exists ([ADR 0031](adr/0031-input-sources.md)) | Serves a run's trigger input by reference (a folder, the host's store, its own database). Built for the run's principal; streams. See "Inputs" below. |

### What the host calls

| Call | Status | Use |
|---|---|---|
| `agent.NewRegistry`, `Registry.Register` | exists | Register each agent type explicitly (MAN-3). |
| `Registry.Manifest(name)` | exists ([ADR 0011](adr/0011-manifests.md)) | The type's `Manifest` value (and whether the type exists), whose JSON form is the catalogue entry: name, version, triggers, configuration schema, default budgets, states, tools, skills, templates. Morris builds its catalogue and its "propose a run" tool from it. |
| `Registry.CheckStart(agentType, triggerKind, config, budgets)` | exists ([ADR 0024](adr/0024-the-external-contract.md), item 5) | Checks a start without a run: the trigger kind, the configuration against the type's schema, and the budgets (the type's defaults filling zero ones), returning every problem as `[]agent.StartProblem` (`check`, `reason`, and `budget` or `pointer` where they apply, `detail`). `reason` is what the start would fail with: `config_error`, or `budget_unenforceable` for a cost budget; an unregistered type has none (`Activate` refuses the run). The namespace and principal are not checked: the host assigns them and checks them itself. Nor is the trigger payload's `input` (check `input_sources`): `agent.CheckTriggerInput(payload, sources)` makes that check, as `Registry.CheckToolSources` makes `tool_sources`. Use it before a confirmation box or before saving a setup. The start itself checks again, with the same code. |
| `Registry.CheckToolSources(ctx, agentType, sources)` | exists ([ADR 0025](adr/0025-mcp-served-tools.md), item 4) | The start's check of the tool sources, without a run: each source the type declares present and listing its tools, and offering every served tool the type grants. Problems are `[]agent.StartProblem` with check `tool_sources` and reason `config_error`; an unregistered type is one problem with check `agent_type` and no reason, as from `CheckStart`. Unlike `CheckStart` it makes network calls. |
| `ControlPlane.EnqueueTrigger`, `CreateRun`, `RemoveTrigger` | exists ([ADR 0005](adr/0005-storage-one-fenced-commit.md)) | Create a run, idempotently on (instance, trigger ID). |
| `ControlPlane.Claim`, `Heartbeat`, `Release` | exists ([ADR 0003](adr/0003-run-model-identities-and-activation-results.md)) | Lease the instance before activating, and keep the lease alive. `Heartbeat` also returns the active run's cancel request, if any (below). |
| `agent.NewController(store, registry, opts...)` | exists | One controller serves every instance, concurrently. |
| `Controller.Activate(ctx, ActivationInput)` | exists ([ADR 0007](adr/0007-agent-types-and-the-run-controller.md)) | Run a claimed run up to `MaxSteps` steps, or to its end. |
| `ControlPlane.RequestCancel(ctx, run, cause)`, `Reader.CancelRequest(run)` | exists ([ADR 0024](adr/0024-the-external-contract.md), item 6) | Stop a run, whoever is executing it (below). |
| `agent.Status(ctx, reader, run)`, `agent.InstanceStatus(ctx, reader, instance)`, `Reader.Runs(ctx, instance, RunQuery)` | exists ([ADR 0024](adr/0024-the-external-contract.md), item 7) | A run's or an instance's derived status, and an instance's runs paged: section 2. |
| `agent.FindRequest`, `agent.CheckResponse`, `agent.RunRequests`, `agent.ScanRequests`, `agent.OpenRequests`, `Reader.RunByTrigger(ctx, instance, triggerID)` | exists ([ADR 0030](adr/0030-requests-responses-and-display-blocks.md)) | Read a request, check a response, and find open requests; a request is open until a run exists for its ID as the trigger ID: section 4. |

`ActivationInput` (exists) carries:

- the model client;
- the scope (the run) and the fence from the claim;
- the configuration, the namespace, the principal and the budgets,
  which are recorded when the run starts and fixed for the run;
- `MaxSteps`;
- the tool sources, by the source names the type's served tools declare
  (section 7);
- the input sources, by source name (below).

### Inputs (exists, ADR 0031)

Agent code never sees a host path. A trigger that carries an input puts
a reference in its payload's top-level `input` member, an `agent.Input`:

```json
{"input": {"source": "store", "key": "sha256:9f2c…", "sha256": "9f2c…",
           "size": 48213, "name": "statement.pdf", "media_type": "application/pdf"}}
```

- `source` names one of the host's input sources (1 to 64 bytes of
  `a-z`, `0-9`, `_`, `-`); `key` is opaque, meaningful only to that
  source; `sha256` and `size` are the bytes' identity. One input per
  trigger.
- The agent reads it with `Env.OpenInput(ctx)`, which opens the run's
  trigger input and nothing else, checking the bytes against `sha256`
  and `size` as they stream (`agent.ErrInputChanged` otherwise).
- A source's `Open` gets the run context (principal, run, instance),
  the activation's fence and the reference. The run's failures:
  `agent.ErrNoInput` (`OpenInput` in a run whose trigger carries no
  input), and from the open or a read `agent.ErrInputNotFound` (the key names nothing),
  `agent.ErrInputChanged` (the bytes are not the reference's, by the
  runtime's check or the source's word) and `agent.ErrInvalidInput`
  (the source refuses the reference as malformed). Any other error
  (`agent.ErrInputUnreachable`, anything unclassified, any other
  failure mid-stream, a store's own failed content check) is transient: the activation ends with
  `agent.ErrStoreFailure` and the run stays runnable for the host to
  retry. A key must keep naming the same bytes: recovery opens it again.
- The start fails a run whose `input` is malformed or names a source the
  host does not pass with `config_error`, check `input_sources`
  (the constant `agent.CheckInputSources`);
  `agent.CheckTriggerInput(payload, sources)` makes that check without
  a run, which `Registry.CheckStart` does not.
- `agent.StoreInputSource(reader)` serves keys `sha256:<hex>` from
  artifacts linked to the run's instance, and `agent.StageInput` puts an
  input there ahead of its run (claim, upload or commit, release),
  returning the reference to put in the trigger. Morris, with the
  Postgres store and its blobs, needs no source of its own.
- The standalone host passes `folder` (a watched folder's base names)
  and `one_shot` (an operator's files by absolute path) to its folder
  and one-shot runs only, never a submitted run; its payloads
  also carry the deprecated `standalone.FileTrigger` fields until
  agents have moved. The app host (section 6) passes only `folder`,
  rooted at the run's agent's inbox, to its watch's runs, and its
  payloads carry the reference alone.

The **principal** is the host's opaque name for whose authority the run
acts under. Morris passes the user who clicked Confirm.

### The run lifecycle a host drives

1. **Create the run.** `EnqueueTrigger`, then `CreateRun` (conditional
   on instance and trigger ID), then `RemoveTrigger`. A run is created
   `runnable`. The trigger is whatever starts a run: a file, a click, a
   submitted response. Schedule triggers, for continuously running
   agents (MODE-4), are planned (#33).
2. **Claim it.** Find ready runs with `Reader.Claimable`, then call
   `Claim(instance, owner, lease)`. The ownership returned gives the
   fence.
3. **Activate it.** While it runs, call `Heartbeat` at a fraction of the
   lease:
   - a heartbeat that finds ownership gone cancels the activation's
     context;
   - a heartbeat that returns a cancel request cancels it with
     `context.WithCancelCause` and the matching cause,
     `agent.CancelCause(req.Cause)`: `agent.ErrOperator`,
     `agent.ErrSuperseded`, `agent.ErrUnauthorized` or `agent.ErrExpired`
     (ADR 0034).
4. **Read the result.**
   - An `Outcome` means its commit is confirmed. The activation released
     the claim in that commit.
   - An error means there is no confirmed outcome. Release the claim if
     you still hold it, reread the run record, and retry from step 2
     (ADR 0003, item 14). A store failure is never a run failure.
5. **Shut down.** On shutdown, cancel the context with no cause, or any
   cause other than the cancellation causes above. The run keeps its disposition
   (`runnable`), and the next claimant continues it.

Delivery is at least once (DEL-1). Recovery replays at most one step
(ADR 0004).

### Run statuses and reasons (exists, RUN-3)

The stored status is one of `runnable`, `waiting` (never produced
before STM-8), `succeeded`, `failed` or `cancelled`. Each carries a
`reason` (`{"code": "...", "budget": "..."}`), and the codes allowed
depend on the status:

| Status | Reason codes |
|---|---|
| `runnable` | none (an empty reason: created, not yet activated), `step_limit`, `shutdown` |
| `waiting` | the awaited input (STM-8, planned, #71); no run enters `waiting` before then |
| `succeeded` | `changed`, `no_change` |
| `failed` | `budget_exhausted`, `budget_unenforceable`, `model_error`, `tool_error`, `invalid_output`, `wrap_up_failed`, `object_conflict`, `state_error`, `config_error` |
| `cancelled` | `operator`, `superseded`, `unauthorized`, `expired` |

There is no stored `running` status. Section 2 derives one.

### Stopping a run (exists, ADR 0024 item 6)

`RequestCancel(ctx, run, cause)` records a cancel request, with the cause
`operator`, `superseded`, `unauthorized` or `expired` (a request's
deadline passed, [ADR 0034](adr/0034-request-deadlines-reasons-and-expiry.md);
the run ends with the reason `expired`, so a host tells an expiry from
a cancel). Use `unauthorized` when the
run's principal no longer holds the authority the run started under (a
host that re-checks it at each lease); the run ends `cancelled` with
that reason, never as stopped by an operator. A host that finds the
loss while it holds the lease may also cancel the activation directly
with `agent.ErrUnauthorized`. It is unfenced and idempotent: the first
cause stands. The request is a record of its own, not part of the run
record, so it never makes the executing activation's commit conflict.
`Reader.CancelRequest(run)` reads it, and it does nothing to a terminal
run.

```go
req, recorded, err := st.RequestCancel(ctx, runID, store.CancelOperator)
// req: {"requested_at": "...", "run": "...", "cause": "operator"}
// recorded false: the run was already terminal, and nothing was recorded.
// A run that already has a request returns it, its first cause standing.
// An unknown run is store.ErrNotFound; another cause, store.ErrInvalid.

own, req, err := st.Heartbeat(ctx, fence, lease) // req is nil, or the request
if req != nil {
	cancel(agent.CancelCause(req.Cause)) // the activation's CancelCauseFunc
}
```

- **If the run is executing,** the executing host learns of the request
  from its next heartbeat and cancels the activation with the matching
  cause. The run commits `cancelled` at its next safe point.
- **If the run is ready,** the next activation commits `cancelled`
  before taking any step, so the host claims it at once (the standalone
  host does, past any retry delay). The request decides even over a
  deadline already passed.

The status shows phase `stopping` until the run is terminal.

Stopping is a request, and the run's own commit decides. If the run's
final commit lands before the request, the run keeps that outcome, and
its status never shows `stopping`.

**Ending a run without an activation** (ADR 0034 item 10, #63). A
control plane with no registry (Morris's run service, on its own store)
ends a run that has a cancel request, or is a closure (below), with
`agent.EndCancelled(ctx, st, runID, agent.EndOptions{Owner: ...})`. It
never loads the run's type or decodes its data: it claims the instance
(`agent.EndLease`), reads the run again under the claim, keeps the
run's consumption from its checkpoint and record as recovery does, and
commits `activation_started` and an outcome (`cancelled`, the request's
cause as the reason, detail `ended without an activation`), with no
`run_started`. A terminal run is returned as it is. A run with neither
a cancel request nor a closure's payload is `agent.ErrNoCancelRequest`,
and so is a `waiting` run, whatever its request (none exists before
#71);
a live lease is `store.ErrNotClaimable`, and the lease's holder ends
the run itself at its next heartbeat. `Ended.Pending` reports a cancel
request the call recorded for a run it could not end yet. With
`EndOptions.Sink` its two entries are emitted as an activation's are;
without, nothing is. It is safe to repeat.

### Artifacts a person downloads (exists, ADR 0029)

An artifact is content-addressed and write-once (`store.Artifact`). An
agent publishes one by returning an `agent.Publication` in
`Transition.Publish` (a code state) or `Result.Publish` (a tool whose
contract is `atomic_local`), made by `agent.PublishBytes` for content in
memory or `Env.Publish` for content it opens, which streams: content
over `agent.PublishInlineBytes` (1 MiB) is uploaded ahead of the commit
when the store takes uploads (ADR 0028), so it is never needed whole in
memory. The runtime appends an `artifact_published` entry to the
execution record, with the artifact, in the step's commit:

```json
{"name": "statement-2026-q3.csv", "media_type": "text/csv",
 "digest": "<sha256 hex>", "size": 18234}
```

A name is a download's file name: valid UTF-8, 1 to 255 bytes, no `/`,
`\`, NUL or control character, not `.` or `..`, and unique within the
run; a media type is `type/subtype`, parameters allowed; a run publishes
at most 1024. A publication that breaks a rule fails the run
(`state_error` or `tool_error`). A run's artifacts are those entries,
and `RunStatus.artifacts` lists them in publication order. A telemetry
event for one carries `digest`, `size` (omitted when zero, as every
count in an event is: an empty publication) and `media_type`, with the
name in `detail`, which leaves only if the host's redactor keeps it. Fetch the content with `Reader.Artifact(instance, digest)`
(exists): every store answers only for a digest linked to that
instance, because each put links the digest to the instance that
committed it, even when the content was already stored. A digest not
linked to the instance answers `ErrNotFound`, exactly as one never
stored, so knowing a digest is never enough to read another instance's
content; `store.ArtifactOpener` (ADR 0028) streams it. The host decides
where downloads appear: Morris on its runs page and in chat, the app
host as links, and an optional copy in a local folder.

### Artifact links and existing file stores (exists, ADR 0024 item 9)

A file store written before artifact links existed holds artifacts no
instance is linked to. `filestore.Open` refuses it with
`filestore.ErrMigrationRequired` unless it is opened with
`filestore.WithLegacyArtifactLinks(agent.ArtifactReferences)`, which
links each stored artifact, once and atomically, to every instance
whose own records name it: the runtime's typed digest fields in its
entries and checkpoints, never an agent's own data. An artifact no
instance names fails the open with a `*filestore.UnclaimedArtifactsError`
listing the digests, with nothing written, until
`filestore.WithArtifactOwners` states its owners; stated owners only
add to the references, so the open needs
`filestore.WithLegacyArtifactLinks` with or without them. The standalone host
passes `agent.ArtifactReferences`, so a store the runtime wrote
migrates on first open. The memory store has nothing to migrate.

## 2. Run status

`agent.Status(ctx, reader, runID)` returns an `agent.RunStatus`. It is
derived from the run record, the cancel request, the ownership record,
the checkpoint and the execution record, and never stored. It is a
snapshot from several reads, not one transaction: a run that ends while
it is read may show its new phase with its progress from just before.
An unknown run is `store.ErrNotFound`.

```json
{
  "created_at": "2026-11-19T18:01:59Z",
  "updated_at": "2026-11-19T18:04:11Z",
  "last_activity": "2026-11-19T18:04:11Z",
  "cancel_requested": null,
  "state": {"name": "extract", "kind": "model"},
  "budgets": {
    "deadline": null,
    "tokens": {"used": 41200, "limit": 200000},
    "turns": {"used": 6, "limit": 40},
    "active_time": {"used": "2m10s", "limit": "15m0s"}
  },
  "run": "r-01",
  "instance": "i-01",
  "agent_type": "addepar-intake",
  "agent_version": "3",
  "phase": "running",
  "reason": {},
  "requests": [],
  "artifacts": [],
  "step": 7
}
```

Key order carries no meaning. The fields:

- `phase`, from the closed set below, and `reason`, RUN-3's reason
  (`code`, and `budget` for a budget failure) for a terminal phase, `{}`
  otherwise.
- `cancel_requested`: the run's cancel request (`run`, `cause`,
  `requested_at`), or null.
- `state`: the current state's name and kind while the run is not
  terminal; null before its start is committed and once it is terminal.
  The kind is the manifest's (`code`, `model` or `terminal`: an
  activation interrupted as it entered a terminal state leaves the run
  runnable there, for the next activation to end). Only a run
  checkpointed before kinds were recorded may have no `kind`.
- `step`: the step of the run's latest execution-record entry; 0 for a
  terminal run whose record has no `run_started` (ended by
  `agent.EndCancelled` before it started), whatever an interrupted
  activation's entries say.
- `budgets`: null before the run's start is committed. Each budget has
  `used` and, when one is set, `limit`; `active_time`'s are Go duration
  strings; `deadline` is a time or null. For a run that is not
  terminal, `used` includes the model attempts since its last
  checkpoint, charged as recovery charges them. A token budget admitted
  on an estimate (`agent.TokenBudget.Estimated`) has `"estimated": true`,
  and its `used` may pass its `limit` by one attempt's error. Cost budgets are not built and not shown.
- `last_activity`: when the run's latest execution-record entry was
  committed, by the store's clock (`store.Entry.At`), or the run
  record's latest change if that is later.
- `requests`: the run's open requests (section 4: `id`, `kind`,
  `title`, `handler`, and `reason` and `expires_at` when set, ADR
  0034), in record order: those no handler's run answers
  yet. A run that succeeded may still have open requests: that is the
  between-runs wait.
- `artifacts`: the run's published artifacts (`name`, `media_type`,
  `digest`, `size`), in publication order (section 1, ADR 0029); while
  the run is not terminal, from its checkpoint and the entries after
  it.

**Phase** is a closed set:

| Phase | Meaning |
|---|---|
| `queued` | `runnable`, and no live lease on the instance |
| `running` | `runnable`, and a live lease, judged by the store's clock (`store.Ownership.AsOf`, the store's reading when it returned the record), never the reader's |
| `waiting` | `waiting` for input (STM-8, planned, #71; not produced before then) |
| `stopping` | a cancel request, not yet terminal (whatever else holds) |
| `succeeded`, `failed`, `cancelled` | terminal, with RUN-3's reason |

`agent.InstanceStatus(ctx, reader, instance)` is for agents that run
continuously, such as data pipelines. It returns an
`agent.InstanceReport`:

```json
{
  "active": {"run": "r-07", "phase": "running", "...": "a RunStatus"},
  "last_succeeded": {"at": "2026-11-19T17:00:02Z", "run": "r-06", "reason": {"code": "changed"}},
  "last_failed": null,
  "queued": {"oldest": "2026-11-19T18:03:00Z", "count": 2},
  "instance": "i-01",
  "requests": [],
  "requests_truncated": false
}
```

`active` is the status of the instance's run that is not terminal, or
null. `last_succeeded` and `last_failed` are its newest succeeded and
failed runs (a cancelled run is neither), with `at` the run record's last
change, or null. `queued` counts the queued triggers and gives the
oldest's enqueue time. `requests` is the open requests of the
instance's newest page of runs (`Runs`, newest first, the store's
default page size), and `requests_truncated` is true when older runs
were not read; `agent.OpenRequests` walks them all (section 4).

A run's status is bounded by its run, and an instance's by one page of
runs (ADR 0030, item 16), never by the instance's history. The last
succeeded and failed runs come from the reader's
`Runs(ctx, instance, store.RunQuery)`, which pages an instance's runs by
creation time and then run ID:

| `RunQuery` field | Meaning |
|---|---|
| `After` | The last run ID of the previous page, empty for the first. It must be a run of the instance (`ErrNotFound` if unknown, `ErrInvalid` if another instance's); the page continues past it whether or not it matches `Status`. |
| `Status` | Keep only runs with one of these statuses; empty keeps all. An invalid one is `ErrInvalid`. |
| `Limit` | The page size: zero asks for the store's default, negative is `ErrInvalid`. A store may cap it (the reference stores: default 100, cap 1000). |
| `Newest` | Newest first; oldest first otherwise. |

It returns the page and whether more runs follow it. A host store
answers it from an index on (instance, creation time, run ID); the
Postgres store has that index, and filters by status as it pages.

A new phase or reason is a contract change and comes with an ADR.

## 3. Stores: Postgres and the wire form

### The Postgres store (exists, `store/pgstore`, ADRs 0027 and 0028)

`pgstore.New(ctx, db, opts...)` returns a `*Store` that is a
`store.Store` and a `store.Telemetry` over PostgreSQL 13 or later
(STORE-4, STORE-5). Its shape matches `maestro-llms`' `bucket/postgres`:

- **You open the database.** It takes a `*sql.DB` and imports no driver
  (pgx users: `stdlib.OpenDBFromPool`). `Close` does not close it. The
  database must be UTF8.
- `Migrations()` returns an embedded `fs.FS` of numbered files in
  golang-migrate's naming (`000001_init.up.sql` / `.down.sql`). **The
  store never runs DDL.** Apply the files with your own migration tool
  and credentials, before you deploy.
- `SchemaVersion` is the version the release needs. `New` and
  `CheckSchema(ctx, db)` return a `*SchemaError` against a missing or
  older schema. A newer schema is accepted.
- Migrations are expand-only. A release that raises `SchemaVersion`
  opens its notes with **"Database migration required"**.
- The schema, `maestro_agents`, holds only `store.Store`'s fixed records
  (with ADR 0024's additions, the cancel requests and the
  artifact-to-instance links), and the telemetry events
  `store.Telemetry` keeps (so the `store` telemetry sink works on it).
  Agents' data lands in those records: object values (JSON or raw
  bytes), checkpoint state, record entries and artifacts (manifests,
  configurations, transcripts), so adding an agent never changes the
  schema. The schema changes only with `store.Store` or
  `store.Telemetry`, or the blob backend's bookkeeping (below), each by
  an ADR.
- **Fencing** (HOST-6): every write to an instance's records locks the
  instance's ownership row first, so a stale owner's commit can never
  land after a newer claim. Any number of processes may share the
  database.
- Its clock is the database's, and its timestamps are microseconds.
  Leases survive a restart. Identifiers are at most
  `pgstore.MaxIdentifierBytes` (1024) bytes and hold no NUL; anything
  the reference stores hold, it holds.
- **Artifact content in your object store** (ADR 0028). Pass
  `pgstore.WithBlobs(blobs, prefix)` a `pgstore.Blobs` (put, get, delete,
  exists and list by prefix: maestro-cms's object-store shapes, so a
  few lines over the store you have; check it with
  `blobtest.Run`), and artifact content lives there, under keys the
  store chooses, never reused, under `prefix`, which nothing else may
  write under; the digest, size, media type and instance links stay in
  Postgres. Without it, content is kept in Postgres. Content streams in
  (`Store.Upload`, `store.Uploader`) and out (`Store.OpenArtifact`,
  `store.ArtifactOpener`), checked against its digest as it passes, so
  nothing needs a whole artifact in memory. Content is readable only
  through a committed link, and no committed link points at missing
  content. **Schedule `Store.Sweep(ctx, grace)`**: it removes uploads no
  commit linked, `grace` longer than any upload's way to its commit.
  Apply migration 000002 first (schema version 2).
- **Schema version 3** (ADR 0034): migration 000003 admits the cancel
  cause `expired`. Its down migration refuses while a cancel request
  has that cause or a request closure is unfinished; that guard
  protects the schema and is not permission to go back to older
  binaries once a host has used deadlines or closures.
- **A put_artifact can conflict** in a store with uploads: a link made
  without content needs the committing instance's own upload, even for
  a digest another instance stored, so naming a digest never reads
  another instance's artifact. The store and the wire client upload
  again and retry for content they hold. A caller that sends
  `store.Artifact.Uploaded` itself sees the conflict: the runtime does,
  for a publication `Env.Publish` uploaded, and ends the activation with
  a store failure, so the step re-runs and uploads again (ADR 0029).
- The schema keeps purging an instance's records possible later; the
  store has no delete today (ADR 0024, "Not decided here"). Objects are
  keyed by namespace, which instances may share, so they are outside a
  per-instance purge: retiring a namespace is the host's.

Its schema sits beside `maestro-llms`' bucket schema in the same
database. The standalone host does not offer it: it runs on the memory
and file stores.

### The store's wire form (exists, `store/storehttp`, ADR 0026)

`storehttp.NewHandler(s, opts)` serves any `store.Store` over HTTP, and
`storehttp.NewClient(baseURL, opts)` returns a `*Client` that is itself
a `store.Store` (and a `store.Telemetry`). Morris runs the handler in
its web service over the Postgres store, behind its internal API's
authentication, and its worker uses the client. `storetest` runs
against the client over the memory and file stores.

- **Routes** are under `/v1/`, one per `store.Store` method, plus
  `GET /v1/runs/{id}/status`, `GET /v1/instances/{id}/status` (also
  `Client.Status` and `Client.InstanceStatus`) and an unauthenticated
  `GET /v1/healthz` (`{"version", "schema_version", "store": "ok" |
  "unavailable", "artifact_upload": true}`, the last present only when
  the store accepts uploads (below); 503 when the store does not
  answer, or when a handler in front of another server cannot learn
  whether that server accepts uploads; a client trusts
  `artifact_upload` only beside `"ok"`). The full table is in the
  package documentation. IDs are path segments, every byte
  outside ALPHA, DIGIT, `-`, `_` and `~` percent-encoded (`.` too);
  object keys and the run query are query parameters. Bodies are the
  store's own JSON types.
- **Errors keep their class.** These arrive as themselves:
  - `ErrOwnership`
  - `ErrInvalid`
  - `*ConflictError`, with the current version (its `Detail` withheld)
  - `ErrNotClaimable`
  - `ErrInstanceBusy`
  - `ErrNotFound`: a read's answer, and from a write (`RequestCancel`
    for an unknown run) a definite one, since nothing was written

  `store.IsDefinite` reports all of these. A refusal is
  `storehttp.ErrForbidden`, which wraps `ErrInvalid`: definite, nothing
  applied. A server whose store failed is `storehttp.ErrUnavailable`,
  indeterminate. Anything else is indeterminate, a dropped connection
  included. Reread before retrying; the client never retries, with one
  exception: a commit's `put_artifact` conflict on content the client
  uploaded itself, which it uploads again and retries, three attempts
  in all (uploads, below). Every other error comes back unretried.
- **The store's error text never crosses the wire.** An error body is
  `{"class", "message", "request_id"}` with a fixed message; the
  handler logs the real error with the request ID through your logger.
- **Authentication is yours.** Wrap the handler with your own. Pass an
  `Authorizer` (required; `storehttp.AllowAll{}` to allow everything),
  which sees each call's `storehttp.Call`: operation, instance, run,
  namespaces, a fenced call's fence and a claim's owner. Morris uses it
  to confine a run's token to that run's instance and namespace.
  - A call that names only a run (`Run`, `Entries`, `CancelRequest`,
    `RequestCancel`, the run status route) is authorized on that run's
    instance: the handler reads the run record first. A refused call
    answers exactly as a missing run does (`ErrNotFound`). So does a
    `Runs` cursor naming a run the caller may not see.
  - `Claimable` names no instance (`Call.StoreWide`). It is the
    executor's store-wide scan: grant it only to an executing service
    (Morris's worker), never to a token scoped to a run or an instance.
    Telemetry for a run with no run record is store-wide too, and so is
    an empty `AppendEvents` batch.
  - A commit is authorized on its fence's instance with every namespace
    its operations touch.
  - Run IDs are unique per store, so `CreateRun` with an ID another
    instance holds answers `ErrInvalid`. If you scope tokens to
    instances, derive run IDs under the instance and check `Call.Run`.
  - `CreateRun` also carries the run's `Call.AgentType` and
    `Call.TriggerKind` (ADR 0034, item 8). Refuse `agent.ClosureType`
    in either to any credential that may not `RequestCancel` on the
    instance: a closure closes a request with a cause a sweep records.
  - Every other call names an instance or a namespace, artifact reads
    included (above).

- **Artifact content** travels raw, never inside JSON. A commit that
  stores artifacts is one `multipart/mixed` request: the JSON commit
  first, each `put_artifact` without content, then one part per
  artifact in operation order, each naming its digest. So the upload
  is the fenced commit. An artifact read answers the raw bytes, with
  the metadata in a header, which the client checks. Content over the
  host's maximum (64 MiB unless the host sets another) is refused with
  `ErrInvalid`, and so is a request body over its limit (128 MiB by
  default).
- **Uploads** (ADR 0028): when the store accepts them, healthz says
  `"artifact_upload": true` and `PUT
  /v1/instances/{instance}/artifacts/{digest}?owner=&epoch=` streams
  one artifact's content (`application/octet-stream`, exactly its
  `Content-Length`, at most `HandlerOptions.MaxUploadBytes`, 1 GiB by
  default, though a platform in front may cap a request lower: Cloud
  Run's is 32 MiB), authorized as `OpUploadArtifact` with its fence. The
  commit then carries that `put_artifact` with `"uploaded": true` and no
  part. The client does this for every artifact at or above
  `ClientOptions.UploadThreshold` (1 MiB by default); if the server's
  sweep removed an upload before the commit linked it, the commit
  answers a `put_artifact` conflict and the client uploads again and
  resends the commit, three attempts in all. Its
  `OpenArtifact` streams a read, which the handler streams from the
  store. An `Authorizer` switching on `Call.Op` sees the new
  `OpUploadArtifact`.

This carries the store only. Running an agent across a process boundary
is MODE-8, which is not built.

## 4. Requests and responses (exists, ADR 0030)

A run asks for something with a **request** and gets back a
**response**. The model is generic: an approval, a choice, a question or
a review all use it, whatever the agent. Hosts render requests from
data, the display blocks below. The decisions are
[ADR 0030](adr/0030-requests-responses-and-display-blocks.md).

### A request

```json
{
  "opened_at": "2026-11-19T18:04:11Z",
  "id": "r-01.7.0",
  "run": "r-01",
  "instance": "i-01",
  "kind": "review",
  "title": "Review the extracted records",
  "prompt": "Check each record against the statement and approve or correct it.",
  "handler": "addepar-review",
  "response_schema": { /* JSON Schema, the manifest subset (ADR 0011) */ },
  "body": [ /* display blocks, below */ ],
  "blocks_version": 1,
  "reason": "unmatched_account",
  "expires_at": "2026-11-20T18:04:11Z"
}
```

- **`id`** is `<run>.<step>.<n>`: unique in the store, stable across
  recovery, and the handler's run's trigger ID. The run is everything
  before its last two fields; `agent.FindRequest(ctx, reader, id)`
  reads a request by its ID, with `opened_at` the commit time of its
  `request_opened` entry.
- **`kind`** is one of:
  - `approval`: yes or no on a stated action;
  - `choice`: one or more of the stated options;
  - `input`: a value the requester asks the responder to supply;
  - `review`: a judgement on presented content, possibly with
    corrections.
- **`title`** is 1 to 200 bytes, **`prompt`** at most 4 KiB (newlines
  and tabs allowed), and the whole request at most 1 MiB encoded. A run
  opens at most 100.
- **`response_schema`** is the authority on what may be answered. No
  renderer may offer more than it accepts. A responder never rewrites
  the requested action unless the request asks for input.
- **`handler`** is the submitted agent type that runs on the response.
  The requesting type's manifest declares which kinds it opens and
  which handler each uses (`Type.Requests`, the manifest's `requests`);
  the runtime refuses any other, and a host checks that it can submit
  each handler (the standalone host refuses a configuration whose
  handler is not in `Program.Submitted`).
- **`reason`** (optional, ADR 0034) is one of the codes the type
  declares (`Type.RequestReasons`, the manifest's `request_reasons`,
  each `{"code", "description"}`); the runtime refuses any other, so it
  never carries content. A host that must not show the request (a
  notice to admins, say) shows the code's description from the
  manifest instead.
- **`expires_at`** (absent for none, ADR 0034) is the request's
  deadline, set by the runtime when it opens: the activation's clock
  plus the period the host's policy gives the request's kind
  (`ActivationInput.RequestExpiry{Default, Max}`, whose zero value sets
  none; a kind asks for a period with `RequestKind.Expiry`, the
  manifest's `expiry_seconds`, capped at `Max`). The runtime enforces
  nothing: the host expires a request whose deadline has passed.

Agent code opens a request in `Transition.Requests` (a code state) or
`Result.Requests` (an `atomic_local` tool), as it publishes an artifact
(section 1). A request the runtime refuses fails the run with
`state_error` or `tool_error`.

### A response

The handler's run is submitted with an `agent.Response` as its trigger
payload, which it reads with `agent.DecodeResponse(env)`:

```json
{
  "at": "2026-11-19T18:20:03Z",
  "by": "user:erik@example.com",
  "operator": "Erik",
  "value": { /* accepted by response_schema */ },
  "request": { /* the request, as above */ }
}
```

`by` is a principal, which may be a person or an agent (a coding
agent's architect answers its coder). **The host decides who may answer
a request** (Morris: only the run's principal), and `by` is the
principal the host authenticated, never a value a client supplies. The
handler's run takes that principal as its own; a host that passes a
responder's principal makes it durable with the run before its first
activation and restores it on every activation (ADR 0030, item 13). A
host that authenticates only a session (the standalone and app hosts)
uses its configured principal for `by` and the handler's run, and
carries the typed name in `operator`, as attribution only.

### Lifecycle

1. **Open.** A step appends a `request_opened` entry to the execution
   record, committed with the step. The run's status lists the request.
2. **Wait.**
   - *Between runs*: the run finishes, and its requests stay open.
   - *In the run* (STM-8, planned, #71): the run is `waiting`.
3. **Answer, once.** The host checks the value with
   `agent.CheckResponse(&req, value)` (the schema, and no key repeated
   in any object, which the handler's strict decode would refuse), then
   submits a run of `handler`
   on the request's instance, with the response as its payload and
   **the request's ID as its trigger ID**. `CreateRun` is conditional
   on (instance, trigger ID), so a second answer finds the first one's
   run and changes nothing. If the instance has an unfinished run, no
   run is made and the request stays open: the host retries, or asks
   the responder to try again. A request is closed once that run
   exists: `agent.RequestOpen` asks the reader's
   `RunByTrigger(instance, request ID)`.
4. **Continue.** The handler's run acts on the response. If it needs
   another answer, for instance on a correction to review again, it
   opens a new request.

The standalone host does all of step 3 with
`Host.Respond(ctx, standalone.Answer{Request, Value, Operator})`:
`ErrNoRequest` for an unknown ID; `ErrInvalid` (wrapping `agent.ErrInvalidResponse`) for a
value the schema refuses, and `ErrInvalid` for a request whose handler
the program does not submit (checked before an existing run is reported,
so also for one already answered, but after a closure: a closed request
whose handler is gone is `ErrRequestClosed`, ADR 0034 item 14) or whose
ID another type's run took; `ErrBusy` for an instance with an unfinished
run; `ErrRequestClosed` with the closure's report for a request closed
without an answer (below); and otherwise the handler run's report
(`activated` false when the request was already answered).

When the host's first look found the request open and the answer then
fails, whatever it met (the busy instance, the race to the run, a
handler no longer submitted), the host reads the request's trigger
again, and a closure it finds there is `ErrRequestClosed` too, not
`ErrBusy` or `ErrInvalid`. If that read fails, the answer's own error
stands. `Submission.TriggerID` gives any submission that identity.

**Finding open requests.** A run's status lists its own, and an
instance's status those of its newest page of runs (section 2). A host
that keeps an index of every open request builds and reconciles it from
the record, never from telemetry alone, which is best-effort:
`agent.RunRequests(ctx, reader, run)` returns every request a run
opened, and `agent.OpenRequests(ctx, reader, instance, query)` pages an
instance's runs exactly as `Runs` does and returns
`{"next", "requests", "more"}`, `next` the last run it scanned (the next
query's `After`, set even when the page had no open requests). A
`request_opened` telemetry event (`request`, `request_kind`, `handler`;
the title in `detail`, through the redactor) is a hint to refresh.
`agent.ScanRequests(ctx, reader, run, fn)` gives `RunRequests`' answer
one request at a time, for a host that keeps less than the whole.

Two optional store interfaces serve such a host (ADR 0032, item 19),
found by type assertion. The memory and file stores implement them;
Postgres and the wire form do not:

- `store.RunLister`: `RunsByPrefix(ctx, prefix, types, query)` pages the
  runs of every instance whose ID starts with `prefix`, ordered and
  paged as `Runs` is, and `RunIDs(ctx)` returns every run's ID;
- `store.RecordScanner`: `ScanEntries(ctx, run, after, fn)` gives
  `Entries`' answer one entry at a time. `agent.ScanRequests` and
  `agent.Status` use it when the store has it, and otherwise read the
  record whole.

**Deadlines and hosts with nobody to answer** (ADR 0034). There is no
headless declaration: a host with nobody to answer passes a deadline
policy, and its requests carry `expires_at`. Closing a request without
an answer (an expiry, or an admin's cancel) is a run for its ID made by
the host, ended without an activation (the run that asked has already
finished). A host passes `RequestExpiry` only once every store server
and worker runs this release, and once it has, it only rolls forward
(ADR 0034 item 13). The in-run pause is #71.

```go
ref := agent.RequestRef{Instance: req.Instance, ID: req.ID} // or req.Ref()
c, err := agent.ExpireRequest(ctx, st, ref, agent.EndOptions{Owner: "run-service"})
// or agent.CloseRequest(ctx, st, ref, store.CancelOperator, opts) for an admin's cancel
// err wrapping store.ErrInvalid: not an open request; nothing written.
// store.ErrInstanceBusy: another run is unfinished there; try again later.
// c.Closure false: a run already had the request's ID (c.Run), an
//   answer's or another type's; agent.RequestState tells them apart.
// c.Closure true: closed; c.Run is the closure, its reason expired or operator.
// c.Pending: closed, but the closure is not ended yet (c.Progress says why).
```

- `CloseRequest` checks first: a valid cause, and, unless a run already
  exists for the request's ID, that the asking run's status lists it
  open (through the store's own `Status` when it has one,
  `agent.StatusReader`, as `storehttp.Client` does). Then it makes the
  closure run (`agent.NewClosureRun`: agent type and trigger kind
  `agent.ClosureType`, `maestro-agents.request-closed`, trigger ID the
  request's, payload `agent.RequestClosure` `{"request", "cause",
  "at"}`), records its cancel request and calls `EndCancelled`. It does
  not look at the deadline: when to expire is the host's decision.
- No worker activates a closure: no type may be registered under the
  reserved prefix `maestro-agents.` (`agent.ReservedPrefix`), so a
  worker refuses it as a run of a type it lacks, writing nothing.
- **Sweep unfinished closures** at start-up and periodically:
  `agent.UnfinishedClosures(ctx, st, instance)` for each instance you
  close requests on, or, on your own store only,
  `agent.UnfinishedClosuresAll(ctx, st)`; pass each to `EndCancelled`.
- `agent.RequestState(ctx, st, &req)` says what became of a request:
  `open`, `answered` (its handler's run), `closed` (a closure, with its
  payload) or `taken` (another type's run under its ID). A run that
  names the reserved type without a closure's payload is `taken`.
- A record ended this way has no `run_started`: its status has the
  reason, no state and `step` 0, whatever an interrupted activation's
  entries say; every reader here accepts it.
- The hosts here refuse an answer to a closed request with
  `standalone.ErrRequestClosed` (`Host.Respond`, `Workspace.Accept`),
  and read it as closed (`Workspace.Request`: `closed_by`, the closure
  run, and `closed_reason`, its cause's reason once it has ended:
  `expired` for an expiry, `operator` for an admin's cancel, or any other
  cancellation cause `CloseRequest` was given, `superseded` or
  `unauthorized`;
  `answered_by` empty, `answerable` false). The app host's API answers
  409 with `"class": "request_closed"`, its request page says the
  request is closed, and a renderer's `Respond` returns
  `bundle.ErrRequestClosed`. Neither host sets a deadline (ADR 0034
  item 15).

### Display blocks, version 1

A body is a list of blocks from the public package `blocks`. Every host
renders every block. A host that meets a `blocks_version` it does not
know shows the title and prompt, and says the body needs a newer host.
Each block has a `type` and only that type's fields:

```json
{"type": "text", "text": "Three records failed check 4."}

{"type": "fields", "fields": [
  {"label": "Fund", "value": "Keelson Partners III"},
  {"label": "Period end", "value": "2026-09-30"}]}

{"type": "table", "id": "records",
 "columns": [{"id": "investor", "label": "Investor"},
             {"id": "ending", "label": "Ending balance", "align": "right"}],
 "rows": [{"id": "rec-03", "cells": {"investor": "RMS Trust", "ending": "1,204,550.00"},
           "citations": ["c1"]}],
 "answer_per_row": true}

{"type": "list", "items": ["Unmatched account 4410", "Unmatched account 4415"]}

{"type": "code", "language": "diff", "artifact": "<sha256 hex>"}

{"type": "citation", "id": "c1",
 "source": {"artifact": "<sha256 hex>", "page": 3,
            "boxes": [[72.0, 410.5, 188.2, 422.0]]}}
{"type": "citation", "id": "c2", "source": {"document": "sharepoint:item:01ABC"}}
{"type": "citation", "id": "c3", "label": "Report", "source": {"url": "https://example.com/report"}}
```

- IDs (table, column, row, citation) are 1 to 64 bytes of
  `[A-Za-z0-9._-]`; a table or citation ID is used once in a body, and a
  row cites only citations in the same body. `align` is `left`
  (default), `right` or `center`. A `code` block has exactly one of
  `text` or `artifact`; a citation's source exactly one of `artifact`,
  `document` or `url`. Limits: 256 blocks, 1000 rows and 50 columns a
  table.
- **A table with `answer_per_row` is answered row by row**: the response
  schema has `properties.<table id>`, an object schema whose
  `properties` are exactly the table's row IDs, each with its own
  constraint; it and the schema's top level must admit an object (a
  `type`, if given, including `object`, and no `enum` or `const`), and
  the table's `required`, if any, names only row IDs. That covers a pipeline's batch of unmatched accounts and a
  batch of records to review alike:

  ```json
  {"type": "object", "properties": {"records": {"type": "object",
    "properties": {"rec-03": {"enum": ["approve", "reject"]}}}}}
  ```

- An `artifact` (a citation's or a code block's) is a digest the run
  published (section 1), in the same step or before, so the host reads
  it with the run's instance and knows its name and media type.
- A citation's `document` is resolved by the host (Morris resolves
  SharePoint items, for example). Boxes are in PDF points, from the
  page's top-left corner. A `url` is absolute `http` or `https`.

## 5. What an agent module exports (exists, `bundle`, ADR 0032)

Each agent is a Go module of its own (in `morris-agents`). It exports a
`bundle.Bundle` ([ADR 0032](adr/0032-the-app-host-and-bundles.md),
items 1 to 3), from the package `bundle`, which imports only `agent`
and the standard library, so a module's agent packages link no host:

```go
bundle.Bundle{
    Name:     "intake",         // 1 to 32 bytes of [a-z0-9-], starting with a letter
    Version:  "v1.2.3",         // for display
    Agents:   []bundle.Agent{{Type: intake.Type(), Title: "Addepar Intake", Config: defaults}},
    Handlers: []agent.Definition{intake.ReviewHandler()}, // submitted types acting on responses
}
```

- An agent's **type** is an `agent.Definition`; the host registers it
  (`bundle.Register`), so registration stays explicit (MAN-3).
- Its **title** (optional) names the agent's folder and pages when the
  configuration gives none; it must be a folder name
  (`bundle.ValidFolderName`).
- Its **default configuration** (optional) is used when the
  configuration gives none; the host checks it against the type's
  schema.
- `Bundle.Check` refuses a malformed name, an empty version, no agents,
  a nil type (a nil pointer in the interface included), a type listed
  twice (as agents, handlers or both), a configuration that is not JSON
  and a bad title; `bundle.Register` also refuses a bundle name or type name
  two bundles share.
- Its **renderer** (optional), `Renderer func(bundle.RendererEnv)
  http.Handler`, draws the module's own pages, which the app host serves
  under `/agents/<bundle name>/` behind its sign-in and request checks.
  Every request can be answered on the generic pages without one. The
  environment has a `store.Reader`, the bundle's configured agents, the
  mount's path, the session's operator name and CSRF token, and
  `Respond(r, bundle.Answer{Request, Operator, Value})`, never a
  directory or a credential. What a renderer must know:
  - `Respond` works only while the renderer handles `r`, and only for a
    method other than GET and HEAD, whose requests carry the CSRF token
    (a urlencoded form's field `csrf`, or the `X-CSRF-Token` header) in a
    body of at most 4 MiB. Its errors are the `bundle.Err...` values,
    `bundle.ErrRequestClosed` for a request closed without an answer.
  - A request keeps its whole path, has no `Cookie` or `Authorization`
    header, and never has an empty or dot segment or an escaped
    separator in its path.
  - The host's security headers stand whatever the renderer sets, so its
    scripts and styles are files of its own, under its mount, never
    inline.
  - It must return when its request's context ends, or it holds up the
    host's stop. A panic is a 500, or a connection cut short once the
    response has begun.

Everything a host reads is a public package of the module, and nothing
a consumer needs is under `internal/`. `cmd/<agent>` is a thin `main`
over the standalone host. A host that wants the agent's data for a
richer view reads it through the module's public packages over
`store.Reader`. Answers still go through requests.

## 6. The app process (exists, `apphost`, ADR 0032)

The macOS app (or any launcher) starts one host executable, which has
agent bundles linked in. Its `main` is
`apphost.Main(standalone.AppProgram{Name, Version, Bundles})`:

| Aspect | Contract |
|---|---|
| Arguments | `-workspace DIR -addr HOST:PORT`. `-workspace` is required; `-addr` is `127.0.0.1:0` by default. Port `0` picks a free port. The host is `127.0.0.1`, `[::1]` or `localhost` (the first of the two that binds). |
| Session token | `MAESTRO_AGENTS_SESSION_TOKEN`, at least 16 characters of printable ASCII without spaces (any other value, an empty one included, fails the start), or 32 random bytes if unset. The process removes the variable once read, so nothing it starts inherits it. Valid for the life of the process. A host that drew its own token writes the sign-in link to stderr once, after the ready line. |
| Ready | Exactly one JSON line on stdout once the listener is bound and, in a configured workspace, the store is open. On first run (no configuration yet) it is written anyway, and the `url` serves setup: `{"event":"ready","url":"http://127.0.0.1:PORT/","version":"…"}`. The `url` carries the IP actually bound (`127.0.0.1` or `[::1]`, never a name, even for `-addr localhost`), with the assigned port. Nothing else goes to stdout. |
| Failure to start | A failed bind, or a configured workspace whose store will not open: exit 2, with the reason on stderr and no ready line. A host that stops on its own later exits 1; one told to stop, 0. |
| Logs | stderr. |
| Health | `GET /healthz`, no session needed: `{"version", "store": "ok" \| "unavailable" \| "unconfigured"}` (`unconfigured` until first-run setup completes; `unavailable` once the store has not answered for 10 seconds). It never waits on the store. |
| Browser sign-in | Open `<url>auth/session?token=<token>`: a launcher that set the token builds it from the ready line's `url`, percent-encoding the token as a query value, and a host that drew its own writes it to stderr. It sets a per-port session cookie and redirects to `/`. The link stays valid, so it can reopen the UI. |
| Control calls | `/api/...` with `Authorization: Bearer <token>`: the routes below. |
| Stop | SIGTERM (or SIGINT). The host stops at the next step boundary; requests in progress get 3 seconds, then their connections are closed. An output still being copied is finished at the next start. Wait at least 5 seconds before SIGKILL. |
| First run | Setup in the browser: model provider, model, key and agents. The key is kept in the user's configuration folder, never in the workspace. |

The host runs every linked agent type over one store. Each type has its
own namespace, trigger, inbox and configuration under the workspace. It
serves setup, the agents and their folders, what waits for a person, each
agent's runs with their files, a way to stop an unfinished run from its
page (after a page that asks first, since a stop cannot be undone), a page
for each request with a form drawn from its response schema, and each
bundle's renderer.

**The `/api/` routes.** Errors are `{"error"}`, with a `class` where the
status alone cannot tell a refusal apart (`request_closed`); every route but health is
503 before setup. A run or request of no configured agent is 404, as an
unknown one is.

| Route | Answer |
|---|---|
| `GET /api/agents` | `{"agents": [{"name", "display_name", "agent_type", "bundle", "namespace", "inbox", "outputs", "pages"}]}`, `pages` the path of the bundle's renderer, absent without one. |
| `GET /api/runs?agent=NAME` | `{"runs", "more", "next"}`, newest first, each run as the next route gives it. Optional `status` (`runnable`, `succeeded`, `failed`, `cancelled`), `limit` (25 by default, at most 100) and `after` (the last page's `next`). |
| `GET /api/runs/{run}` | The run's status (section 2), with `agent` and `input`, its file's name. A host that knows the run's ID, from an answer or as `<agent>.sha256-<hex>` of a file, needs no list. |
| `POST /api/runs/{run}/stop` | Asks the run to stop, for the operator (section 1's cancel request); no body is read. 202 `{"run", "ended": false}` once the request is recorded, which is not yet a run stopped: it usually ends `cancelled` within moments, but one already committing its end keeps that outcome, so follow its status. 200 with `ended` true: it had already ended, stopped or not. Asking again is safe. 503: the app is closing, or cannot say whether it was recorded. |
| `GET /api/runs/{run}/artifacts/{digest}` | A file the run published, as a download: `application/octet-stream` whatever type the agent gave it. Optional `name`, which of the names the run published that content under (the first by default); one it did not is not found, and any other query is 400. A connection that ends before `Content-Length` bytes means the file could not be read whole. A `HEAD` answers from the run's record, without reading the content, so only a `GET` says it can be read. |
| `GET /api/requests` | `{"requests", "next", "total", "more", "complete"}`, the open requests of every agent, oldest first, without their bodies. Optional `limit` (50, at most 100) and `after` (the last page's `next`). Each is checked before it is returned, and one closed or answered meanwhile is skipped, so a page may be short, or empty, with `more` true: page by `next`, never by the last request returned. `total` is an estimate, which may count requests closed since. `complete` is false while the host is still reading the runs there were when it started, or cannot read one. |
| `GET /api/requests/{request}` | The request (section 4), with `agent`, `answered_by` (the run that acts on its answer, empty while it is open or once closed), `closed_by` and `closed_reason` (the closure run and, once it has ended, its cause's reason: `expired`, `operator`, `superseded` or `unauthorized`, for a request closed without an answer; absent otherwise) and `answerable` (false when the program no longer has its handler, a run of another type took the request's ID, or it is closed). |
| `POST /api/requests/{request}/response` | Takes `{"value", "operator"}` as `application/json`, `operator` optional with a bearer token. 202 `{"run", "created"}` once the answer is recorded: `run` will act on it, and `created` is false if the request was answered before. 409: the agent is still at work on the item, so try again; or, with `"class": "request_closed"`, the request was closed without an answer, so do not. 413: the value is over 1 MiB. 422: the schema refuses it, or the request cannot be answered here: the program no longer has its handler (so also for a request answered before) or a run of another type took its ID, as `answerable` false says. 503: the app is closing, or cannot say whether the answer was recorded, so read the request again first. |

An answer is recorded, not yet acted on, when the response arrives:
follow its `run`. Nothing is lost if the host stops then.

**What the server defends against.** Pages of other sites in the same
browser, and other processes that can reach loopback: every request must
name the server's own address in `Host`, and nothing but `/healthz`, the
static files and the sign-in is answered without the token or a session;
a session's unsafe requests also need a matching `Origin`, if one is
sent, and its CSRF token. One limit is accepted (ADR 0032): browsers
share cookies between the ports of a host, so another user of the same
computer whose server the person is led to visit could receive the
session cookie. The app host is for a person's own computer.

### The workspace (exists, `standalone.OpenWorkspace`, ADR 0032)

The host the process runs can also be opened in process:
`standalone.OpenWorkspace(ctx, standalone.AppProgram{Bundles: ...}, dir,
stderr)` returns a `*standalone.Workspace` (`Run`, `Submit`, `Respond`,
`Accept`, `Stop`, `Agents`, `Runs`, `Status`, `Request`, `OpenRequests`,
`Store`, `Close`), and `ErrNotConfigured` when the workspace has no configuration
yet. `Respond` runs the handler to its end; `Accept` records the answer
and returns, and `Run` acts on it. `Stop` asks a run to stop. `SetupWorkspace` makes one and returns the
workspace open (`AppProgram.Setup` lists what it can offer): the key goes
to `<user config dir>/maestro-agents/workspace-….json`, owner-only, and
the configuration is published only once the workspace has opened, never
replacing one (`ErrConfigured`). `OpenWorkspaceConfig` opens from a
configuration already parsed (`ParseWorkspaceConfig`).

- **Configuration:** `<workspace>/.maestro-agents/config.json`, decoded
  strictly. Shared settings are ADR 0017's (`model`, `principal`,
  `credentials`, `telemetry`, `log`, `concurrency`, `max_input_bytes`):
  one model route and key for every agent, `concurrency` capping every
  agent's activations together. There is no `store` setting (the store
  is the file store at `.maestro-agents/store`), telemetry is `none` or
  `store`, and `credentials.file` is an absolute path outside the
  workspace. Then `agents`, keyed by a name of 1 to 32 bytes of
  `[a-z0-9-]`: `agent_type` (a type a bundle lists in `Agents`),
  `display_name` (default: the bundle's title, else the name),
  `namespace` (default: the name; unique, not starting
  `maestro-agents.`), `trigger` (`{"kind": "folder"}` with optional
  `pattern` and `poll_interval`), `config` (default: the bundle's) and
  `budgets`. `environment` is reserved for execution environments
  (#56) and refused.
- **Layout:** `<workspace>/<display name>/Inbox` and `/Outputs`, created
  owner-only. Symbolic links and wrong file types are refused wherever
  the host looks, and its file I/O never leaves the workspace; these
  are sanity checks for one OS user's own folder, not guarantees
  against that user. The app host does not run on Windows.
- **Identities:** a file in an agent's inbox makes the instance and run
  `<agent>.sha256-<hex>`, trigger ID `sha256:<hex>`. Its payload is the
  input reference alone (`{"input": {...}}`, source `folder`, key the
  base name), with none of `FileTrigger`'s fields: an agent must read
  its input with `Env.OpenInput` to run on the app host. A handler run
  is on the requesting run's instance, so under its agent. A run whose
  instance names no configured agent, or whose type is neither the
  agent's nor a handler, is left alone.
- **Bindings:** each agent's name, namespace, type and display name are
  bound for the store's life: renaming, retyping or moving an agent is
  a new agent. A store another host wrote is refused, and an agent new
  to the store must have an empty inbox.
- **Outputs:** when a run of an agent's instance ends, each artifact it
  published is copied into the agent's `Outputs`, streamed from the
  store, never replacing a file: a taken name becomes
  `<stem> (<12 hex of the digest>)<ext>`. A copied run is never copied
  again, so a file the operator moves or deletes stays gone; the store
  keeps the durable copy.

## 7. MCP tools

Issue [#23](https://github.com/SnapdragonPartners/maestro-agents/issues/23)
(TOOL-6), [ADR 0025](adr/0025-mcp-served-tools.md). The runtime's seam
and the MCP adapter (`mcptools`, a nested module of its own) exist.

- **Granting.** An agent type grants a served tool in a model state's
  `Tools` with `agent.ServedTool[D](source, name, effect, contract)`,
  beside its own tools. The type, not the server, classifies the
  effect and contract. A served tool cannot be a wrap-up exit or
  declare `atomic_local`. The manifest lists it with its `source` and no
  schema.
- **Sources.** The host passes `ActivationInput.ToolSources`, an
  `agent.ToolSource` per source name, built for the run's principal.
  The host owns the transport, the token and its renewal, reconnecting
  and closing; the runtime never closes a source.
- **Start.** The start lists each source and requires every granted
  served tool: a missing source, a failed listing or a missing tool
  fails the run with `config_error` (`Registry.CheckToolSources` runs
  the same check without a run). The granted tools' definitions are
  recorded with the run's start (`RunStarted.Served`), and the model is
  offered those for the whole run. A later activation whose sources
  lack a tool or offer a different definition fails the run with
  `tool_error`.
- **Calls.** A served call takes the in-process path: policy,
  permission, attempt and result records, wrap-up, telemetry. The
  source receives an `agent.ServedCall`: the call, its run context (the
  server re-checks the principal), the activation's fence (instance,
  owner, epoch: a host that keeps the store refuses a call whose epoch
  is not the instance's current one), its action identity and, for a
  write, its idempotency key.
- **Action identity and idempotency key.** A call's action identity is
  (scope, step, call): the run's scope (`{"kind":"run","id":<run ID>}`);
  the step, 1-based and per run, increasing across activations and
  claims (it is checkpointed); and the call, the 0-based index of the
  call in the recorded model turn. It is unique within the run and the
  same on every issue of the call, whichever claim issues it. A write's
  idempotency key is `ActionID.IdempotencyKey()`: the lowercase hex
  SHA-256 of five fields in order, each written as its length (8 bytes,
  big-endian) followed by its bytes: the domain tag
  `maestro-agents/action/v1`, the scope kind, the scope ID (the run
  ID), the step and the call. The step's and the call's bytes are their
  values as 8 bytes, big-endian, so each is written as the length 8 and
  then those 8 bytes, like every other field. The tool's
  name and arguments are not in it: the action identity names exactly
  one recorded call, whose tool and arguments are fixed before it is
  first sent. The fence is not in it either: a later claim's reissue
  has the same key and a newer epoch; the fence check is on the epoch
  alone, deduplication on the key (ADR 0025, item 5).
- **No wire result for approval.** A write that waits on a person's
  approval is decided before the call is sent (the policy's `pending`
  decision, TOOL-4 and STM-8, not yet built): an approval is a host or
  UI action, never a tool the model calls, so no call goes out until it
  is decided and the wire has no "awaiting approval" result. This is
  deliberate.
- **Failures.** A result with `IsError` is model-visible. A source's
  error is classified by what it wraps and recorded as
  `ResultEntry.Failure` (and the result event's `error_kind`):
  `unreachable` (`agent.ErrSourceUnreachable`: never sent),
  `source_error` (`agent.ErrSourceError`: the server answered with an
  error) or `unknown`. A read's failure, and an unreachable write, are
  model-visible errors the model may retry within its budgets; a write
  the server failed fails the run with `tool_error`, and one sent and
  not answered is an unknown outcome (TOOL-12) and fails it too.
- **Tests.** `agent/agenttest.Source` stands in for a server: scripted
  tools, failure injection and a log of the calls it received.
- **The MCP adapter.** `github.com/SnapdragonPartners/maestro-agents/mcptools`
  is a nested module (tags `mcptools/vX.Y.Z`), so only a host that
  imports it takes on the MCP SDK. `mcptools.New(dial, opts)` is an
  `agent.ToolSource` over one MCP server reached through
  `maestro-llms/mcp`'s `mcpclient`: `dial` returns a fresh
  `mcpclient.Transport` (Streamable HTTP with the host's `http.Client`,
  which carries and renews the token, or a local command), called on
  first use and after a failure. `opts.Filter` keeps only the named
  tools (a listing fails if any kept tool cannot be offered to a
  model). The host closes the source (`Source.Close`).
- **What a server receives.** Each `tools/call` carries in its `_meta`
  the host's claims about the call, JSON values under these keys
  (`mcptools.Meta*`), every one on every call, reads included, except
  the idempotency key:

  | Key | Value |
  |---|---|
  | `maestro-agents/v` | the key set's version, the integer `1` |
  | `maestro-agents/agent_instance` | the agent instance, a string; unchanged when the run resumes on another worker |
  | `maestro-agents/agent_type` | the agent type, a string |
  | `maestro-agents/principal` | the run's principal, a string; empty is a run under the host's own authority, by the host's choice, never a dropped field |
  | `maestro-agents/owner` | the owner of the activation's claim, a string |
  | `maestro-agents/epoch` | the claim's owner epoch, a JSON integer: unsigned 64-bit, 1 or more, one per claim of the instance, never decreasing (a decoder into `float64`, as the go-sdk's `map[string]any` is, is exact below 2^53, which an epoch never reaches in practice) |
  | `maestro-agents/action` | the action identity, `{"scope":{"kind":"run","id":<run ID>},"step":N,"call":N}` (above); the run is its scope |
  | `maestro-agents/idempotency_key` | a write's idempotency key (above); only for a write |

  A call missing its run context or fence is never sent. The server
  re-checks the principal against the request's token, and a server
  that keeps the store refuses a call whose epoch is not the
  instance's current one; the check is on the epoch alone, so a newer
  claim's reissue (a new owner and epoch, the same key) is accepted and
  deduplicated by its key. A change a server must know of increments
  `maestro-agents/v`. A server built on `maestro-llms`' `mcpserver`
  reads the keys with `mcpserver.MetaFromContext` (`mcp/v0.3.0`), which
  gives numbers as `float64`. The keys are unverified input: the
  token authorizes, and the claims only narrow what it may do. The adapter
  maps `mcpclient`'s classes one to one: not sent is `unreachable`, the
  server's error (a JSON-RPC error or a malformed result) is
  `source_error`, an unknown outcome is `unknown`; a call to a tool the
  server no longer lists is `source_error`. After a failure other than
  the server's answer, the next use opens a new session; calls still in
  flight on the old one finish first.