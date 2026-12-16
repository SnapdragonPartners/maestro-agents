# 0031. Input sources

- **Status:** Proposed; amended by ADR-0032
- **Date:** 2026-12-02

## Context

A folder or one-shot trigger's payload is `standalone.FileTrigger{path,
name, sha256, size}` (ADR 0017, item 11), and an agent reads its input
by opening that host path itself (`FileTrigger.Read`). So agent code
sees a host path and imports `standalone`, a host package, to read its
input. That holds for a local folder only:

- Morris's worker keeps its inputs as objects in GCS or rows in a
  database; agents will often run in the cloud, where configuration and
  data come from any persistent store, never a local folder.
- An agent in a future execution environment (issue #56: a specified
  Docker container first) does not share the host's filesystem. The
  host's workspace (#32: configuration, store, inboxes) and an agent's
  execution environment are distinct, and must stay so.

The human operator decided (2026-12-02): **agent code never sees a host
path**, and reads an input through a host-supplied source by reference,
as served tools are reached through a host-supplied `ToolSource` (ADR
0025). Sources are named, so a database adapter fits as well as a
folder. This lands before #32, so the multi-agent host builds on it.

## Decision

1. **An input is a reference, `agent.Input`**: `{"source", "key",
   "sha256", "size", "name", "media_type"}`. `source` names a host
   input source, 1 to 64 bytes of `[a-z0-9_-]`. `key` is opaque to the
   runtime and to agent code, meaningful only to its source (a file
   name, a digest, a row key), 1 to 4096 bytes of UTF-8 without NUL
   (room for an absolute path up to Linux's `PATH_MAX`).
   `sha256` (lowercase hex) and `size` are the bytes' identity as the
   host saw them. `name` is an optional display name (ADR 0029 item 3's
   file-name rule), `media_type` an optional `type/subtype`.
   `Input.Check` refuses anything else with `ErrInvalidInput`.
2. **A trigger carries its input in a fixed place**: the payload's
   top-level `"input"` member. The rest of the payload stays the
   trigger's own. One input per trigger (several later, as `"inputs"`).
   `agent.TriggerInput(payload)` reads it: a payload that is not an
   object, or has no `input`, carries none; a malformed member (decoded
   strictly) is `ErrInvalidInput`.
3. **Sources are a host seam**: `agent.InputSource`, with
   `Open(ctx, *InputOpen{Run, Fence, Input}) (io.ReadCloser, error)`,
   passed as `ActivationInput.Inputs`, keyed by source name, built by
   the host for the run's principal and owned by it (the runtime never
   closes one), safe for concurrent use, and streaming: a source never
   needs a whole input in memory (ADR 0028's rule).
4. **Input failures split into the run's and the infrastructure's.**
   Reading an input has no effect, so a transient failure is always
   safe to retry, and must never consume a deduplicated input:
   - **The run's**: `ErrNoInput` (the trigger has none),
     `ErrInputNotFound` (the source answered that the key names
     nothing), `ErrInputChanged` (the bytes are not the reference's
     digest and size, by the runtime's check or the source's word) and
     `ErrInvalidInput` (a malformed reference, or one the source refuses
     as such), whether a source's error wraps one at the open or
     mid-read. They reach agent code as they are; a state that returns one fails the run with
     `state_error`, a tool with `tool_error`, as any error of its own.
   - **The infrastructure's**: `ErrInputUnreachable`, any error a source
     returns that wraps neither class (unknown: reads are idempotent, so
     unknown is retried, unlike ADR 0025's writes), any error mid-read
     but the runtime's own mismatch and the run's errors above (a dropped
     connection, a store outage, a store's own content check failing on
     stored bytes, which is never a changed input), and a source
     missing at a later activation. They reach agent code wrapped in
     `*ReadError`, so a state or tool that returns one ends the
     activation through ADR 0003 item 15's path: `ErrStoreFailure`, no
     outcome, the run left runnable, the host's backoff retrying it. No
     new `Activate` error: hosts change nothing, and `errors.Is` still
     finds the cause (`store.ErrUnusable` keeps its identity). A source
     that stays unreachable leaves the run runnable, retried at the
     host's capped backoff, rather than failing it: the deliberate
     trade.
   - The context ending mid-read ends by its cause, as today; the
     reader checks it before every read, so an ended activation stops
     reading at once.
5. **`Env.OpenInput(ctx)` opens the run's trigger input, and nothing
   else.** Agent code cannot name a reference of its own, so a forged
   or model-written key never reaches a source: that is the
   confinement, as ADR 0012 confines namespaces. It returns the
   reference with a reader wrapped in `internal/digestio`, which
   returns `ErrInputChanged` rather than `io.EOF` when the bytes are not
   the reference's, and never more than `size`. Code states and every
   tool may call it (a read has no effect). Nothing is recorded: the
   reference is in the run record's trigger, and recovery opens it
   again, so a source's key must go on naming the same bytes.
6. **The start checks the source.** A run whose trigger's `input` is
   malformed, or names a source not in `ActivationInput.Inputs`, fails
   its start with `config_error`, check `input_sources` (the check's
   name, the constant `agent.CheckInputSources`, as `tool_sources` is
   `agent.CheckToolSources`). The function
   `agent.CheckTriggerInput(payload, sources)` makes the same check
   without a run; `Registry.CheckStart` does not, having no payload, so
   a host that checks a proposal ahead calls both.
7. **Sources that ship**, so the seam is not secretly file-shaped:
   - **The standalone host's**, unexported, two, because the watch's
     restrictions are folder policy and an operator's explicit choice is
     not (ADR 0017 item 16): `folder`, rooted at `trigger.dir`, whose key
     is a base name, refusing a dotfile, a path, `.`/`..` and a final
     symbolic link, as the watch does; and `one_shot`, whose key is the
     absolute path the host hashed for `run -input` or `Host.RunInput`,
     opened exactly as `FileTrigger.Read` opens it (following links, a
     dotfile accepted). Both open only a regular file, never hanging on a
     FIFO, and treat a missing or non-regular file (or a parent no
     longer a directory) as not found. The host passes both to every
     folder or one-shot run, whatever its own trigger, and neither to any
     other run: a submitted run's payload is its caller's, so an `input`
     there naming a file source fails the start. Each also refuses a
     reference whose digest is not its run's instance (`sha256-<hex>`),
     one the host never wrote.
   - **`agent.StoreInputSource(reader)`**: the key is `sha256:<hex>`, an
     artifact digest, read with the run's instance (`Reader.Artifact`,
     ADR 0024 item 9; streamed through `store.ArtifactOpener` when the
     store is one), so a run reads only what its instance links. With
     the Postgres store and its blobs, that is a database-backed input
     with no new code.
   - **`agent.StageInput(ctx, st, instance, owner, name, mediaType,
     open)`** stages an input there before its run exists: per
     instance, fenced, never a shared instance. Like `Env.Publish` (ADR
     0029) and sharing its code, it reads `open`'s content once to hash
     it, keeping at most `PublishInlineBytes`; larger content, with a
     store that takes uploads, it opens again and streams to
     `Uploader.Upload` under its claim, then commits `put_artifact` with
     `Uploaded` (an upload alone is only a pin, ADR 0028), uploading
     again on a swept pin's conflict, three attempts in all. It returns
     the reference only once that commit is confirmed. A live owner is
     `ErrStageClaim` wrapping `store.ErrNotClaimable`; a lost claim
     `ErrStageClaim` wrapping `ErrOwnershipLost`.
   A host's own database or object-store adapter is the same interface,
   written in the host.
8. **The standalone host's payloads carry both forms while agents
   move**: `{"input": {...}, "path", "name", "sha256", "size"}`.
   `FileTrigger`, `ParseFileTrigger` and `FileTrigger.Read` are
   deprecated, naming `Env.OpenInput`, and removed in a later minor
   release once morris-agents has moved. A run's identity is
   unchanged, so a store's existing runs are the same runs; one made
   before this release has no `input`, and `OpenInput` on it returns
   `ErrNoInput`.
9. **`regularfile.ErrNotRegular`** is wrapped by `regularfile.Open`'s
   refusal of a path that is not a regular file (a public addition, ADR
   0023), so a source tells a removed or replaced file, the run's, from
   an I/O failure, the infrastructure's.

### Amendments

- **ADR 0003, item 15:** a `*ReadError` also wraps an input source's
  transient failure (item 4), which ends the activation as a store
  failure does.
- **ADR 0017, item 11:** a folder or one-shot payload carries the input
  reference in `input` (item 8), and an agent reads its input through
  `Env.OpenInput`; the `FileTrigger` fields stay, deprecated.
- **ADR 0023:** `regularfile` gains `ErrNotRegular` (item 9).
- **ADR 0024, item 4:** the seams gain `ActivationInput.Inputs` and the
  trigger payload's `input` member; item 5's checks gain
  `input_sources`.

## Consequences

- Agent code reads inputs the same way under the standalone host,
  Morris's worker and the app host; agents stop importing `standalone`
  to read one.
- A host decides where inputs live (a folder, its store, its own
  database) by the sources it passes, and a source authorizes by the
  run's principal.
- A future execution environment (#56) needs no change to how inputs
  reach agents.
- The intake agent moves to `Env.OpenInput` in a morris-agents PR after
  the release.

## Rejected alternatives

- **Inputs as artifacts only**, every host copying inputs into the
  store first: forces a fenced commit outside a run on every host; the
  store source offers it as one option.
- **`OpenInput(ref)` for any reference**: agent code, or a model's tool
  arguments, could name any key a source accepts, and the folder source
  would become an arbitrary-file reader. A general form for references
  from responses or objects needs its own confinement rule, later.
- **Recording each open**: no recovery value; the reference is already
  in the run record.
- **A new `Activate` error for input failures**: every host would have
  to learn it; a store failure already means "retry the run".

## Not decided here

- Several inputs per trigger (`"inputs"`).
- Opening references other than the trigger's.
- Execution environments (#56).

## References

- ADRs [0003](0003-run-model-identities-and-activation-results.md),
  [0012](0012-namespace-confinement.md),
  [0017](0017-the-standalone-host.md),
  [0023](0023-public-strictjson-and-regularfile.md),
  [0024](0024-the-external-contract.md),
  [0025](0025-mcp-served-tools.md),
  [0028](0028-artifact-blobs-and-uploads.md),
  [0029](0029-published-artifacts.md)
- Issues #32 (the multi-agent host), #53 (large byte values by
  reference), #56 (execution environments)
