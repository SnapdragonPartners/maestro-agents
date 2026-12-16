# 0028. Artifact content in a blob backend, and streamed uploads

- **Status:** Proposed; amended by ADR-0029, ADR-0032
- **Date:** 2026-11-29

## Context

ADR 0024 item 8 decided that the Postgres store may keep artifact
content outside Postgres, in an optional blob backend the host provides
(Morris: Cloud Storage), and left the mechanism to #28 under four
guarantees:

1. nothing reads content except through a committed link, so ADR
   0005's one fenced commit still decides what exists;
2. no confirmed link ever points at missing content;
3. content written for a commit that never lands can be found and
   removed;
4. no writer without the instance's lease can make content reachable.

ADR 0026 item 3 reserved an upload ahead of the commit (a
`put_artifact` with no part) and left its shape to #28: a fenced upload
through the handler, or a signed URL. ADR 0027 built the store with
content in Postgres and left the blob backend to this, #28's second
pull request. A sketch in issue #28's comment (reviewed in PR #36) pinned
an upload first and then wrote the content to the digest's own key.

The human operator decided, on #28's second part:

- **Never require a whole artifact in memory.** Content that happens to
  fit may be buffered; no path may need it to. Morris has had a worker
  unable to hold a PDF in a Cloud Run instance's memory.
- **Stay aligned with Morris and maestro-cms.** Morris ADR 0052 already
  streams large uploads into Cloud Storage: each part streamed to a key
  never used before, hashed while it streams, deleted if it does not
  match, made reachable only by a database record written under a lock
  that also checks the object is still there, and a sweep that lists the
  prefix only that design writes and deletes what the database does not
  account for. maestro-cms's `store.ObjectStore` and `store.Lister` are
  the object-store shapes Morris implements.
- **The upload is a fenced, streamed PUT through the handler**, not a
  signed URL.
- **Uploads in several requests (parts) are not built now.** No agent
  generates artifacts above a platform's request cap (Cloud Run's 32 MiB)
  today; it is not ruled out.

## Decision

1. **Two optional store interfaces, in `store`.** `store.Uploader`
   (`Uploads() bool`, `Upload(ctx, fence, digest, size, io.Reader)`)
   accepts content ahead of the commit that links it, streamed; a store
   may implement it and have uploads off. `store.ArtifactOpener`
   (`OpenArtifact(ctx, instance, digest)`, returning the metadata and an
   `io.ReadCloser`) streams a linked artifact, with `Reader.Artifact`'s
   rules, its reader failing instead of reaching `io.EOF` when the
   content does not match the metadata. A caller finds both by type
   assertion, as it finds `store.Telemetry`. `Reader.Artifact` stays and
   buffers.

2. **`store.Artifact` gains `Uploaded`.** A `put_artifact` with
   `Uploaded` carries no content (`Op.Validate` refuses one that does):
   the committing instance uploaded it ahead. The runtime never sets
   it; the wire client does. A store that accepts no uploads refuses it
   with `ErrInvalid`; the memory and file stores refuse it explicitly,
   so the empty content's digest cannot pass their digest check with no
   content. The handler is generic over `store.Store`, so the flag has
   to be on the store's own type.
   - **As built (#30, [ADR 0029](0029-published-artifacts.md)):** the
     runtime sets `Uploaded` too, for a publication `Env.Publish`
     uploaded under the activation's fence; the wire client still sets
     it for content it uploaded.

3. **An upload is proof of possession, needed for every new link made
   without content.** A commit links a digest to its instance only from
   content the store verified for that instance: content in the commit
   (checked against its digest, as always) or the instance's own upload.
   An `Uploaded` operation needs the committing instance's upload even
   when the digest is already stored for another instance, so naming a
   digest never links, and so never reads, another instance's artifact
   (ADR 0024 item 9). When the digest is already stored, the upload
   streams the content only through the digest check and stores nothing.

4. **The Postgres store's blob backend is `pgstore.Blobs`**, with
   maestro-cms's shapes: `Put(ctx, key, io.Reader)` (overwrites; an
   error when reading fails), `Get(ctx, key) (io.ReadCloser, error)`,
   `Delete`, `Exists`, and `List(ctx, prefix, fn)` with
   `pgstore.BlobInfo{Key, Size, Created}`, absent keys answering
   `pgstore.ErrBlobNotFound`. `pgstore.WithBlobs(b, prefix)` turns it
   on; the store writes only under `prefix`, which nothing else may
   write under. The store chooses every key, `<prefix><digest>/<128
   random bits in hex>`, writes each once and never reuses one, and
   verifies content against its digest and size while streaming it in
   and out, so a backend needs neither write-once semantics nor
   integrity checks of its own. `store/pgstore/blobtest` checks a host's
   backend (`Run`) and provides one in memory (`Memory`).

