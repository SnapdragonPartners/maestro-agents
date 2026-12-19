# 0027. The Postgres store

- **Status:** Proposed; amended by ADR-0028, ADR-0034
- **Date:** 2026-11-28

## Context

ADR 0024 item 8 decided that this library builds the Postgres store
(STORE-4, STORE-5), shaped after `maestro-llms`' `bucket/postgres` (its
ADR 0025): migrations embedded and never run by the store, a pinned
`SchemaVersion`, expand-only changes, a static schema of the records
`store.Store` and `store.Telemetry` fix, an optional blob backend for
artifact content, and a schema that keeps purging possible. ADR 0005
item 17 fixed the commit: one transaction that locks the instance's
ownership row before it compares the epoch and writes, with the second
pause point after that lock. Issue #28 builds it.

The human operator decided, on #28:

- consistency with `bucket/postgres` matters because almost every
  consumer uses both, so the public shape matches it closely, not
  necessarily its insides;
- sqlc writes the queries;
- the store comes in two pull requests: this one (the store, artifact
  content in Postgres) and a second (the optional blob backend and the
  wire form's upload), with its own ADR or an amendment to this one;
- the standalone host stays on its memory and file stores;
- timestamps may be kept at microsecond precision.

## Decision

1. **One package, `store/pgstore`, in the root module, importing no
   driver.** Like `bucket/postgres`, it takes a `*sql.DB` the host opens
   (pgx users: `stdlib.OpenDBFromPool`), so the library adds no runtime
   dependency. Its API:
   `New(ctx, db, opts...) (*Store, error)`, `Migrations() fs.FS`,
   `SchemaVersion`, `CheckSchema(ctx, db)`, `*SchemaError` (`Found` 0
   for a missing schema, -1 for a table or column gone at runtime),
   `WithLockTimeout`, the test-only `WithClock` and `WithPauseHook`,
   `MaxIdentifierBytes`, `DefaultRunsLimit` (100) and `MaxRunsLimit`
   (1000). `*Store` is a `store.Store` and a `store.Telemetry`. `Close`
   makes it unusable (`store.ErrUnusable`) and never closes the caller's
   `*sql.DB`. The tests import pgx, which `maestro-llms` already brings
   into the module graph.

2. **Migrations as the bucket's.** Numbered files in golang-migrate's
   naming, embedded; each up file records its version in
   `maestro_agents.schema_version` as its last statement; a test keeps
   `SchemaVersion` equal to the highest file and checks every up has a
   down. `New` and `CheckSchema` refuse a missing or older schema with
   `*SchemaError` and accept a newer one. They also refuse a database
   whose encoding is not UTF8, naming it: every string the store keeps
   is valid UTF-8. Requires PostgreSQL 13 or later.

3. **The schema, `maestro_agents`, beside `bucket` (STORE-5).** Tables:
   `instances` (owner, epoch, lease expiry), `runs`, `cancel_requests`,
   `triggers`, `checkpoints`, `entries`, `artifacts`, `artifact_links`,
   `objects` (a deletion leaves a tombstone row, so versions never
   repeat), `events` and `schema_version`. Three choices keep values
   exact:
   - identifiers are `text COLLATE "C"`, so every ordering (objects by
     key, claimable runs by instance, runs by ID within a creation time)
     is byte order, as `strings.Compare` in the reference stores;
   - raw JSON is `json`, not `jsonb`: `json` keeps the input text
     exactly, which `storetest` checks byte for byte, where `jsonb`
     reorders keys and drops duplicates and whitespace;
   - byte values are `bytea`, NULL distinct from empty.

   A partial unique index keeps one non-terminal run per instance, a
   backstop to the instance lock (item 4). Nothing has a foreign key to
   `instances`, so purging (ADR 0024 item 8) stays deleting by instance
   or run. `artifacts.content` is nullable already, so the blob backend
   adds a table without altering this one; until then the store always
   writes it.

4. **One lock per instance: its `instances` row** (ADR 0005 item 17).
   Every write to an instance's records takes it `FOR UPDATE` first, in
   its own transaction at READ COMMITTED: `Commit`, `Claim`, `Heartbeat`,
   `Release`, `CreateRun`, `EnqueueTrigger`, `RemoveTrigger`, and
   `RequestCancel` (on its run's instance). `Claim`, `CreateRun`,
   `EnqueueTrigger` and `RequestCancel` create the row on first need;
   for `Commit`, `Heartbeat` and `Release` a missing row is
   `ErrOwnership`. A commit reaches the first pause point before it
   begins and the second holding the lock, so a claim waits for it
   (TEST-6). READ COMMITTED suffices: everything a commit's
   preconditions read (the instance's runs, entries, checkpoints, links,
   cancel request, triggers) is written only under that instance's lock,
   so once the lock is granted each later statement sees every earlier
   writer's committed state and nobody changes it until the commit ends.

5. **Records shared across instances: one class, one rule.** Four
   tables can be written by transactions holding different instance
   locks, or none. Each is handled at one place, so no unique-key race
   surfaces as an unclassified error, and no two transactions wait on
   each other in a cycle:
   - **`objects`**: after the instance lock, a commit locks every object
     it touches in sorted (namespace, key) order. A key never written
     first gets a version-0 tombstone (`INSERT ... ON CONFLICT DO
     NOTHING`), which reads exactly as an absent key and which a
     rolled-back commit does not leave behind, so absent keys are
     lockable and two creators of one key serialize. The versions read
     there are the committed versions a `*ConflictError` reports.
   - **`artifacts`**: then the commit inserts each distinct new digest in
     sorted order, `ON CONFLICT DO NOTHING`, with the first valid
     operation's metadata, so the first metadata stored stands. A
     digest's problems (not hex, not its content's, no media type) are
     found before the transaction and reported at its own operation, in
     operation order, as the reference engine reports them.
   - **`runs.id`**: `CreateRun` holds only its own instance's lock, so
     two instances may race for one unused run ID. The insert is `ON
     CONFLICT DO NOTHING`; under the instance lock only the run ID can
     have been taken, so zero rows is `ErrInvalid` (after a read
     confirms it; unexplained, the error is indeterminate).
   - **`events`**: `AppendEvents` takes no lock and inserts a batch in
     sorted (run, seq) order, so overlapping batches cannot deadlock;
     the first event with an identity stays.

   Every transaction takes at most one instance lock, then object locks
   and artifact inserts each in one global order, so no cycle exists.
   Tests run each case concurrently, and fail with a detected deadlock
   when the sorting is removed.

6. **The reference engine's semantics, statement by statement.** The
   operations apply in order inside the transaction, so each
   precondition sees the commit's earlier operations (ADR 0005 item 13),
   with the engine's rules and error classes: object versions as the
   commit has left them, entry and checkpoint sequences next with no
   gap, a run update fenced to the instance's own run with its version
   (a conflict reporting the committed version), terminal staying
   terminal, artifacts stored once and linked to the committing
   instance, entries and run changes stamped with the commit's time,
   each never earlier than its record's latest. Definite errors are
   decided before `COMMIT` and roll back. Any database error is returned
   unclassified, so `store.IsDefinite` calls it indeterminate; a failed
   `COMMIT` may have landed. The store is never poisoned: ADR 0005 item
   14 protects the file store's journal and in-memory leases, and here
   the database is authoritative, so after an indeterminate failure the
   next read is fresh.

7. **The store's clock is the database's**, read with
   `clock_timestamp()` after the instance lock is granted (as the
   bucket, so a long wait never yields a stale time). Leases are durable
   in the `instances` row, unlike the file store's (ADR 0005 item 16),
   which `storetest` allows. Timestamps are kept at microsecond
   precision, the database's; with `WithClock`, the store truncates its
   test clock to microseconds so what it returns is what it stored.

8. **Limits.** A string holding NUL, which `text` cannot hold, is
   `ErrInvalid`. Identifiers (instance, run, trigger, owner, namespace,
   object key) are at most `MaxIdentifierBytes` (1024), keeping every
   index key under Postgres's index-row limit; the reference stores are
   tighter (240 encoded bytes), so anything they hold this store holds.
   A sequence, step or record sequence beyond a signed 64-bit integer is
   `ErrInvalid`; a larger expected version is simply a conflict. A
   lookup of a value no record can hold answers without asking the
   database. `ListObjects` matches its prefix byte for byte, part of a
   multibyte character included.

9. **sqlc generates the queries** as `database/sql` code into
   `store/pgstore/internal/pgdb` (committed), from the migrations and
   `store/pgstore/queries/*.sql`; nullable JSON maps to `[]byte`, so the
   generated code imports nothing outside the standard library.
   Statements sqlc cannot express (`SET LOCAL lock_timeout`, the schema
   and encoding checks) are hand-written. `make sqlc` regenerates, and
   `make lint` runs `sqlc diff`, so drift fails; sqlc is pinned in the
   Makefile and CI (v1.31.1).

10. **Tests run against a real server when one is named.** As the
    bucket's: `MAESTRO_AGENTS_POSTGRES_DSN` (a role that may create
    databases) enables them in `make test`, each run creating and
    dropping its own databases; without it they skip, and
    `MAESTRO_AGENTS_POSTGRES_REQUIRED`, set in CI, makes a missing DSN
    fail. CI runs a `postgres:17` service container. `storetest` runs in
    full (TEST-5, TEST-6, telemetry, durability over a new `Store` on the
    same database), beside the migration, schema, concurrency and
    exactness tests of this package.

