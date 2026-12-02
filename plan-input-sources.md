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
   one); safe for concurrent use. Errors are classified by what they wrap:
   `ErrInputNotFound` (the key names nothing now), `ErrInputUnreachable`
   (the source could not be asked), anything else unknown. A source must
   stream: it never needs the whole input in memory (ADR 0028's rule).
4. **`Env.OpenInput(ctx) (io.ReadCloser, Input, error)` opens the run's
   trigger input**, and nothing else: an agent cannot name a reference of
   its own, so a forged or model-written key never reaches a source. (A
   general `OpenInput(ref)` for references from responses or objects is
   later work if a consumer needs it; it would need its own confinement
   rule.) The reader is wrapped in `internal/digestio`: it fails with
   `agent.ErrInputChanged` rather than reach EOF when the bytes are not the
   reference's digest and size, and a read past `size` is refused the
   same way. No trigger input: `ErrNoInput`. A missing source: an error
   (cannot happen after the start check, item 5, unless the host changed
   its sources between activations, which is the host's defect).
   `OpenInput` is available to code states and to tools (`Call` gains
   the same accessor) so an atomic-local tool can read the input.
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
   - **`standalone`'s file source** (unexported type, constructor
     exported for other hosts as `standalone.FileSource(root string)`?:
     open question 1): the key is a base name under one root directory;
     it refuses a key with a separator, `.`/`..`, NUL or a leading dot,
     opens with `regularfile` (regular file only, no FIFO hang, no
     symlink: `O_NOFOLLOW` as the watch already does), and never
     resolves outside the root. The folder trigger's source is
     `"folder"` rooted at `trigger.dir`; a one-shot input's source is
     `"one_shot"` rooted at the input file's directory.
   - **`agent.StoreInputSource(reader)`** (in `agent`, over
     `store.Reader` and, when the store implements it,
     `store.ArtifactOpener`, so content streams): the key is an artifact
     digest (`sha256:<hex>`), read with the run's instance
     (`Reader.Artifact(instance, digest)`, ADR 0024 item 9), so a run reads
     only artifacts linked to its instance; `ErrNotFound` maps to
     `ErrInputNotFound`. A host that keeps inputs in its store (Morris
     over `pgstore` with blobs: a database-backed input with no new code)
     links the artifact to the instance before making the run (open
     question 2), then triggers on its digest.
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
- `agent.StoreInputSource`: over memstore and filestore (and pgstore when
  the DSN is set, via storetest? or its own test), linked digest reads;
  unlinked digest is `ErrInputNotFound`; streamed path used when the store
  is an `ArtifactOpener`.
- `standalone`: the file source refuses separators, dot names, `..`,
  symlinks, FIFOs, and keys outside the root; folder and one-shot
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

## Open questions for review

1. Export the file source for other hosts (`standalone.FileSource`), or
   keep it unexported until a second host needs it? Leaning unexported.
2. Linking a host's pre-stored input to the run's instance: the store
   source reads `Artifact(instance, digest)`, which answers only for a
   linked digest, and linking needs a fenced commit (claim, commit
   `put_artifact`, release) before the run exists. Offer a helper
   (`agent.StageInput(ctx, st, instance, owner, artifact, content)`), or
   let the store source take an instance chosen by the host (a shared
   inputs instance, weakening per-instance confinement)? Leaning: helper.
3. Should `OpenInput` refuse inside a model state's tools that are not
   `atomic_local` (reads only), or is reading the input fine from any
   tool? Leaning: any tool (a read has no effect).
