# Plan: input sources (ADR 0031)

Review-only file: deleted before push. Branch `feat/input-sources`, the
first of three PRs for the external contract's last gap (#32): this PR,
then #32's PR A (bundles, multi-agent host, workspace configuration,
ADR 0032), then PR B (HTTP server package and the app process contract).

## Problem

A folder or one-shot trigger's payload is `standalone.FileTrigger{path,
name, sha256, size}`, and the agent reads its input by opening that host
path itself (`FileTrigger.Read`; morris-agents `addepar/intake/load.go`).
So an agent sees a host path and imports `standalone`, a host package.
That holds for a local folder only. Morris's inputs are objects in GCS or
rows in a database; an agent in a future execution environment (#56) does
not share the host's filesystem; configuration and data may come from any
persistent store. The decision (agreed with the human operator,
2026-12-02): **agent code never sees a host path, and reads an input
through a host-supplied source by reference**, as served tools are reached
through a host-supplied `ToolSource` (ADR 0025).

## Decision (ADR 0031, Proposed)

1. **An input is a reference, `agent.Input`**:
   `{"source", "key", "sha256", "size", "name", "media_type"}`. `source`
   names a host input source; `key` is opaque to the runtime and the
   agent, meaningful only to that source (a file name under the source's
   root, a digest, a row key); `sha256` (lowercase hex) and `size` are the
   bytes' identity as the host saw them; `name` is a display name (base
   name, no separators, may be empty); `media_type` optional
   (`type/subtype`, as ADR 0029 checks it). All strings valid UTF-8, key 1
   to 1024 bytes, source 1 to 64 bytes of `[a-z0-9_-]`.
2. **A trigger carries its input in a fixed place**: the payload's
   top-level `"input"` member, an `agent.Input`. The rest of the payload
   stays the trigger's own. One input per trigger in v1 (several later as
   `"inputs"`, a minor change). `agent.TriggerInput(payload) (Input, bool,
   error)` reads it: absent is `false`, malformed an error.
3. **Sources are a host seam**: `agent.InputSource`:
   ```go
   type InputSource interface {
       Open(ctx context.Context, req *InputOpen) (io.ReadCloser, error)
   }
   type InputOpen struct {
       Run   RunContext   // principal, run, instance: the source authorizes
       Fence store.Fence  // the activation's claim, as ServedCall carries it
       Input Input
   }
   ```
   passed as `ActivationInput.Inputs map[string]InputSource`, built by the
   host for the run's principal and owned by it (the runtime never closes
   one); safe for concurrent use. A source must stream: it never needs the
   whole input in memory (ADR 0028's rule).
3a. **Input failures split into the run's and the infrastructure's**
   (Codex round 1, P1). Reading an input has no effect, so a transient
   failure is always safe to retry, and must never consume a deduplicated
   input:
   - **Deterministic, the run's**: `ErrNoInput` (the trigger has none),
     `ErrInputNotFound` (the source answered that the key names nothing),
     `ErrInputChanged` (the bytes are not the reference's digest and
     size), and a malformed `input` member. `OpenInput` and the reader
     return them as plain errors; agent code decides (returning one
     fails the run with `state_error` from a code state, `tool_error`
     from a tool, as today).
   - **Transient, the infrastructure's**: `ErrInputUnreachable`, any
     error a source returns from `Open` that wraps neither class
     (unknown: reads are idempotent, so unknown is retried, unlike ADR
     0025's writes), and any error from the stream mid-read that is not
     a digest mismatch (a dropped connection, a store outage, a read the
     store refuses; `store.ErrUnusable` keeps its identity). These come
     back wrapped in `*ReadError`, whose doc grows from "a store read" to
     "a store read or an input source's open or read", so `codeFailed`
     and `execFailed` already end the activation through `readEnding`:
     `ErrStoreFailure` with no confirmed outcome (ADR 0003 item 15), the
     run left runnable, the host's backoff retrying it (ADR 0017 item
     17). No new `Activate` error: hosts need no change, and
     `errors.Is(err, agent.ErrInputUnreachable)` still identifies the
     cause through the wrap. The context ending mid-read ends by its
     cause, as today.
   - An agent that swallows a `*ReadError` from an input keeps the
     choice it already has for store reads; documented.
   - A source permanently unreachable retries at the host's capped
     backoff (5 minutes) rather than failing the run; the derived
     status shows the run ready, not terminal, and the host logs the
     error class. Documented as the deliberate trade.
4. **`Env.OpenInput(ctx) (io.ReadCloser, Input, error)` opens the run's
   trigger input**, and nothing else: an agent cannot name a reference of
   its own, so a forged or model-written key never reaches a source. (A
   general `OpenInput(ref)` for references from responses or objects is
   later work if a consumer needs it; it would need its own confinement
   rule.) The reader is wrapped in `internal/digestio`: it fails with
   `agent.ErrInputChanged` rather than reach EOF when the bytes are not the
   reference's digest and size, and a read past `size` is refused the
   same way. No trigger input: `ErrNoInput`. A source missing at a later
   activation (the start checked it, item 5, so the host's sources
   changed) is transient (item 3a): the host is expected to pass it again.
   `OpenInput` is available to code states and to every tool (`Call`
   gains the same accessor; open question 3, settled: a read has no
   effect, so any effect class may read).
   Nothing is recorded: the input's identity is already in the run
   record's trigger, and recovery simply opens it again (a source's key
   must keep naming the same bytes; the digest check catches one that
   does not).
5. **The start checks the source**: a run whose trigger has an input
   whose `source` is not in `ActivationInput.Inputs`, or whose `input`
   member is malformed, fails its start with `config_error`, new check
   `input_sources` (`agent.CheckInputSources`); `Registry.CheckStart`
   gains nothing (it has no trigger payload), and a new
   `agent.CheckTriggerInput(payload, sources)` runs the same check
   without a run for hosts and the multi-agent host's validation.
6. **Two sources ship**, so the seam is not secretly file-shaped:
   - **`standalone`'s file sources** (unexported: no second host needs
     them yet; open question 1, settled), two, because the watch's
     restrictions are folder policy and an operator's explicit choice is
     not (ADR 0017 item 16; Codex round 1, P1):
     - **`"folder"`**, rooted at `trigger.dir`: the key is a base name;
       it refuses a key with a separator, `.`/`..`, NUL or a leading dot,
       opens with `regularfile` refusing a final symlink (`noFollow`, as
       the watch hashes it), and never resolves outside the root.
     - **`"one_shot"`**: the key is the absolute path the host hashed
       for `run -input` or `Host.RunInput`, opened exactly as
       `FileTrigger.Read` opens it today (`regularfile`, following links,
       a dotfile accepted, never hanging on a FIFO). Its confinement is
       item 4's: an agent opens only its trigger's input, whose key the
       host wrote. One source serves every `RunInput` call, whatever
       folder each input is in.
     The standalone host passes both sources on every activation,
     whatever its trigger, so a one-shot run left unfinished and later
     claimed by `Watch` still opens its input.
   - **`agent.StoreInputSource(reader)`** (in `agent`, over
     `store.Reader` and, when the store implements it,
     `store.ArtifactOpener`, so content streams): the key is an artifact
     digest (`sha256:<hex>`), read with the run's instance
     (`Reader.Artifact(instance, digest)`, ADR 0024 item 9), so a run reads
     only artifacts linked to its instance; `ErrNotFound` maps to
     `ErrInputNotFound`, any other store error is transient (item 3a). A
     host that keeps inputs in its store (Morris over `pgstore` with
     blobs: a database-backed input with no new code) stages the input
     on the run's own instance before making the run (open question 2,
     settled: per-instance, fenced, never a shared instance):
     **`agent.StageInput(ctx, st, instance, owner, name, mediaType,
     open func() (io.ReadCloser, error)) (Input, error)`**, shaped like
     `Env.Publish` (ADR 0029) and sharing its code, because an upload
     needs the digest before its first byte (Codex round 2, P1): it
     reads `open`'s content once to hash it (stopping when the context
     ends); at or under `PublishInlineBytes`, or with a store that takes
     no uploads, that first reading is kept and committed as
     `put_artifact` with content; above it, with a store that takes
     uploads, it claims the instance, opens again and streams the
     content to `store.Uploader.Upload` under the fence, verified
     against the first reading's digest and size (a mismatch is the
     caller's error: the content changed between readings), and then
     **commits `put_artifact` with `Uploaded: true` under the same
     fence** (Codex round 2, P1: an upload is only a pin; the commit
     links the digest to the instance, ADR 0028). A `put_artifact`
     conflict (pin swept) uploads again and recommits, three attempts
     in all, as the store and wire client do (ADR 0028). It releases the
     claim and returns the `{source: "store", key: "sha256:<hex>",
     sha256, size, name, media_type}` reference only after the commit
     is confirmed; any error leaves no reference to use (a confirmed
     commit followed by a failed release still returns the reference
     and the release's error is logged, since the lease expires). A
     claim refused (`store.ErrNotClaimable`: a live owner) is returned
     for the host to retry; a refused fence is `ErrOwnershipLost`; an
     indeterminate commit is returned as such (`store.IsDefinite`
     false): staging again is safe, since `put_artifact` of the same
     digest is idempotent for a linked instance. Content held in memory
     is bounded by `PublishInlineBytes`, never the whole input.
   A host's own database or object-store adapter is the same interface,
   written in the host.
7. **The standalone host's payloads carry both forms during the
   transition**: a folder or one-shot payload becomes
   `{"input": {...}, "path", "name", "sha256", "size"}`: the legacy
   fields keep `standalone.FileTrigger` and `ParseFileTrigger` working
   for agents not yet moved (addepar); both are deprecated
   (`// Deprecated:` naming `Env.OpenInput`) and removed in a later minor
   release once morris-agents has moved. The run's identity is unchanged
   (`sha256-<hex>` of the bytes), so a store's existing runs are the same
   runs; an existing run's payload has no `input`, and `OpenInput` on it
   returns `ErrNoInput` (the agent falls back to `FileTrigger` until it
   moves; documented). The host passes `Inputs` on every activation.
   `FileTrigger.Read` keeps its behaviour.