### Amendments

- **ADR 0005, item 17:** the Postgres store is built, no longer
  deferred: its commit is the one transaction item 17 specifies, the
  instance's ownership row locked `FOR UPDATE` before the epoch is
  compared, with the second pause point after that select (item 4).
- **ADR 0024, item 8:** "following `maestro-llms`' `bucket/postgres`
  (its ADR 0025) exactly" is read as item 1 states: the public shape and
  the migration discipline match, the queries are sqlc's (item 9).
- **STORE-5 (docs/requirements.md):** "pgx as the driver" is the host's
  choice and the tests' (item 1); the library imports no driver. "The
  standalone host applies both sets of migrations" is deferred: the
  standalone host stays on its memory and file stores, and a
  `store.kind` of `postgres` (a driver and applying migrations) is
  future work with its own issue.
- **ADR 0006 and the `store` package's documentation:** a store may
  keep its timestamps at microsecond precision. `storetest`'s 1 ns
  clock advances become 1 µs, so a store that keeps microseconds passes;
  its oversized-identifier case uses a 64 KiB key, which is oversized
  for any store, where it used a key oversized only by the reference
  stores' limit (the contract sets no limit of its own).
- **ADR 0006, items 1 and 11, and ADR 0016, item 8:** the reference
  stores are three, and all three implement `store.Telemetry`:
  `store/pgstore` joins `store/memstore` and `store/filestore`, without
  the shared engine (`internal/storecore`), which stays the memory and
  file stores'. It accepts the pause hook, and its TEST-6 pass is
  evidence of fencing, as the file store's is.