5. **Write, then record, under one lock per digest.** Migration 000002
   (schema version 2, expand-only) adds `artifacts.blob_key`, with a
   check that content is in exactly one place, row or backend; the
   `artifact_pins` table (digest, instance, blob key or NULL for a proof
   only, size, time); and `blob_tombstones`. Every step below that
   decides what exists holds `pg_advisory_xact_lock` on the digest's
   first 8 bytes, a lock that exists whether or not any row does; lock
   order is instance row, objects in sorted order, digests in sorted
   order.
   - **Upload:** check the fence (before any byte is stored); stream the
     content through the digest and size check to a fresh key (or to
     nothing, when the digest is stored: a proof); delete the object and
     answer `ErrInvalid` on a mismatch; then, in one transaction, the
     instance row `FOR SHARE` and the fence again, the digest's lock,
     and for a written key: no tombstone for it and the object present
     (`Exists`), else nothing is recorded and the upload is indeterminate
     (upload again); then upsert the instance's pin. An object left by a
     failure after it was written is named by nothing, and the sweep
     removes it. A failure whose outcome is unknown never deletes the
     object, since its pin may have landed.
   - **Commit:** content the commit carries for a digest not yet stored
     is uploaded first, for the caller. In the commit's transaction, each
     new digest under its lock: proof (item 3) or a put_artifact
     conflict; a new row names its pin's object; the instance's pin is
     spent. Without a blob backend the commit is unchanged: content in
     the row, no pins, no digest locks.
   - **Sweep** (`Store.Sweep(ctx, grace)`, scheduled by the host): pins
     older than `grace` are removed, a digest at a time under its lock;
     then every object under the prefix that was written more than
     `grace` ago and that no row and no pin names gets a tombstone,
     committed under the digest's lock; then each tombstoned object is
     deleted, its absence confirmed, and its tombstone removed. A failed
     delete leaves the tombstone for the next sweep.
   - **Why this holds guarantee 2.** A pin is recorded only after its
     object is verified and, under the digest's lock, seen present with
     no tombstone; a sweep tombstones a key only under the same lock and
     only when nothing names it, and only then sends a delete. So once
     a pin names a key, no sweep will ever delete it, and a delete still
     in flight (its context cancelled, its connection lost, landing
     whenever it lands) can only remove an object that was tombstoned
     first, which no pin can then name. Keys are never reused, so a late
     delete never meets a newer object. A commit links only under a pin
     (or an existing row) under the lock. The only remote calls made
     while a digest's lock is held are `Exists` reads; no lock is held
     across a delete. `grace` protects only work in progress: it must
     exceed the longest time from an upload to the commit linking it, and
     the time an upload takes to record its object; correctness does not
     depend on the backend's clock agreeing with the database's.