8. **The scoring harness** is unaffected (it runs inputs through the
   standalone host); `Host.RunInput`'s reports unchanged.
9. **Amendments**: ADR 0017 items 11 and 15-16 (the payload gains
   `input`; the agent reads through `Env.OpenInput`); ADR 0024 item 4's
   seams gain `ActivationInput.Inputs` and item 18 the gap list; ADR 0012
   (agent code names no namespace) gets a sibling invariant stated here:
   agent code names no host path. `docs/requirements.md` RUN-1 notes
   inputs by reference; MODE-4 unchanged. `docs/contract.md` gains an
   inputs section (layer 1) and the trigger-payload convention.
   CLAUDE.md: the load-bearing bullet, directory layout untouched, the
   deferred "Next are" fix (name TOOL-4; reword "after it being").

## Tests

- `agent`: `TriggerInput` parsing (absent, malformed, each field's
  bounds); `OpenInput` happy path through a fake source; mismatch on
  wrong digest, short, and long content (fails before EOF, never returns
  bytes past `size`); `ErrNoInput`; source error classes surface wrapped;
  the start's `input_sources` check (missing source, malformed input)
  fails `config_error` with the check named, and `CheckTriggerInput`
  agrees; a tool reads the input through `Call`; recovery reopens after a
  crash between steps (TEST-5-style, memory store).