## Consequences

- A host on Postgres opens a `*sql.DB` with its driver, applies
  `Migrations()` with its own tool and credentials, and calls `New`.
  Any number of hosts and processes may share one database.
- Morris serves this store through `store/storehttp` (ADR 0026) in its
  web service; nothing in the wire form changes.
- A release that raises `SchemaVersion` opens its notes with "Database
  migration required" (ADR 0024 item 8, now a durable rule in
  CLAUDE.md).
- The library gains a build tool (sqlc) for contributors who change the
  store's queries, and no runtime dependency.

## Rejected alternatives

- **SERIALIZABLE with retries.** It would also be correct, but retries
  would hide inside the store and every write would pay for predicate
  locks; one explicit lock per instance states the serialization
  HOST-6 asks for.
- **Advisory locks per instance.** A row lock lives in the same
  transaction as the writes and needs no key hashing; the ownership row
  already exists to hold the fence.
- **`jsonb`.** It changes the bytes a caller stored.
- **Timestamps as integer nanoseconds.** Exact, but unreadable in SQL
  and unlike every other Postgres schema a host runs; microseconds lose
  nothing a lease or a record's order needs.
- **pgx's own API with sqlc's pgx output.** It would tie the library to
  one driver and diverge from the bucket's `*sql.DB`.
- **A nested module.** The package adds no runtime dependency, so it
  needs no separate `go.mod`.

## Not decided here

- The optional blob backend for artifact content: its interface, upload
  pins, the per-digest coordination with commits, the sweep, and the
  wire form's upload (ADR 0026's reserved extension): #28's second pull
  request, with its own ADR or an amendment to this one.
- A standalone `store.kind` of `postgres`.
- Purging an instance's records (ADR 0024 item 8).

## References

- ADRs [0005](0005-storage-one-fenced-commit.md) (items 13, 14, 16, 17),
  [0006](0006-store-interface.md),
  [0024](0024-the-external-contract.md) (item 8),
  [0026](0026-the-store-wire-form.md)
- `maestro-llms` ADR 0025 and `bucket/postgres`
- Issue #28; STORE-4, STORE-5, HOST-6, TEST-5, TEST-6
- [docs/contract.md](../contract.md), section 3