6. **`ADR 0005 item 3`'s exception: `put_artifact` can conflict, in a
   store with uploads only.** Its precondition is the instance's proof
   (item 3); a missing one is a `*store.ConflictError` of kind
   `put_artifact`, definite and kept by the wire. Whoever holds the
   content retries: the Postgres store's `Commit` for content the caller
   gave it, the wire client for content it uploaded, each uploading
   again, three attempts in all. Only a caller that set `Uploaded`
   itself sees the conflict, and the runtime never does; if it ever
   does, it treats it as a store failure, as it treats any conflict that
   is not an object's.
   - **As built (#30, [ADR 0029](0029-published-artifacts.md)):** the
     runtime now sees this conflict, for a publication it uploaded whose
     proof is gone by the commit. It does not retry: the activation ends
     with a store failure, and the step re-runs on the next activation,
     uploading again (ADR 0029 item 2).

7. **The wire form (ADR 0026) gains the upload, a streamed download and
   a healthz flag.**
   - `PUT /v1/instances/{instance}/artifacts/{digest}?owner=&epoch=`,
     body `application/octet-stream` of exactly `Content-Length` bytes
     (required), streamed into `store.Uploader.Upload`, at most
     `HandlerOptions.MaxUploadBytes` (default 1 GiB; a platform in front
     may cap a request lower; 413 beyond), authorized as
     `Call{Op: OpUploadArtifact, Instance, Fence}`, answering
     `{"applied": true}`; a store that accepts no uploads answers
     `invalid`.
   - A commit's `put_artifact` with `"uploaded": true` has no part and
     may travel in an `application/json` commit; one without the flag
     still needs its part, and content never travels in the JSON.
   - The artifact read streams from a store that is a
     `store.ArtifactOpener`, `Content-Length` from the metadata; a
     mismatch found mid-stream aborts the response, which the client
     sees as an error, never as the artifact.
   - healthz reports `"artifact_upload": true` (`Health.ArtifactUpload`)
     when the store accepts uploads. Clients ignore unknown fields, so
     there is no wire version.
   - The client is a `store.Uploader` and a `store.ArtifactOpener`. Its
     `Commit` uploads every artifact at or above
     `ClientOptions.UploadThreshold` (default 1 MiB; negative never),
     each digest once, when healthz says the server uploads (read once
     and cached; a failed read uploads nothing and asks again next
     commit), and sends them flagged; smaller artifacts travel in parts
     as before.
     - **As built (#30, [ADR 0029](0029-published-artifacts.md)):** the
       client's `Uploads()`, which the runtime asks before holding a
       publication in memory, answers true, uncached, when the healthz
       read fails, so `Env.Publish` uploads and the server's failure
       ends the activation instead of the content being held whole;
       only the server's answer that it takes none is false. `Commit`,
       whose content is already in memory, keeps the rule above. The
       client caches only a healthy server's answer (`store: "ok"`),
       and a handler in front of another server whose healthz did not
       answer reports its store `unavailable` (503) without
       `artifact_upload`, so no client behind it caches a guess. The
       client's `Upload` sends nothing until healthz has said the server
       takes uploads (unanswered: `ErrUnavailable`, indeterminate), so
       an `ErrInvalid` from the server always refuses that upload, and
       the runtime fails the run on it rather than uploading again.

8. **Parts can be added later without changing any of this.** An upload
   in several requests (for an artifact above a platform's request cap)
   would be its own routes beside the PUT, under
   `.../artifacts/{digest}/uploads/`: begin, put each part to its own
   fresh key, complete. The whole digest is carried across parts as the
   SHA-256 state (`encoding.BinaryMarshaler`) stored with each part, so
   parts arrive in order and nothing is read back; completion composes
   the parts in the backend (maestro-cms's `Composer` shape, an optional
   `Blobs` capability) into a fresh key, which it records as a pin
   exactly as item 5 does. The schema, pins, tombstones, sweep and
   `Uploaded` stay as they are.

### Amendments

- **ADR 0005, item 3:** `put_artifact` has one precondition, in a store
  that accepts uploads only: the committing instance's proof of
  possession (item 3), its conflict handled by whoever holds the content
  (item 6). Without uploads, it still has none and never conflicts.
- **ADR 0006:** the store interface gains two optional interfaces,
  `store.Uploader` and `store.ArtifactOpener`, beside `store.Telemetry`;
  `store.Store` is unchanged.
- **ADR 0024, item 8:** the blob backend's mechanism is decided (items 3
  to 6), keeping its four guarantees; "content that was never linked is
  decided by the blob backend's design": the sweep removes it. Item 18's
  gap list: the blob backend is built.
- **ADR 0026, item 3:** the reserved extension is the fenced, streamed
  PUT (item 7); a `put_artifact` with no part is accepted when flagged
  `uploaded`, and an `application/json` commit may carry one; the
  artifact read streams from a store that can. Its limitation "every
  artifact passes through the handler's memory" holds now only for
  artifacts that travel in a commit's parts, below the client's upload
  threshold.
- **ADR 0026, item 6:** "The client never retries" gains one exception:
  a commit whose `put_artifact` conflicts on content the client uploaded
  itself is uploaded again and resent, three attempts in all (item 6).
  Every other error, indeterminate ones included, still goes back to the
  host unretried, and the host's reread-before-retry stays the one retry
  logic for them.
- **ADR 0027, "Not decided here":** the blob backend and the wire form's
  upload are decided here; `SchemaVersion` is 2.

## Consequences

- Morris passes `pgstore.WithBlobs` a small adapter over its maestro-cms
  GCS object store, checked with `blobtest.Run`, schedules `Sweep`, and
  applies migration 000002 before deploying the release ("Database
  migration required").
- Artifacts above the client's threshold travel in their own streamed
  requests, so neither Morris's web service nor its worker's client
  needs one in memory beyond what produced it. The runtime still builds
  its own artifacts (manifests, configurations, transcripts) in memory.
- An `Authorizer` that switches on `Call.Op` sees a new value,
  `OpUploadArtifact`, fenced like a commit.
- Stores with and without a backend may share a database: content in a
  row stays there and either reads it; a store without a backend reading
  content in a backend fails with an error saying so.

## Rejected alternatives

- **A signed URL to the backend.** The bytes would skip the handler,
  but Cloud Storage's signed URLs can require an MD5 or CRC32C, not a
  SHA-256, so the store could not verify what landed without reading it
  back, and the client would hold a write bearer for the bucket; Morris
  ADR 0052 rejected direct-to-bucket uploads for the same reasons.
- **Pin first, then write to the digest's own key** (the issue's
  sketch). The backend would have to be write-once and never let a
  failed or mismatched stream become visible under a content address;
  a fresh key makes either harmless.
- **Holding the digest's lock across the sweep's delete** instead of
  tombstones. A delete still in flight after its transaction ends (a
  cancelled context, a lost connection) could land after an upload
  recorded the object.
- **Linking an already-stored digest without proof.** Knowing a digest
  would then be enough to read another instance's artifact.
- **`io.Reader` content throughout the runtime** (`store.Artifact`,
  `Reader.Artifact`). It would change every store and every agent for
  artifacts the runtime builds in memory anyway; the optional interfaces
  stream where the size comes from.

## Not decided here

- Uploads in parts (item 8), when an artifact needs one.
- Large object values (`Env.PutBytes`, such as a PDF, and the standalone
  host's `FileTrigger.Read`): still `[]byte` in the runtime and inside a
  commit's JSON, so still bounded by memory and a request's cap. Its own
  issue: large byte values by reference to streamed content.
- Purging an instance's records (ADR 0024 item 8); it must take each
  digest's lock and account for proof pins and tombstones.

## References

- ADRs [0005](0005-storage-one-fenced-commit.md) (item 3),
  [0006](0006-store-interface.md),
  [0024](0024-the-external-contract.md) (items 8, 9 and 18),
  [0026](0026-the-store-wire-form.md) (item 3),
  [0027](0027-the-postgres-store.md)
- Morris ADR 0052 (large uploads in parts through Morris) and
  `internal/upload/parts.go`; maestro-cms `store/store.go`
- Issue #28 and its comment; STORE-4, STORE-5
- [docs/contract.md](../contract.md), section 3