- Transient failures (item 3a): a fake source failing `Open` with
  `ErrInputUnreachable`, with an unclassified error, and failing
  mid-stream, each from a code state and from a tool: the activation
  returns `ErrStoreFailure` wrapping the cause, no outcome committed,
  the run still runnable; the source recovers and the next activation
  completes the run (the outage-then-recovery test Codex asked for);
  `store.ErrUnusable` from the store source keeps its identity, so the
  standalone host stops as ADR 0017 item 10 says. `ErrInputNotFound` and
  a mismatch fail the run instead.
- `StageInput`: memstore, filestore, pgstore (DSN), and the wire client:
  the staged digest is linked to the instance and readable by a run
  there and not by a run on another instance; a large non-seekable
  reader (an `io.Pipe` per opening, above the inline bound) streams
  through `Uploader` with memory bounded (no full buffer), and the
  instance link exists afterwards (`Reader.Artifact(instance, digest)`
  answers, and `pgstore`'s sweep keeps it); content changed between
  readings is refused; a swept pin's conflict uploads again; a live
  owner returns `ErrNotClaimable`.
- `agent.StoreInputSource`: over memstore and filestore (and pgstore when
  the DSN is set, via storetest? or its own test), linked digest reads;
  unlinked digest is `ErrInputNotFound`; streamed path used when the store
  is an `ArtifactOpener`.
- `standalone`: the folder source refuses separators, dot names, `..`,
  symlinks, FIFOs, and keys outside the root; the one-shot source opens
  an operator-chosen symlink and a dotfile (`run -input link.pdf`,
  `RunInput` on `.hidden.pdf`) through `OpenInput`, as `FileTrigger.Read`
  does, and still refuses a FIFO; folder and one-shot
  payloads carry `input` and the legacy fields; an agent type reading via
  `OpenInput` runs end to end under `run`, `RunInput` and `Watch`; a
  changed file fails as `ErrInputChanged` through `OpenInput` too; a run
  created before this change (payload without `input`) still runs with a
  `FileTrigger` agent.
- `make lint`, `make test`, `make test-integration`, pgstore with the
  local DSN.

## Consumer impact

- Agents: read the input with `env.OpenInput(ctx)` instead of
  `standalone.ParseFileTrigger(env.Trigger()).Read()`, and stop importing
  `standalone` for it (addepar's move is a morris-agents PR after the
  release). Old API still works, deprecated.
- Hosts: pass `ActivationInput.Inputs` for any trigger carrying an
  input; put the reference in the payload's `input` member.
- No store, wire or schema change.

## Rejected alternatives

- **Inputs as artifacts only** (host stores every input in the store,
  agent reads by digest): forces every host to copy content into the
  store first and needs a fenced commit outside a run; the store source
  offers it as one option rather than the only one.
- **`OpenInput(ref)` for any reference**: an agent (or a model's tool
  argument) could name any key a source accepts; the file source would
  become an arbitrary-file reader. Restricting to the trigger's input is
  the confinement, as ADR 0012 confines namespaces.
- **Recording each open**: adds entries for no recovery value; the
  reference is already in the run record.

## Open questions for review (settled in round 1)

1. File sources unexported (Codex: keep private).
2. Pre-stored inputs staged per instance, fenced, by `agent.StageInput`
   (Codex: prefer fenced per-instance staging over a shared instance).
3. Any tool may read the input (Codex: permit from any tool).

## Round 1 dispositions

- P1, retryable infrastructure failures: fixed by item 3a and its tests.
- P1, explicitly selected one-shot files: fixed by item 6's two file
  sources (the one-shot source keeps `FileTrigger.Read`'s semantics) and
  its tests.

## Round 2 dispositions

- P1, staged content must be replayable for a streamed upload: fixed:
  `StageInput` takes `open`, reads twice like `Env.Publish`; test with a
  large non-seekable reader.
- P1, an upload is a pin, not a link: fixed: after the upload,
  `put_artifact` with `Uploaded: true` is committed under the fence, and
  the reference is returned only after that commit is confirmed; tests
  check the link and sweep survival.
