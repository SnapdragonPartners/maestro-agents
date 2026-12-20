# maestro-agents Repository Guide

This file guides Claude Code and other coding agents (Codex reads it as
`AGENTS.md`, a symlink to this file) working in this repository.

## Project

`maestro-agents` is a Go foundation library for building agents. The agents
built on it are both **standalone executables** and **manageable by
orchestrators**, including Maestro and Morris's planned orchestration layer.

- Module path: `github.com/SnapdragonPartners/maestro-agents`
- Go 1.26 (toolchain pinned in `go.mod`)
- LLM access goes through `maestro-llms`; `maestro-cms` may be used for
  content and retrieval
- Agents built on it live in their own modules, in
  `SnapdragonPartners/morris-agents`; an executable kept here (such as an
  example agent) would live under `cmd/<agent>/`

Current state: **MVP built; the agents split out**: each agent lives in
`SnapdragonPartners/morris-agents` as its own Go module, the intake
agent (`addepar`) first, and this repository keeps the shared library
(ADR 0023: `strictjson` and `regularfile` public for them). The store
interface, the memory and file stores and the conformance suite exist
(`store/`), and so do agent types, the run controller for code and model
states, budgets, forced wrap-up with the visible clock, manifests,
namespace confinement, skills and prompt templates, the model client
with attempt-level budget admission, and the host seams for telemetry,
logging and credentials (`agent/`), the standalone host (`standalone/`,
ADR 0017) with its in-process API, submitted runs and folder watch
(ADRs 0020 to 0022), the scoring harness (`scoring/`, ADR 0020), and
MCP-served tools (`agent.ToolSource`, ADR 0025, with the MCP adapter
`mcptools`, a nested module over `maestro-llms/mcp`), and the derived
run and instance status (`agent.Status`, ADR 0024 item 7), and
instance-linked artifact reads (`Reader.Artifact(instance, digest)`,
ADR 0024 item 9, with the file store's one-time link migration), and
the store's wire form (`store/storehttp`, ADR 0026: an HTTP handler
serving any store and a client that is one), and the Postgres store
(`store/pgstore`, ADR 0027), with its optional blob backend for
artifact content and the wire form's streamed uploads (ADR 0028),
and run-linked published artifacts (`Transition.Publish`,
`Result.Publish`, ADR 0029), and generic requests and responses with
display blocks (`Transition.Requests`, `Result.Requests`, the `blocks`
package, `Host.Respond`, ADR 0030), and input sources (`agent.Input`,
`ActivationInput.Inputs`, `Env.OpenInput`, `StageInput`, ADR 0031),
and bundles and the multi-agent app host in process (`bundle`,
`standalone.OpenWorkspace`, ADR 0032, #32 PR A), and its process
(`apphost.Main`, `standalone.SetupWorkspace`, #32 PR B1), and its
pages, `/api/` routes and bundle renderers (#32 PR B2), and stopping a
run from its page (ADR 0032 item 23), and model errors kept out of
records as text (ADR 0033, #65), and request reasons and deadlines
with the `expired` cause (ADR 0034 PR 1, #34), and closing requests
and ending runs without an activation in `agent` (ADR 0034 items 8 to
12, #63, PR 2a), and the standalone and app hosts' handling of a
closed request (ADR 0034 item 14, PR 2b). After them, the external contract's remaining gaps are
schedule triggers (#33), the in-run pause (#71) and
holding a tool call for approval (TOOL-4, the policy's `pending`
verdict). Pluggable execution environments are #56, and a small example
agent to exercise the standalone host end to end is #39. The
requirements are in [docs/requirements.md](docs/requirements.md), and
what the MVP built of them in [docs/MVP.md](docs/MVP.md). The run model,
execution record and storage design are ADRs 0003 to 0006, the
runtime's API ADRs 0007 to 0014 and 0016, the standalone host ADR 0017
(with the host items of ADRs 0020 to 0022), the scoring harness ADR
0020, the public helpers for agents in other modules ADR 0023, and the
external contract every consumer (Morris's worker, the macOS app, an
agent's CLI) wires against ADR 0024, with its reference in
[docs/contract.md](docs/contract.md), MCP-served tools ADR 0025,
the store's wire form ADR 0026, the Postgres store ADR 0027,
its blob backend and streamed uploads ADR 0028, published
artifacts ADR 0029, requests, responses and display blocks ADR
0030, input sources ADR 0031, and the app host and bundles ADR 0032;
the intake agent's design (ADRs
0015, 0018, 0019 and the agent's parts of 0020 to 0022) moved with it to
morris-agents. Further design arrives with the code, each piece with its
ADR.

Load-bearing decisions so far:

- An agent instance executes serially, with one execution owner; parallelism
  comes from separate instances, and later from subagents
  ([ADR 0002](docs/adr/0002-serial-execution-within-an-agent-instance.md))
- A run has no stored `running` status: executing and ready are derived
  from the run's status and the instance's ownership lease; an activation
  returns an outcome only when its commit is confirmed, and otherwise an
  error, after which the host rereads the run record before retrying
  ([ADR 0003](docs/adr/0003-run-model-identities-and-activation-results.md))
- The execution record is a per-run write-ahead log; a checkpoint is its
  snapshot at each step boundary, and recovery replays at most one step
  ([ADR 0004](docs/adr/0004-execution-record-and-recovery.md))
- Every durable write an activation makes goes through one fenced, atomic
  commit; atomic-local-transaction tools return operations rather than
  writing; the library does not encrypt at rest
  ([ADR 0005](docs/adr/0005-storage-one-fenced-commit.md))
- The store interface is `store.Store` (committer, control plane, reader);
  the memory and file stores run on one engine (`internal/storecore`), and a
  host store proves itself with `store/storetest`
  ([ADR 0006](docs/adr/0006-store-interface.md))
- An agent type is `agent.Type[D]`, a state machine over its own data
  type; `Controller.Activate` runs a claimed run, and a code state's only
  durable output is its transition with object operations, committed with
  the checkpoint; a code state's defect fails the run with `state_error`
  ([ADR 0007](docs/adr/0007-agent-types-and-the-run-controller.md))
- A model state is `State.Model`: a prompt and tools over `toolloop.Run`
  with the host's client from `ActivationInput.Client`; each attempt, turn
  and call (permission, attempt, result) is recorded write-ahead, a tool's
  result can transition, recovery resolves a recorded turn's calls without
  asking the model again, and TEST-5 runs in `storetest`
  ([ADR 0008](docs/adr/0008-model-states.md))
- Budgets are `ActivationInput.Budgets`, recorded with the run's start
  and fixed for the run; the recording client admits each turn (a logical
  call, counted even if it fails or is interrupted) and its tokens,
  recording the reservation in `model_attempt`; the clocks cancel the
  activation's context; consumption is checkpointed and rebuilt from the
  tail ([ADR 0009](docs/adr/0009-budgets.md))
- The model client is `*agent.ModelClient`, built only by
  `agent.NewModelClient` over a `maestro-llms` client, so any other client
  fails to compile; its chain's order is fixed (host `Outer` layers,
  validation, retry, timeout, circuit, the runtime's layer driving the
  host's rate limiter, metrics); that layer admits and records
  every provider attempt, retries included (numbered; a retry counts no
  turn and charges the failed attempt its reservation); a hard token
  budget is admitted on `maestro-llms`' known-safe bound, and a request
  with none fails with `budget_unenforceable`; a refused attempt's
  host reservation is rolled back; an outer layer that
  changes the request fails the run with `model_error`
  ([ADR 0014](docs/adr/0014-model-client-and-attempt-admission.md))
- Every model state declares `WrapUp.Tools`, its exits: when a time
  budget's remaining is within the state's reserve, or the turns left
  within its wrap-up turns, the next turns offer only those tools (tool
  choice auto: some providers reject a forced one), with `Call.WrapUp`
  set, and a model call in flight at that point is cut off; the bound
  spent fails the run with `wrap_up_failed`; each tool result that does
  not transition ends with the budget status, recorded as sent (refusals
  and denials carry none)
  ([ADR 0010](docs/adr/0010-wrap-up-and-the-visible-clock.md))
- An agent type is its manifest: it declares its trigger kinds, its
  configuration's JSON Schema (a subset, validated by
  `internal/jsonschema`; other keywords are refused at registration) and
  default budgets; `Registry.Manifest` returns it with each tool's content
  identity (definition, effect, contract and `Tool.Version`, defaulting to
  the type's), which the permission records and recovery enforces; a run refused for its trigger kind, configuration or
  budgets, or a `pending` verdict, fails with `config_error`; `run_started`
  records the manifest's digest and the trigger kind
  (`store.Run.TriggerKind`)
  ([ADR 0011](docs/adr/0011-manifests.md))
- A run has exactly one object-store namespace, `ActivationInput.Namespace`,
  required, recorded in `run_started` and the checkpoint and fixed for the
  run; agent code never names one: `Env.Object`/`ListObjects` read it and
  `Env.PutJSON`/`PutBytes`/`Delete` build operations in it, and an
  operation outside it fails the run (`state_error` from a code state,
  `tool_error` from a tool); a missing namespace, or one the store refuses,
  fails the start with `config_error`
  ([ADR 0012](docs/adr/0012-namespace-confinement.md))
- Skills are `Type.Skills`, an `fs.FS` of `<name>/SKILL.md` (strict
  `name`/`description` header) plus reference files, and templates
  `Type.Templates`, an `fs.FS` of `text/template` files; both are read,
  checked and hashed at registration and listed in the manifest with
  their identities; a model state's `Skills` grant offers the built-in
  `read_skill` tool, whose description indexes them (not the system
  prompt) and whose identity follows their content; `Env.Render`
  renders a template
  ([ADR 0013](docs/adr/0013-skills-and-prompt-templates.md))
- Telemetry events (`agent.Event`, HOST-1) each project one committed
  execution-record entry, keyed by (run, entry sequence), emitted to the
  host's `Sink` after the commit; they carry IDs, names, counts and codes,
  never content, and free text (`Detail`) leaves only through the host's
  `Redactor`; a sink's failure is a logged warning, never a failed run;
  `store.Telemetry` is an optional store interface the reference stores
  (memory, file and Postgres) implement (`agent.StoreSink`); the runtime, agent types (`Env.Logger`)
  and tools log through one injected `*slog.Logger`; a tool asks for a
  credential with `Call.Credential`, from the host's `CredentialProvider`
  keyed by the run context (`RunContext`, with the principal fixed at the
  run's start), as a `Secret` that never renders its value
  ([ADR 0016](docs/adr/0016-telemetry-logging-and-credentials.md))
- The standalone host is the package `standalone`: an agent's `main`
  passes `standalone.Main` a `Program` (registry, and optional extra model
  providers, policy and redactor); the configuration names the model
  provider, any `maestro-llms` provider ID, built with `providers.New`
  (never inferred from the model name); `run` and `config validate` read one
  strictly decoded JSON configuration (exact keys, no repeats), validated
  in full before anything runs; one instance and one run per input file,
  both `sha256-<hex>` of its bytes, so a file is processed once per store,
  and its payload carries the input's reference in `input`, read with
  `Env.OpenInput`, which refuses changed bytes, beside the deprecated
  `FileTrigger` fields (ADR 0031, item 8); every trigger becomes a
  runnable run at once (enqueue, create, remove), and the scheduler claims
  `Claimable` runs up to `concurrency`; folder watch polls, skips dotfiles
  and symlinks, waits for a stable size and mtime and leaves files in
  place; credentials from env or an owner-only secrets file, served only
  to runs of the configured principal; telemetry `none`, `store` or
  `jsonl`, `required` failing the start; SIGINT/SIGTERM shut down at the
  next step boundary; exit 0 complete, 1 incomplete, 2 usage
  ([ADR 0017](docs/adr/0017-the-standalone-host.md))
- The scoring harness (TEST-4) is the package `scoring`: `scoring.Run`
  runs inputs one at a time through the standalone host opened in process
  (`standalone.Open`, `Host.RunInput`, `Host.Store`; `standalone.Report`
  is the one-shot output) and asks the type's `Comparator` for a verdict
  per item: match, mismatch, missed, hallucination or exception (an input
  the key lacks is uncovered); a mismatch or hallucination, an error or
  an input not run fails it; an input already in the store reports its
  recorded run, so a model or prompt change is scored on a fresh store;
  an agent's own comparator lives with the agent (an LLM judge is the
  planned second comparator)
  ([ADR 0020](docs/adr/0020-the-scoring-harness.md), items 1 to 3, 5 and 6)
- Submitted runs (ADR 0021, items 1 to 4 and 14): a program lists
  submitted agent types (`Program.Submitted`, trigger kind
  `standalone.SubmittedKind`), which `Host.Submit` runs in process on a
  caller's instance (run ID `<instance>.<hex>`), serialized per instance
  with the scheduler, after finishing any runnable run there (else
  `ErrBusy`); one store serves one configuration, its submitted types
  included; `standalone.Open` opens any configuration (`ErrNotOneShot`
  for `RunInput` on a watch), and `Host.Watch` runs the folder watch in
  process beside `Submit` on the same per-instance locks (ADR 0022,
  item 1)
- The capital-statement intake agent (`addepar`: verifier and exporter,
  agent type, extraction from the PDF, comparator, review, export and
  the review UI) moved to
  [morris-agents](https://github.com/SnapdragonPartners/morris-agents)
  as its own module, with its design there as addepar ADRs 0001 to 0006;
  ADRs 0015, 0018 and 0019 here, and the agent's parts of ADRs 0020 to
  0022, are history, each status line naming its new ADR; ADR 0022's
  credential, session, operator-name and request-check items (5 to 8)
  stay in force here as the design of the multi-agent host (ADR 0024, #32)
- `strictjson` and `regularfile` are public packages at the module root
  (ADR 0023), moved from `internal/` so agents in their own modules
  (morris-agents) decode operators' files and tools' arguments, and open
  operators' files, exactly as the host does; `strictjson.Decode` refuses
  a destination that is not a non-nil pointer with
  `*json.InvalidUnmarshalError` rather than panicking; the rest of
  `internal/` stays internal; before v1 a minor release may change an
  API, noted in its release notes; `v0.1.0` is the first tag
  ([ADR 0023](docs/adr/0023-public-strictjson-and-regularfile.md))
- The external contract (ADR 0024, Proposed; reference
  [docs/contract.md](docs/contract.md)) is one interface for every
  consumer, JSON at every seam: the existing seams as they stand
  (`Registry.CheckStart` now among them: the start's own checks of
  trigger kind, configuration and budgets, without a run, every problem
  an `agent.StartProblem` with the reason the start would fail with; the
  host checks the namespace and principal itself; and cancel requests:
  `ControlPlane.RequestCancel(run, cause)` records a `store.CancelRequest`,
  a record of its own beside the run record, unfenced, first cause
  standing (`operator`, `superseded`, `unauthorized`, the third a new
  RUN-3 reason, or `expired`, ADR 0034), ignored by a terminal run; `Heartbeat` returns the active
  run's request, and the host cancels with `agent.CancelCause`; an
  activation that finds one at its start commits `cancelled` before any
  step; and the derived status: `agent.Status(ctx, reader, run)` a
  `RunStatus`, never stored, phase `queued`, `running`, `waiting`,
  `stopping` or terminal with RUN-3's reason, and progress (state and
  kind while not terminal, step, budgets used against limits, last
  activity from the store-stamped `store.Entry.At`, the lease judged
  live by the store's clock, `store.Ownership.AsOf`, requests the
  run's open ones, ADR 0030, artifacts the run's publications, ADR 0029), and `agent.InstanceStatus` an
  `InstanceReport` (its `requests` those of the newest page of runs,
  with `requests_truncated`), a run's status bounded by its run and an
  instance's by one page of runs, never the instance's history,
  over `Reader.Runs(instance, RunQuery)`: paged by `After` run ID,
  `Newest` first or oldest, filtered by `Status`, `Limit` zero the
  store's default and capped, returning whether more follow); and
  instance-linked artifacts: each `put_artifact` links its digest to
  the committing instance, even when the content is already stored,
  and `Reader.Artifact(ctx, instance, digest)` answers only for a
  linked digest (`ErrNotFound` otherwise, as for one never stored);
  a file store written before links refuses to open
  (`filestore.ErrMigrationRequired`) unless
  `filestore.WithLegacyArtifactLinks(agent.ArtifactReferences)` links
  each artifact, once and atomically, to the instances whose typed
  record fields (entries and the checkpoint envelope, never agent
  data) name it, an unclaimed one failing the open
  (`*filestore.UnclaimedArtifactsError`; `WithArtifactOwners` states
  owners), which the standalone host passes; and requests and
  responses (built, ADR 0030, below); and an agent module's `Bundle` and
  the app process contract (built, ADR 0032, below); plus planned gaps,
  each its own issue: schedule triggers (MODE-4, #33); and the in-run
  pause (STM-8, #71), with no headless declaration (ADR 0034: a host
  with nobody to answer passes a deadline policy)
- MCP-served tools (TOOL-6, ADR 0025, Proposed): an agent type grants a
  served tool with `agent.ServedTool[D](source, name, effect, contract)`
  beside its own (its effect and contract the type's, never the
  server's; no wrap-up exit, no `atomic_local`; its identity covers its
  source); the host passes `ActivationInput.ToolSources`
  (`agent.ToolSource`: `Tools`, `Call(*ServedCall)` with run context,
  the activation's fence, action and a write's idempotency key; the
  fence check is on the epoch alone and the fence is never in the key,
  so a newer claim's reissue keeps the key), built for the run's principal
  and owned by the host; the start lists each source and requires every
  granted tool (`config_error`, check `tool_sources`;
  `Registry.CheckToolSources` without a run) and records the
  definitions (`RunStarted.Served`), which the model is offered for the
  run; a later activation whose source changed one fails with
  `tool_error`; a source's error is `unreachable`
  (`ErrSourceUnreachable`), `source_error` (`ErrSourceError`) or
  `unknown`, recorded as `ResultEntry.Failure`: a read's failure and an
  unreachable write are model-visible, a write the server failed or
  never answered fails the run with `tool_error`; `agent/agenttest.Source`
  stands in for a server; the MCP adapter `mcptools` is a nested module
  (own `go.mod` and `mcptools/vX.Y.Z` tags, requiring a released root
  and `maestro-llms/mcp`, never a `replace`; CI also tests it against
  root HEAD through a temporary `go.work`): `mcptools.New(dial, opts)`
  dials a `mcpclient.Transport` on first use, sends the call's run
  context, fence (owner, epoch), action and write key as `_meta`
  (`maestro-agents/...` keys, `mcptools.Meta*`, version `v` 1, agreed
  with Morris; a call without them is never sent), maps
  `mcpclient`'s `ErrNotSent`/`ErrServerError`/`ErrOutcomeUnknown` to
  the three classes, and retires a session after any other failure,
  closing it after its last call in flight and dialing again
- The store's wire form (ADR 0026, Proposed) is the package
  `store/storehttp`, standard library only: `NewHandler(store, opts)`
  serves any `store.Store` under `/v1/`, one route per method plus the
  status routes and an unauthenticated healthz, and `NewClient` returns
  a `*Client` that is a `store.Store` and `store.Telemetry`, which
  `storetest` runs against over the memory and file stores; IDs are path
  segments with every byte outside ALPHA, DIGIT, `-`, `_`, `~`
  percent-encoded (`.` too, so no mux cleans them), keys and the run
  query in the query string; request bodies decoded strictly, responses
  leniently; a commit with artifacts is one `multipart/mixed` request
  (JSON first, `put_artifact` without content, one part per artifact in
  order naming its digest), so the upload is the fenced commit, limits
  `MaxArtifactBytes` (64 MiB) and `MaxBodyBytes` (128 MiB), and a
  `put_artifact` flagged `uploaded` has no part (ADR 0028); the
  required `Authorizer` sees a `Call` (op, instance, run, namespaces,
  fence, owner, store-wide): a run-only call is authorized on its run's
  instance and a refusal answers `ErrNotFound`, as does a `Runs` cursor;
  telemetry for a run with no record (or an empty batch) and
  `Claimable` are store-wide; a commit carries every namespace it
  touches; other refusals are
  `ErrForbidden` (wraps `ErrInvalid`), an `Authorizer` error wrapping
  `ErrUnavailable` is indeterminate; errors are
  `{"class","message","request_id"}`, the message fixed per class and the
  store's text only in the server's log; the client unwraps each class
  to the store's error (`*RemoteError`), treats anything unclassified as
  indeterminate, refuses invalid UTF-8 strings and empty IDs with
  `ErrInvalid`, verifies artifact content against its metadata, and
  never retries, except a `put_artifact` conflict on content it uploaded
  (ADR 0028: uploads again, three attempts)
- The Postgres store (ADR 0027, Proposed) is the package
  `store/pgstore`, a `store.Store` and `store.Telemetry` shaped like
  `maestro-llms`' `bucket/postgres`: it takes the host's `*sql.DB`,
  imports no driver (pgx only in tests) and never runs DDL
  (`Migrations()` in golang-migrate's naming, `SchemaVersion` pinned by
  a test, `New`/`CheckSchema` refuse a missing or older schema with
  `*SchemaError` and a non-UTF8 database, accept newer); schema
  `maestro_agents` beside `bucket`, identifiers `text COLLATE "C"`
  (byte order), raw JSON `json` (exact bytes, never `jsonb`), byte
  values `bytea`; one lock per instance, its `instances` row `FOR
  UPDATE` at READ COMMITTED, taken by every write to the instance's
  records (ADR 0005 item 17); records shared across instances are one
  class with one rule each: objects locked in sorted order with a
  version-0 tombstone for an absent key, new artifacts inserted in
  sorted digest order, a cross-instance run-ID race answered
  `ErrInvalid`, telemetry batches inserted sorted; database errors are
  indeterminate and never poison the store; the database clock,
  microsecond timestamps (a store may keep them, `storetest` advances
  by 1 µs), durable leases; identifiers at most
  `MaxIdentifierBytes` (1024) without NUL, sequences within int64;
  queries generated by sqlc as `database/sql` code
  (`internal/pgdb`, `make sqlc`, drift fails `make lint`); its tests
  run when `MAESTRO_AGENTS_POSTGRES_DSN` names a server (CI's
  `postgres:17` service, `MAESTRO_AGENTS_POSTGRES_REQUIRED`); the
  standalone host stays on memory and file stores
- Artifact blobs and uploads (ADR 0028, Proposed): never require a
  whole artifact in memory, aligned with Morris ADR 0052 and
  maestro-cms's object-store shapes; optional `store.Uploader`
  (`Upload(ctx, fence, digest, size, io.Reader)`, `Uploads()`) and
  `store.ArtifactOpener` (`OpenArtifact`, a reader that fails rather
  than reach EOF on a mismatch); `store.Artifact.Uploaded` (no content;
  memory and file stores refuse it); every new link needs proof of
  possession, the commit's content or the instance's own upload, even
  for a digest another instance stored; `pgstore.WithBlobs(b, prefix)`
  over `pgstore.Blobs` (put/get/delete/exists/list), keys
  `<prefix><digest>/<random>` written once, never reused, content
  hashed while it streams (`internal/digestio`); upload writes a fresh
  key, then records a pin (`artifact_pins`) under a per-digest advisory
  lock after checking no tombstone and `Exists`; a commit links only
  under a pin or with content, `put_artifact` conflicting otherwise
  (ADR 0005 item 3's exception), retried by whoever holds the content
  (store or wire client, 3 attempts); `Store.Sweep(ctx, grace)` drops
  stale pins and tombstones (`blob_tombstones`, committed before the
  remote delete) then deletes unnamed objects under the prefix;
  migration 000002, `SchemaVersion` 2; `blobtest.Run`/`Memory`; wire:
  `PUT .../artifacts/{digest}?owner=&epoch=` streamed, `Content-Length`
  required, `MaxUploadBytes` (1 GiB), `OpUploadArtifact`, healthz
  `artifact_upload`, streamed download from an `ArtifactOpener`,
  client `UploadThreshold` (1 MiB); uploads in parts not built (how to
  add them is item 8); large object bytes (`Env.PutBytes`) still
  `[]byte`
- Published artifacts (ADR 0029, Proposed; ADR 0024 item 10): an
  `agent.Publication`, opaque, made only by `agent.PublishBytes` or
  `Env.Publish(ctx, name, mediaType, open)`, which hashes on a first
  reading and, above `PublishInlineBytes` (1 MiB) with a store that
  takes uploads, opens again and uploads under the activation's fence
  (content changed between readings or `open`'s error is the agent's;
  the upload's error a `*ReadError`, a store failure, or
  `ErrOwnershipLost` for a refused fence, except `ErrInvalid` from a
  store that still takes uploads, which fails the run; the wire
  client's `Upload` sends nothing until healthz says yes; the first reading stops when
  the context ends, and the wire client's `Uploads()` answers true when
  its healthz read fails, so an unanswered probe never holds content
  whole, and a handler over a `storehttp.UploadsProber` that cannot tell
  answers healthz 503, so no client caches a guess); returned in
  `Transition.Publish`
  or an atomic local transaction's `Result.Publish` (any other tool:
  `tool_error`); the runtime adds a `put_artifact` (content or
  `Uploaded`) and an `artifact_published` entry (name, media type,
  digest, size) after the transition or result entry, in the step's
  commit; a name 1 to 255 bytes of UTF-8, no `/`, `\`, NUL or control,
  not `.`/`..`, unique within the run, a media type `type/subtype`, at
  most `MaxPublished` (1024) per run, else `state_error`/`tool_error`;
  the checkpoint carries `published`, recovery adds the tail's, and
  `RunStatus.artifacts` is the checkpoint's plus the tail's (the whole
  record for a terminal run); the event carries `Digest`, `Size`,
  `MediaType`, the name in `Detail`; `ArtifactReferences` names them;
  an uploaded publication's `put_artifact` conflict ends the activation
  with a store failure and the step re-runs; no store, wire or schema
  change
- Requests and responses (ADR 0030, Proposed; ADR 0024 items 11 and
  12): an `agent.Request` (kind `approval`, `choice`, `input` or
  `review`, title, prompt, body of `blocks` v1, response schema in the
  ADR 0011 subset, handler) opened in `Transition.Requests` or an atomic
  local transaction's `Result.Requests`, each a `request_opened` entry
  after the transition or result entry and that step's publications,
  in the step's commit; ID `<run>.<step>.<n>` (n across a turn's result
  commits, stable across recovery), checked with `storecore.CheckID`,
  the file store's own encoded-length rule; the type declares
  `Type.Requests` (`RequestKind{Kind, Handler}`, listed in the manifest,
  omitted when empty) and the runtime refuses any other pair; title 1
  to 200 bytes, prompt at most 4 KiB, at most 100 per run and 1 MiB
  each, cited artifacts published by the run (same step or before),
  else `state_error`/`tool_error`; a table with `answer_per_row` needs
  `properties.<table id>` with exactly its row IDs; the checkpoint
  carries the run's request summaries; a request is open until a run
  exists for (instance, request ID) as trigger ID
  (`Reader.RunByTrigger`, new in every store and the wire form, no
  migration); `agent.CheckResponse` validates, the handler's payload is
  `agent.Response` (the whole request, value, `by`, `at`, `operator`
  attribution), read with `agent.DecodeResponse`; `RunStatus.requests`
  is the run's open ones, `InstanceReport.requests` those of the newest
  page of runs with `requests_truncated`; a host's full index comes from
  `agent.RunRequests`/`OpenRequests` (paged like `Runs`, `Next` cursor),
  never telemetry alone; the standalone host's `Host.Respond` answers
  (`Submission.TriggerID`; no submission principal: a host passing a
  responder's makes it durable before the first activation), and
  validation refuses a handler not in `Program.Submitted`; `Bundle`
  moved to #32, headless to #34
- Input sources (ADR 0031, Proposed): agent code never sees a host
  path; a trigger carries its input as an `agent.Input` reference
  (`source`, opaque `key`, `sha256`, `size`, `name`, `media_type`) in
  its payload's top-level `input` member (`agent.TriggerInput`), and
  agent code reads only that one with `Env.OpenInput(ctx)`, its bytes
  checked as they stream (`ErrInputChanged`); the host passes
  `ActivationInput.Inputs` (`agent.InputSource.Open(ctx, *InputOpen{Run,
  Fence, Input})`, keyed by source name, built for the run's principal,
  streaming, never closed by the runtime); `ErrNoInput`,
  `ErrInputNotFound`, `ErrInputChanged` and `ErrInvalidInput` are the
  run's, while `ErrInputUnreachable`, an unclassified source error, a
  mid-read failure or a source missing later reach agent code as a
  `*ReadError`, ending the activation with `ErrStoreFailure` (run left
  runnable); the start fails a malformed `input` or an absent source
  with `config_error`, check `input_sources` (`agent.CheckTriggerInput`
  without a run); `agent.StoreInputSource` serves `sha256:<hex>` keys
  from artifacts linked to the run's instance, and `agent.StageInput`
  stages one there before its run (claim, inline commit or upload then
  `put_artifact` `Uploaded`, release; reads `open` twice like
  `Env.Publish`); the standalone host passes `folder` (base names under
  the watched folder, no dotfiles or links) and `one_shot` (the
  operator's absolute path, as `FileTrigger.Read` opens it) to its
  folder and one-shot runs only, each refusing a reference whose digest
  is not its run's instance, and its payloads keep the deprecated `FileTrigger` fields
  until agents move; `regularfile.ErrNotRegular` tells a non-regular
  file apart
- The app host and bundles (ADR 0032, Proposed): an agent module
  exports a `bundle.Bundle` (`Name` `[a-z0-9-]` up to 32 bytes,
  `Version`, `Agents` each a type with optional `Title` and default
  `Config`, `Handlers`, optional `Renderer`; `bundle` imports only
  `agent` and `store`); the app host is
  a second host in `standalone` beside ADR 0017's (one core, ADR 0017's
  host the case of one unnamed agent): `OpenWorkspace(ctx, AppProgram,
  dir, stderr)` reads `<ws>/.maestro-agents/config.json` strictly
  (`ErrNotConfigured` without it; `OpenWorkspaceConfig` from a parsed
  one): ADR 0017's shared settings (no `store`: always the file store
  at `.maestro-agents/store`; telemetry `none` or `store`;
  `credentials.file` absolute and outside the workspace) and an
  `agents` map keyed by a `[a-z0-9-]` name (`agent_type`,
  `display_name`, `namespace` unique and not `maestro-agents.`,
  `trigger` folder only, `config`, `budgets`; `environment` reserved
  for #56); layout `<ws>/<display name>/Inbox` and `/Outputs`,
  owner-only, links refused, all file I/O through the workspace's
  `os.Root` (a threat model of one OS user: sanity checks, not
  guarantees; multi-user hosts use no filesystem for triggers); runs
  `<agent>.sha256-<hex>` with payload `{"input"}` alone, so agents must
  use `Env.OpenInput`; a run of no configured agent, or of a type
  neither the agent's nor a handler, left alone; bindings (object
  `bindings` in `maestro-agents.host`, add-only, written on instance
  `maestro-agents-host`) fix each name's namespace, type and display
  name for the store's life, refuse a non-new store without them
  (`filestore.Empty`: ownership records only) and a new agent with a
  populated inbox; one admission of `concurrency` slots, lock then
  slot, for every activation path; each terminal run's publications
  copied into `Outputs` through one staged file each, at a fixed name in
  the ledger's `staging/`, hard-linked into place and removed only once
  the link is durable (so its absence means placed, #60), the copy
  stopping between reads at a shutdown, never replacing (`<stem> (<12 hex>)<ext>`, then a counter),
  with a pending/copied ledger under `.maestro-agents/outputs/<store
  id>/` swept at start-up and every poll; the memory and file stores
  implement `store.ArtifactOpener`
- The app host's process (ADR 0032 items 13 to 18, Proposed, PR B1) is
  `apphost.Main(AppProgram)`: `-workspace`, `-addr` (127.0.0.1, ::1 or
  localhost), the token from `MAESTRO_AGENTS_SESSION_TOKEN` (removed from
  the environment) or drawn, one ready line on stdout after the bind and
  the open, exit 0 told to stop, 1 stopped on its own, 2 not started; a
  stop gives requests 3 s, then closes their connections, and joins every
  handler and the watch; `/healthz` answers from a snapshot, never a
  store read; every route is a row of one table (`server.routes`: exact
  path as sent, methods, policy `public`, `page` or `api`), so add a
  route only there, and its tests run every check against every row; a
  bearer header decides alone, never falling back to the cookie; forms
  are read from the body only. `standalone.SetupWorkspace` is first-run
  setup as one transaction: validate, key to
  `<user config dir>/maestro-agents/workspace-<hash>-<random>.json`, open
  under the store's lock, then publish `config.json` by a hard link,
  never replacing; a failure before the link removes the key's file, and
  no error or log holds the key. Accepted limit: cookies cross ports, so
  another local user's server could receive one; the app host is for a
  person's own computer
- The app host's pages (ADR 0032 items 2, 16 and 19 to 22, Proposed, PR
  B2): an answer goes through one function, `process.answer`, whatever
  page, route or renderer took it: admitted only while running and not
  told to stop, joined by the stop, an operator's name required under a
  session; `Workspace.Accept` records it as the handler's run with one
  `CreateRun` and no queued trigger (acceptance is the run's existence;
  `ErrUnknownOutcome` when the store cannot say) and the watch, woken by
  every lock released but its own, runs it; open requests are an
  in-memory index (a walk at `Run`, a look as each activation ends, an
  entry dropped as its answer's run is made, active runs read live);
  runs across instances come from the optional `store.RunLister`, and
  records are read entry by entry through the optional
  `store.RecordScanner` (memory and file stores), so no page or status
  holds a record whole; what agents wrote is untrusted: escaped by
  `html/template`, pages bounded (16 MiB), artifacts only ever downloads
  whose last chunk waits for verification; the form is drawn from the
  response schema (positions as field names, nothing preselected, raw
  JSON for what it cannot express) and `agent.CheckResponse` is the only
  judge; a renderer is mounted at `/agents/<bundle>/` behind the same
  checks, without the session's credentials, answering only from a
  checked unsafe request it is handling, its response headers enforced
  by `guardedWriter`; a run is stopped from its page or by the API
  through `Workspace.Stop` (item 23): the cancel request, cause
  `operator`, admitted as an answer is, and the activation's heartbeat
  made to beat at once
- Model errors in records and logs (ADR 0033, Proposed, #65): an error
  from the model client or its estimator is never kept as text: a
  `model_failure` entry's message and a `model_error` outcome's detail
  are `modelErrorSummary`'s (a provider error's normalized kind and
  status, no route; else `canceled`, `deadline`, `network` or `other`;
  the runtime's own words kept, `runtimeError`/`runtimeText`); its full
  text reaches the host's log only through the opt-in
  `WithModelErrorLog`, not the telemetry `Redactor`, written as
  `Activate` returns so the log cannot change what is recorded; a
  host's `Observer` and `Outer` layers are outside this
- Request deadlines, reasons and expiry (ADR 0034, Proposed, #34 and
  #63): the wait stays ADR 0030's between-runs flow; a type declares
  `RequestReasons` (`[a-z0-9_]{1,64}` codes with content-free
  descriptions, in the manifest) and a request may name one, checked;
  `RequestKind.Expiry` asks a period and the host's
  `ActivationInput.RequestExpiry{Default, Max}` (zero: none) decides,
  the runtime writing `Request.ExpiresAt` from the activation's clock
  into the entry and the checkpoint summary (`RequestStatus` gains
  `reason`, `expires_at`) and enforcing nothing; `expired` is a fourth
  cancel cause and reason (`store.CancelExpired`, `agent.ErrExpired`,
  `ReasonExpired`; pgstore migration 000003, `SchemaVersion` 3, its
  down refusing while an `expired` row or an unfinished closure
  exists); type names and trigger kinds beginning `maestro-agents.`
  are reserved (`agent.ReservedPrefix`); an expiry or an admin's
  cancel is a closure, a run of the reserved type
  `maestro-agents.request-closed` for the request's ID with its cause
  in its payload (`agent.ClosureType`, `RequestClosure`,
  `NewClosureRun`, `IsClosure`), made by `agent.CloseRequest` /
  `ExpireRequest` (checks the cause, then the request open through its
  asking run's status, `agent.StatusReader` when the store computes
  it, rereading the trigger before refusing; `Closed.Pending` once the
  closure exists but is not ended) and ended by `agent.EndCancelled`
  (no registry: claims with `EndLease`, rereads under the claim, folds
  the checkpoint envelope and tail with `foldTail`, commits
  activation_started and the outcome, no run_started;
  `ErrNoCancelRequest`; `Ended.Pending`; telemetry only through
  `EndOptions.Sink`); `UnfinishedClosures`/`UnfinishedClosuresAll`
  sweep; `agent.RequestState` classifies open, answered, closed or
  taken; the wire `Call` carries `AgentType` and `TriggerKind` for
  `CreateRun`; `storetest` runs the closure cases over every store;
  the upgrade gate is migrate, then store servers, workers and agent
  modules, then enable; once enabled, roll forward only; the hosts
  refuse an answer to a closed request with
  `standalone.ErrRequestClosed` (`Respond`, `Workspace.Accept`, a
  closure found first or after any failed answer, before the handler
  check), `Workspace.Request` reads it as closed (`ClosedBy`,
  `ClosedReason`), the app host maps it to a 409 of class
  `request_closed`, its page and `bundle.ErrRequestClosed`, and
  `Workspace.OpenRequests` checks each entry, drops those with a run
  and refills up to four times the page (`next`, `total` an estimate)

### Related repositories

Sibling checkouts live next to this one (`../<name>`):

| Repository | Relationship |
|---|---|
| `maestro-llms` | Dependency: provider-neutral chat, embeddings, tool loop, limiter |
| `maestro-cms` | Shared library: content ingestion, chunking, embedding and retrieval as needed (not a dependency since the intake agent left) |
| `morris-agents` | The agents built on this library, each its own Go module (the intake agent, `addepar`, first) |
| `buggrit` | Source of elements to incorporate; also reviews this repo's PRs |
| `maestro` | Source of elements to incorporate; an orchestrator that manages agents |
| `morris` | Its planned orchestration layer will manage agents; this workflow follows Morris's |

What is taken from `buggrit` and `maestro`, and how, is decided per piece
in an ADR when that work starts. Code is not copied wholesale: each piece
is brought in deliberately, fitted to this library's API, and its
differences from the original recorded.

## Durable Rules

- Create a branch and pull request for all code changes, and follow the
  **Branch And Review Workflow** below: **review before push**, and Claude
  never merges. Every human approval in this guide may come from any human
  operator; GitHub credentials for the repository are what qualify one.
  After a branch's first push, review fixes are pushed without asking once
  the tests and Codex pass, whichever reviewer raised them; a human
  operator merges
- Never bypass hooks with `--no-verify`; fix failures. The only exception,
  **push only**: a documentation-only push (zero code changes) that a human
  operator confirms for that specific push (approval is not reusable; one line of
  code voids it)
- A release that raises `store/pgstore.SchemaVersion` opens its release
  notes with "Database migration required" (ADR 0024 item 8, ADR 0027);
  migrations are expand-only, and a change to the schema is an ADR
- Prefer Go standard library patterns over framework-heavy choices
- If a new technical decision materially affects security, isolation, data
  handling, the public API, the orchestrator boundary or long-term
  architecture, capture it in an ADR ([docs/adr](docs/adr/README.md))

## Dependency Discipline

Prefer the Go standard library where practical. Avoid adding third-party
dependencies for simple functionality: as a rule of thumb, if the needed
behavior can be recreated clearly in roughly 200 lines of straightforward,
well-tested Go, implement it locally rather than importing another package.
The goal is not minimalism for its own sake; it is to keep the import tree
small, auditable and easy to reason about. That matters more here than in
an application: every dependency of this library becomes a dependency of
every agent and every orchestrator that imports it.

A third-party dependency is appropriate when **both**:

- the domain is complex or risky to implement correctly (protocol
  implementations, cryptography, database drivers, cloud SDKs); and
- the package is mature, maintained and well-used, and materially reduces
  risk.

When adding a dependency, state in the PR body why it meets this bar, and
confine it to an adapter package rather than the core where possible.
Shared SnapdragonPartners libraries (`maestro-llms`, `maestro-cms`) are
first-party and exempt from the "well-used third-party" test; how far their
types may reach into this library's public API is an ADR decision. LLM
provider SDK versions are owned by `maestro-llms`; this repository inherits
them and does not pin or bump them independently.

## Directory Layout

```
doc.go               # Root package `agents`: package documentation
agent/               # Agent types, registry, manifests, run controller, model states, budgets, wrap-up, namespaces, skills, templates, the model client, record entries, telemetry, logging, credentials, served tools, run status, published artifacts, requests and responses, input sources (ADR 0007-0014, 0016, 0024, 0025, 0029-0031)
blocks/              # The display-block vocabulary a request's body is drawn from, version 1 (ADR 0030); public, no module dependencies
bundle/              # What an agent module exports for the app host: Bundle, Agent, Check, Register, ValidFolderName, RendererEnv (ADR 0032); imports only agent and store
standalone/          # The standalone host: config, triggers, scheduler, credentials, telemetry sinks, signals (ADR 0017); in process (ADR 0020); submitted runs (ADR 0021); in-process watch (ADR 0022); responses (ADR 0030); file input sources (ADR 0031); the app host: workspace config, bindings, Outputs copy, first-run setup (ADR 0032)
apphost/             # The app host's process: Main, the ready line, sessions and request checks, healthz, setup, the run and request pages and /api/ routes, downloads, bundle renderers (ADR 0032)
scoring/             # The scoring harness (TEST-4): run inputs, compare with an answer key, report (ADR 0020)
agent/agenttest/     # Stand-ins for the runtime's host seams in tests: a scripted tool source (ADR 0025)
mcptools/            # Nested module (own go.mod, tags mcptools/vX.Y.Z): the MCP adapter, an agent.ToolSource over maestro-llms/mcp (ADR 0025, item 8)
store/               # Store records, operations, errors and interface (ADR 0005, 0006)
store/memstore/      # In-memory reference store
store/filestore/     # File reference store: JSON files, journal, directory lock
store/storetest/     # Store conformance suite, TEST-5, TEST-6 and store.Telemetry included
store/storehttp/     # The store's wire form: HTTP handler over any store, a client that is a store, Authorizer (ADR 0026)
store/pgstore/       # The Postgres store over the host's *sql.DB: migrations, schema check, queries generated by sqlc into internal/pgdb (ADR 0027); blob backend, uploads, sweep (ADR 0028)
store/pgstore/blobtest/ # Conformance suite for a host's pgstore.Blobs, and one in memory (ADR 0028)
internal/storecore/  # The engine the memory and file stores share
internal/jsonschema/ # The JSON Schema subset validator for configuration schemas (ADR 0011)
internal/digestio/   # Checking streamed artifact content against its digest and size (ADR 0028)
regularfile/         # Opening an operator's file only if regular, never hanging on a FIFO (ADR 0017, 0023); public for agents in other modules
strictjson/          # The strict JSON decoder for operators' files and agents' records and tool arguments (ADR 0017, 0020, 0021, 0023); public for agents in other modules
.local/              # Gitignored machine-local data, one subdirectory per concern
docs/requirements.md # Library requirements (input to the design ADRs)
docs/MVP.md          # MVP scope: what the MVP builds, what is deferred
docs/contract.md     # The external contract: what hosts, agent modules and the app rely on (ADR 0024)
docs/adr/            # Architecture Decision Records
hooks/               # Git hooks (installed by `make install-hooks`)
.github/             # CI, CodeQL, buggrit, Dependabot
```

Library packages will sit at the module root or in subdirectories as the
API takes shape; update this section in the PR that adds them.

## Makefile Targets

- `make build` — Compile all packages, root and nested modules (`mcptools`), and build each `cmd/<agent>`, if any, to `bin/<agent>`
- `make test` — Unit tests with the race detector and coverage (no network, no keys), root and nested modules (`mcptools`); setting `TESTARGS` runs the root module only (use `make test-mcptools` for the nested one); the Postgres store's tests also run when `MAESTRO_AGENTS_POSTGRES_DSN` names a server (see `store/pgstore/main_test.go`), and skip otherwise
- `make test-mcptools` — The `mcptools` module's unit tests alone (takes `TESTARGS`)
- `make test-integration` — Tests behind the `integration` build tag (may need network or keys; each skips without its prerequisites), root and nested modules; `TESTARGS` runs the root module only
- `make lint` — `go vet` + `golangci-lint run`, root and nested modules, and `sqlc diff` for the Postgres store's generated queries (read-only; also checks formatting and imports)
- `make sqlc` — Regenerate the Postgres store's queries (`store/pgstore/internal/pgdb`) from its migrations and `queries/*.sql`
- `make vuln` — `govulncheck ./...`, root and nested modules
- `make test-coverage` — HTML coverage report in `coverage/`
- `make tidy` — `go mod tidy`, root and nested modules
- `make deps` — Check Go, install golangci-lint, govulncheck, sqlc and the git hooks
- `make install-hooks` — Install the pre-push hook (`make lint` + `make test`)
- `make clean` — Remove build artifacts

Tool versions are pinned in the Makefile and in `.github/workflows/ci.yml`;
keep them in sync. For local work against unreleased sibling changes, use a
`go.work` file (ignored by git); never commit a `replace` directive.

## Branch And Review Workflow

Substantive work follows a **review-before-push** loop: the heavy review
happens on the local branch *before* the push, not after. Post-push
automated checks are a lighter final proofread.

**Roles:**

- **Claude** authors: docs, ADRs, plans, specs, code and fixes.
- **Codex** is the primary reviewer; it reviews committed local artifacts and code **before push** (this is where the heavy lifting happens).
- **A human operator** orchestrates, resolves contention, accepts and merges. Any human with GitHub credentials for the repository is a human operator; those credentials are the qualification and the enforcement. A human operator authorizes the external effects: a branch's first push, opening a PR, commenting on GitHub and merging. After the first push, fixes for review findings are pushed without asking once the tests and Codex pass (step 9).
- A PR is **Accepted** only after both Codex and a human operator approve.
- Claude↔Codex communication goes through the **Counterpoint** review tool (`mcp__counterpoint__review`) when it is available in the session; otherwise it routes through the human operator manually. Do not ask for a relay when the tool is available.

If Claude and Codex do not converge after reasoned attempts, preserve both
positions and escalate the decision to a human operator rather than
cycling indefinitely.

**Steps:**

1. Work on a branch off `main` (`feat/<slug>`, `fix/<slug>`, `docs/<slug>`, `chore/<slug>`). Never work directly on `main`.
2. Make the scoped change and run verification proportionate to its risk: for code, `make lint`, `make test`, and `make test-integration` (integration tests run locally; do not punt them to CI); for documentation alone, `make lint` (the pre-push hook runs `make test`).
3. Commit **locally**. (The only git hook is pre-push, `make lint` + `make test`; there is no pre-commit hook.) Never bypass it with `--no-verify` except per the documentation-only push exception in Durable Rules.
4. Write branch notes (see *Branch notes* below) and submit the exact local commit for review through Counterpoint (see *Submitting for review*).
5. Address every finding with a fix or a reasoned response Codex accepts. Commit each review round locally and submit the new commit with updated notes.
6. Continue until Codex has no open findings, a human operator explicitly overrides one, or Claude has escalated a disputed finding to a human.
7. **Stop for a human's approval.** Quote Codex's approval (or remaining findings) to the human operator you are working with. **Do not make a branch's first push before Codex and a human operator both approve; that push is a human gate, not a routine step.**
8. After authorization, push and open the PR to `main` per the PR Body Conventions below. The **post-push** automated checks (CI, GitHub code scanning via CodeQL, and a [buggrit](https://github.com/SnapdragonPartners/buggrit) review, which runs automatically on every push to a PR) are a lighter **final proofread**: treat their findings substantively, but the heavy review has already happened pre-push. buggrit (`.github/workflows/buggrit.yml`, configured by `.github/buggrit.json`) posts each finding as its own thread and re-checks its findings on every push. Its pass is finished when the `buggrit / review` check completes; a pass can take up to about an hour.
9. Address every post-push review thread with a fix or a reasoned reply. Push any fix once the verification step 2 names for it and Codex pass, without asking a human, whichever reviewer raised the finding (buggrit, code scanning, Copilot, a human). Reply to the thread and mark it resolved (except a buggrit thread you fixed, which stays open for buggrit to verify), then check again for new feedback (see *Post-push reviewer feedback* below). Every buggrit finding gets a response, not necessarily a fix (see *buggrit findings* below).
10. **A human operator gives final approval and merges. Claude never merges**, not even an approved, green PR, unless a human operator explicitly says to.

Keep at most **one feature/development branch open at a time**; parallel
branches are allowed only for bug fixes, or when a human operator
explicitly authorizes parallel work.

### Responding to findings

Codex is a reviewer, not an authority, but **every Codex finding, whatever
its severity, is resolved before pushing**. Severities:

- **P0** — data loss, corruption, critical security exposure, or an unusable result.
- **P1** — a concrete correctness, robustness, architectural or maintainability defect.
- **P2** — a real issue that doesn't make the result unusable, such as documentation drift, a missing edge-case test, or a misleading name or comment.
- **P3** — a minor nit.

These follow buggrit's review prompt
([`internal/review/prompt.go`](https://github.com/SnapdragonPartners/buggrit/blob/v0.7.0/internal/review/prompt.go),
as of v0.7.0, unchanged since v0.6.0), so a severity means the same from
either reviewer, with one deliberate wording difference: buggrit's prompt
calls a P2 "a real issue that doesn't block merge", while here a P2 is
blocking, as defined below. A finding is handled by the severity its reviewer gave it; where a buggrit P2
reads as a nit, say so in the reply, and defer it rather than relabel it (a
Codex finding is never deferred unilaterally; see *buggrit findings*).

For Codex every severity is resolved before pushing. For buggrit, P0–P2 are
blocking and P3 advisory (see *buggrit findings* below), where "blocking"
means a finding is fixed, or deferred to tracked work, before the PR
merges; it is never just dismissed.

A finding is resolved by a fix, or by a reasoned response in the next
round's notes that Codex accepts. A finding Claude judges wrong, out of
scope or disproportionate gets that response rather than a change: cite the
ADR, an existing test, or the deliberate design choice. When pushback is
correct on the merits, add a regression test alongside it. If Codex
reaffirms a disputed finding, **stop**, state both positions, and bring the
decision to a human operator before another round. Do not implement a
change Claude believes is wrong in order to end the loop.

**A repeated finding is a class.** When two or three findings, from any
reviewer, share one shape (the same trust boundary, the same missing check),
stop patching instances: name the class, fix it at one choke point with a
test per case, and say so in the branch notes. Then ask Codex, in that
round's notes, to enumerate every input at that boundary and treat any
unhandled case as blocking, rather than reviewing only the delta.

### Submitting for review

- Call `mcp__counterpoint__review` directly with the absolute repository path (derive it from the current checkout with `git rev-parse --show-toplevel`; never hard-code it), the branch, the exact local commit, and the branch notes. The commit must be the branch tip and the checked-out HEAD of a **clean** worktree, so commit before calling. The call blocks for the whole Codex turn, typically several minutes (up to ~21 minutes worst case).
- In a **read-only** review (default) the reviewer reads the worktree, so **do not touch the worktree while the review runs**. In a **build-capable** review (`build: true`) the reviewer works in a disposable, offline checkout of the commit; the only obligation is not to rewrite the branch meanwhile.
- Ask for a build-capable review when a test run is material evidence: code changes, especially to concurrency, the agent lifecycle, the orchestrator protocol, tool execution, or anything that touches a trust boundary. Keep documentation-only rounds and small follow-ups read-only. The build checkout runs with network disabled, so `make test-integration` (which may need network or keys) cannot run there; its results are the author's evidence: record the command and outcome in the notes.
- The reviewer starts each round fresh; its memory is the last three rounds' verdicts, which Counterpoint quotes into the prompt. Write later rounds' notes as a delta, but **keep the disposition of every prior finding in each round's notes**, since older rounds are evicted and the reviewer is told to re-validate rather than trust its earlier output. A new or renamed branch starts a new review thread.
- If the tool reports the thread is unavailable, stop and tell the human operator rather than working around it; the error says what to do (usually archive the thread in the Codex app so the next call can take it over).
- If the tool is not available in the session, write the branch notes and ask the human operator to submit them to Codex manually, then wait for the relayed findings.
- Treat the tool result as Codex's review: address every finding as above, and quote the approval or the findings to the human operator when stopping at the push gate.

### Branch notes

Branch notes are the handoff artifact, not a generic summary. Codex verifies
the notes against the commit and repository rather than trusting the
author's claims, so verification claims must be backed by the commands and
outcomes in the notes. Every round's notes **lead with the exact commit hash
and the branch's push state** (`not pushed`), then include:

- review round number;
- whether the change is code, documentation, or both;
- verification commands and outcomes (what step 2 names for the change, plus any manual QA);
- a concise account of material changes and why;
- design references (ADRs) and the controlling sentence for any non-obvious decision;
- consumer impact: anything an agent or orchestrator using this library must change;
- resolution of each prior review finding (fixed in commit X / reasoned pushback / deferred with reason);
- important design choices and rejected alternatives;
- known limitations, intentional gaps (what this PR does NOT yet do), and open questions; and
- branch status: local commit count when useful, and confirmation that it is unpushed and awaiting approval.

The same notes seed the PR body once push is authorized.

## Testing And Merge Discipline

- New feature work must include robust tests
- Do not treat failing tests as unrelated just because the connection is not obvious
- Failing tests on a branch are treated as part of that branch until resolved
- We do not waive failures by claiming they are unrelated
- We fix the code or we fix the test
- A branch is not ready to merge while relevant unit or integration tests are failing
- Prefer **one feature PR in flight at a time**: land (review → merge) the current PR before opening the next one that builds on it. When a change is genuinely large, still split it, but merge the pieces in sequence, or keep them touching disjoint files so they are truly independent. A docs-only companion may ride along with its code.

## Pull Request Body Conventions

PRs are reviewed by humans and by AI tooling (Codex, buggrit, Copilot).
**AI reviewers see only the diff and the PR body**: no commit history, no
conversation context, no local files. The PR body has to carry enough
design context for the reviewer to judge intent:

1. **Summary**: what changed and why, in plain language.
2. **Design references**: clickable links to every relevant ADR (`docs/adr/NNNN-*.md`). When a PR implements an ADR amendment or a non-obvious decision, **quote the controlling sentence directly in the body** so the reviewer doesn't have to fetch the file.
3. **Multi-PR context**: when the change is part of a sequence, list prior PRs by number and call out explicitly what this PR does NOT yet do, so intentional gaps are not flagged as bugs.
4. **Consumer impact**: API or behavior changes an agent or orchestrator must adapt to.
5. **Test plan**: the results of what step 2 of the Branch And Review Workflow names for the change, plus any manual QA still pending.

End the body with the Claude Code attribution line; end commits with the
`Co-Authored-By` trailer.

### Post-push reviewer feedback

Apply the same standard as *Responding to findings* above: agree where the
reviewer is right; push back with concrete reasoning where they are not,
citing the ADR, an existing test, or the deliberate design choice. When
pushback is correct on the merits, add a regression test alongside it. When
a finding identifies a real bug, fix it in a dedicated commit ("Address PR
#N review feedback") rather than bundling it into unrelated work.

**After pushing the fixes, resolve the corresponding threads on GitHub**:
reply to each review thread noting the commit that addressed it, then mark
it resolved (GraphQL `resolveReviewThread`); a summary comment is not
enough. Resolving threads is how reviewers confirm each point was handled.

**buggrit's threads are the exception.** Resolving a buggrit thread settles
the finding: buggrit stops checking it. So to fix one, push the fix and
leave the thread open; buggrit verifies the fix on the next push and
resolves the thread itself. Resolve a buggrit thread only when not fixing
it, after replying with the reason. Close any GitHub issues a change closes
once the fix lands.

**buggrit findings: every one gets a response.** **P0–P2 are blocking; P3s
are advisory**, but P3s have turned up substantial correctness issues
elsewhere, so they are read, not ignored. Each fix and recheck costs up to
an hour, so for each finding judge whether another cycle is worth it: the
question is whether you are in a cycle of diminishing returns on minor
issues. The responses:

- **Fix it.** Push the fix once the tests and Codex pass, without asking a human first (step 9), reply naming the commit, and leave the thread open for buggrit to verify.
- **Deferred.** Not worth another long cycle now: reply saying where it goes (a tracking issue, linked, or the next PR in the arc) and resolve the thread. A blocking (P0–P2) finding that isn't fixed is deferred this way, never just dismissed.
- **Won't fix.** For an advisory (P3) finding not worth a change: reply with the reason and resolve the thread.
- **Challenged.** A finding that is wrong at any severity: reply with the reasoning (the ADR, an existing test, the deliberate design choice) and resolve the thread. A real defect still gets fixed or deferred.

None is left unanswered. When fixes for minor findings keep drawing new edge
cases, that is the signal to defer or won't-fix rather than run another
cycle. For a Codex finding there is no unilateral defer or won't-fix: the
same weighing goes into the next round's notes as the reasoned response,
and if Codex reaffirms the finding a human decides (*Responding to
findings*). Weigh an edge case by what it can do: one that threatens
stability or security is dealt with; a cosmetic or unrealistic one matters
less. This is not *A repeated finding is a class*: that rule is for a real
defect recurring at one boundary, which gets one fix at a choke point.

## Project Skills

`.claude/skills/` holds guidance for a particular kind of work here, loaded
when that work starts. **It is committed**: the rest of `.claude/` is
machine-local, but a skill is for everyone working in this repository.
There are none yet. Adding one: a directory under `.claude/skills/` with a
`SKILL.md` carrying `name` and a `description` that says *when to use it*.
Keep it pointing at the canonical document rather than restating it; a
skill that duplicates a doc will drift from it.
