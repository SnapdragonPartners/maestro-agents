# 0029. Published artifacts

- **Status:** Proposed
- **Date:** 2026-11-30

## Context

ADR 0024 item 10 decided that a run's artifacts are linked to the run:
publishing an artifact for people to download appends an
`artifact_published` execution-record entry (name, media type, digest,
size), committed with it; a run's artifacts are those entries, so the
run record stays unchanged; the host reads each one with its run's
instance (item 9) and serves it from its own store; and an agent's
export is a published artifact, a copy in a local folder being the
host's choice. `RunStatus.artifacts` (ADR 0024 item 7) has been an
empty list waiting for it (#30). It left open how agent code publishes,
how a status finds a run's artifacts without reading its whole record,
and what a name may be.

Three constraints shape the answer:

- **Agent code writes only through its step's commit** (ADR 0005, ADR
  0007): a code state's only durable output is its transition with
  object operations, and an atomic local transaction's its result's
  operations (ADR 0008). Publishing is a durable write, so it rides the
  same commit.
- **Never require a whole artifact in memory** (the human operator, on
  #28; ADR 0028). An export can be large. ADR 0028 built the path:
  `store.Uploader` takes content ahead of the commit, streamed, under
  the activation's fence, and a `put_artifact` flagged `Uploaded` links
  it. The memory and file stores refuse uploads; they hold content
  themselves.
- **A status is bounded by its run's latest step, not its history**
  (ADR 0024 item 7): for a run that is not terminal it reads the
  checkpoint and the entries after it, never the whole record.

The human operator agreed, on #30: publishing streams in this change
(not deferred to #53), a name repeated within a run is refused, and the
name stays out of telemetry by default.

## Decision

1. **A publication is an `agent.Publication`, made by the runtime.**
   Its fields are unexported: a name, a media type, the content's
   digest and size, and either the content or the fact that it was
   uploaded. Two constructors make one:
   - `agent.PublishBytes(name, mediaType, content)` for content already
     in memory; it hashes the bytes and keeps them.
   - `Env.Publish(ctx, name, mediaType, open)`, where `open` is a
     `func() (io.ReadCloser, error)` that opens the content and may be
     called more than once, each opening reading the same bytes. It
     reads the content once to hash and size it, keeping it if it is at
     most `PublishInlineBytes` (1 MiB) or the store takes no uploads
     (not a `store.Uploader`, or `Uploads()` false: the memory and file
     stores, and Postgres without a blob backend, which hold the
     content themselves; the wire client answers true when it cannot
     read the server's healthz, so an unanswered probe never becomes a
     whole artifact in memory). Otherwise it opens the content again and
     uploads it under the activation's fence (ADR 0028 item 3), checked
     against the first reading's digest and size as it streams, and
     keeps only the fact that it was uploaded. The first reading stops
     at its next read once the activation's context ends, whether or not
     the content watches it, and the upload takes the context. Content
     that differs between readings, or an error from `open` or the
     reader, is returned as is: it is the agent's. So is an upload a
     store that takes uploads refuses as invalid (`store.ErrInvalid`:
     content over its upload limit, say), as an invalid read is: it
     would be refused again, so it fails the run (`state_error` or
     `tool_error`) rather than re-running the step forever; the wire
     client sends no upload until healthz has said the server takes
     them (an unanswered healthz is indeterminate), so its `ErrInvalid`
     is always such a refusal. A refusal after which the store says it
     takes none is a store failure, and the step re-runs, keeping the
     content. Any other error from the store's
     upload is returned wrapped in a `*ReadError`, as a failed read is,
     so it ends the activation with a store failure rather than failing
     the run (ADR 0003 item 15), or with `ErrOwnershipLost` when the
     store refused the activation's fence (`store.ErrOwnership`), as a
     commit's lost claim does. The source's failure is taken when the
     upload returns, before the content is closed: a store may still be
     reading it then (an HTTP transport after an early error response),
     and a read that the close interrupts is cleanup, so it never turns
     the store's failure into the agent's. An upload the commit never links is
     removed by the store (ADR 0028), so a step that re-runs simply
     uploads again.

   Agent code cannot build a `put_artifact` or an entry itself: a
   commit's publications are only what the runtime hashed, so an entry
   never names content its commit did not store or prove.

2. **Publications ride the step's commit.** `Transition[D]` gains
   `Publish []Publication`, for a code state; `Result[D]` gains
   `Publish []Publication`, for a tool whose contract is
   `ContractAtomicLocal` only, the rule its `Ops` follow (a result from
   any other tool that carries one fails the run with `tool_error`).
   For each, in order, the runtime adds to the step's one commit a
   `put_artifact` (the content, or `Uploaded`) and an
   `artifact_published` entry, after the entry that carries it (the
   `transition` entry of a code state, the `result` entry of a tool's
   call):

   ```go
   type ArtifactPublished struct {
       Name      string `json:"name"`
       MediaType string `json:"media_type"`
       Digest    string `json:"digest"`
       Size      int64  `json:"size"`
       Clock
   }
   ```

   The entry is the publication: a commit that does not land publishes
   nothing, and a result that conflicts and re-runs (ADR 0008) publishes
   what its last run returned. A store that refuses a publication's
   `put_artifact` (`ErrInvalid`: content over its limit, say) fails the
   run as it does for a refused object operation (`state_error` or
   `tool_error`). The runtime does not retry ADR 0028 item 6's
   conflict, an uploaded publication whose proof is gone by the commit
   (swept after a long pause): it ends the activation with a store
   failure, and the step re-runs on the next activation, uploading
   again.

3. **A publication is checked before its commit.** Its name must be
   valid UTF-8, 1 to 255 bytes, with no `/`, `\`, NUL or other control
   character, and not `.` or `..`: it is a download's file name, which a
   host may put in a `Content-Disposition` header or a folder. Its
   media type must parse (`mime.ParseMediaType`) as a type and subtype
   (`text/csv`, parameters allowed) and is at most 255 bytes. A name is unique within the run, across all its steps and
   activations; and a run publishes at most `MaxPublished` (1024)
   artifacts. A publication that fails any check (the zero
   `Publication` included) fails the run: `state_error` from a code
   state, `tool_error` from a tool. `Env.Publish` and `PublishBytes`
   check the name and media type when called, returning an error
   wrapping `ErrInvalidPublication`; uniqueness and the count are
   checked at the commit.

4. **The checkpoint carries the run's publications.** The checkpoint
   (ADR 0004 item 3) gains `published`, the run's
   `ArtifactStatus` list as of the entries it covers; every checkpoint
   the runtime writes carries the list so far, publications in its own
   commit included. Recovery adds those of the tail's
   `artifact_published` entries (which follow a tool's `result` entry
   in a turn not yet checkpointed) to it. A checkpoint written before
   this has none, which is right: nothing could publish before. The
   checkpoint's format stays 1, since the field is only added.

5. **`RunStatus.artifacts` lists them, bounded as before.** For a run
   that is not terminal, `agent.Status` reads the checkpoint's list and
   adds the entries after it, as it does for consumption; for a
   terminal run, or one with no checkpoint of its own, it folds the
   execution record it already reads. The list is in publication
   order, each `{name, media_type, digest, size}` (contract section 1).
   A host fetches the content with `Reader.Artifact(instance, digest)`
   or, streamed, `store.ArtifactOpener` (ADR 0028), with the run's
   instance (ADR 0024 item 9).

6. **Telemetry projects the entry.** `agent.Event` gains `Digest`,
   `Size` and `MediaType`, set for an `artifact_published` event (a zero
   `size`, an empty publication's, is omitted, as every count in an
   event is); the
   name, which an agent derives from content (a statement's client and
   date, say), goes in `Detail`, cleared unless the host's `Redactor`
   keeps it (ADR 0016 item 3).

7. **`agent.ArtifactReferences` names them.** The file store's
   one-time link migration (ADR 0024 item 9) counts an
   `artifact_published` entry's digest and a checkpoint's `published`
   digests among an instance's typed references.

8. **Nothing below the runtime changes.** Entries and checkpoints are
   opaque JSON to every store, the wire form (ADR 0026) and the
   Postgres schema (ADR 0027): no store, route or migration changes.
   `put_artifact` keeps ADR 0028's rules, its proof of possession
   included.

### Amendments

- **ADR 0004, items 2 and 3; ADR 0007, item 8:** the record gains the
  `artifact_published` entry kind, and the checkpoint the run's
  publications (items 2 and 4).
- **ADR 0007, item 10:** a code state's `Transition` carries
  publications beside its object operations (item 2).
- **ADR 0008, items 4 and 8:** an atomic local transaction's `Result`
  may carry publications, committed with its result, each with its
  `artifact_published` entry after the `result` entry (item 2).
- **ADR 0016, items 1, 2 and 3:** an `artifact_published` entry, like
  every kind, has its event; an event may carry a publication's
  digest, size and media type (a digest of content a person
  downloads, not of a prompt or transcript); its name joins the free
  text in `Detail` (item 6).
- **ADR 0028, item 2:** the runtime sets `store.Artifact.Uploaded` too,
  for a publication `Env.Publish` uploaded (item 1); before, only a wire
  client did.
- **ADR 0028, item 7; ADR 0026, item 7:** the wire client's `Uploads()`
  answers true, uncached, while healthz fails, and caches only a healthy
  server's answer; a handler whose store is a `storehttp.UploadsProber`
  that cannot tell reports 503 `unavailable` without `artifact_upload`;
  the client's `Upload` sends nothing until healthz has said the server
  takes uploads (item 1).
- **ADR 0024, item 10:** built as decided here; item 18's gap list:
  published artifacts are built. `docs/contract.md` section 1's
  "Artifacts a person downloads" is no longer planned.

## Consequences

- An agent's export is `Result.Publish` from its exporting tool (the
  intake agent's tools already return operations as atomic local
  transactions) or `Transition.Publish` from a code state; where a copy
  lands on disk is the host's choice, made when the intake agent adopts
  the contract (morris-agents' addepar ADR 0005, item 11).
- A large export never needs to be in memory with a store that uploads
  (Postgres with a blob backend, the wire client), at the price of
  reading the content twice. With the memory and file stores it is
  held once, as those stores hold it anyway.
- A status's artifacts cost nothing beyond the reads it already made.

## Rejected alternatives

- **Agent code returns `put_artifact` operations and the entries.** An
  entry could then name content its commit never stored, or claim
  another size; the runtime would have to recheck everything it now
  computes itself.
- **A run-record field or store operation for publications.** ADR 0024
  item 10 kept the run record unchanged; the entry already is the
  record, and every store would need the change.
- **Reading the whole record for a status's artifacts.** A long model
  run has thousands of entries; a status polled every few seconds must
  not read them all (ADR 0024 item 7).
- **Buffering every publication**, or spooling it to a temporary file.
  The first breaks the streaming rule; the second gives the runtime a
  file-system dependency, and Cloud Run's file system is memory.
- **A plain `io.Reader`.** The digest must be known before the upload
  (ADR 0028's `Upload` takes it), so the content is read twice; a reader
  cannot be.
- **The later of two publications with one name replaces the earlier.**
  A host's download links would change under it, and an earlier copy a
  person already took would no longer match the run's list.

## Not decided here

- Uploads in parts (ADR 0028 item 8), for an export over a platform's
  request cap.
- Large object values (`Env.PutBytes`) and streamed triggers (#53).
- What the standalone host does with a run's publications (a folder
  copy, its report): decided when the intake agent adopts the contract.

## References

- ADR 0004, ADR 0005, ADR 0007, ADR 0008, ADR 0016
- ADR 0024 (items 7, 9 and 10), ADR 0028
- `docs/contract.md`, sections 1 and 2
- Issue #30
