# Plan: #28, the Postgres store (PR A of two)

Temporary review artifact, removed before push; its decisions go to a new
ADR 0027 and to doc comments. Issue #28; ADR 0024 item 8; STORE-4,
STORE-5, HOST-6.

## Decided with the human operator

1. **Consistent with `maestro-llms`' `bucket/postgres`** (its ADR 0025),
   since almost every consumer uses both: same public shape, close enough
   that nothing confuses a consumer, not necessarily identical inside.
2. **Two PRs in sequence.** PR A (this plan): the store, artifact content
   kept in Postgres, ADR 0027. PR B: the optional blob backend (upload
   pins, per-digest advisory lock, sweep; the design ADR 0024 item 8 and
   the #28 issue comment sketch) and the `storehttp` upload route that
   names instance and fence; its own ADR (or an amendment to 0027) and a
   second, expand-only migration.
3. **sqlc for queries**, generating `database/sql` code, so the package
   takes a `*sql.DB` and imports no driver, exactly like the bucket.
   STORE-5's "pgx as the driver" is satisfied by the host's choice (pgx
   via `stdlib.OpenDBFromPool`) and by our tests; the library imports
   none.
4. **The standalone host is unchanged**: memory and file stores. Postgres
   is a host's choice through the library (local or remote makes no
   difference); a standalone `store.kind: "postgres"` (a real driver and
   applying migrations) is not in #28. STORE-5's "the standalone host
   applies both sets of migrations" is recorded in ADR 0027 as deferred,
   with an issue if the operator wants one.
5. **Timestamps at microsecond precision.** `timestamptz` keeps
   microseconds. `store` documents that a store may keep its timestamps at
   microsecond precision; `storetest`'s two 1 ns clock advances
   (`cancel.go`, `cases.go`) become 1 µs. The reference stores are
   unaffected.

## Public API: package `store/pgstore`

```go
const SchemaVersion = 1
func Migrations() fs.FS                     // embedded migrations/*.sql, golang-migrate names
func CheckSchema(ctx, db *sql.DB) error     // *SchemaError when missing or older; newer accepted
type SchemaError struct{ Cause error; Required, Found int } // Found 0 missing, -1 vanished at runtime
func New(ctx, db *sql.DB, opts ...Option) (*Store, error)  // checks the schema first
func WithClock(func() time.Time) Option     // test only: replaces the database clock
func WithPauseHook(store.PauseHook) Option  // test only (ADR 0005 item 6)
func WithLockTimeout(time.Duration) Option  // SET LOCAL lock_timeout per transaction; default none (ctx bounds)
const DefaultRunsLimit = 100; const MaxRunsLimit = 1000
```

`*Store` is a `store.Store` and a `store.Telemetry`. `Close` marks the
store closed (`ErrUnusable` after) and never closes the caller's `*sql.DB`
(bucket: the caller owns the pool). There is no poisoned state: the
database is authoritative, so after an indeterminate failure the next
read is fresh and the store stays usable (unlike the file store, ADR 0005
item 14, whose poisoning protects its in-memory leases and journal).

Server requirements: PostgreSQL 13+, database encoding UTF8 (`New` and
`CheckSchema` refuse another `server_encoding` with an error naming it).

## Schema (migration 000001_init, schema `maestro_agents`)

Its own schema beside `bucket` (STORE-5). Every identifier column is
`text COLLATE "C"`, so ordering is byte order, as `strings.Compare` in the
reference stores. Raw JSON is `json`, not `jsonb`: `json` keeps the input
text exactly, which `storetest` checks byte for byte; `jsonb` reorders and
deduplicates. Byte values are `bytea`, NULL distinct from empty.

- `instances(instance PK, owner NOT NULL DEFAULT '', epoch bigint, lease_expiry timestamptz NULL)`
- `runs(id PK, instance, agent_type, agent_version, trigger_id, trigger_kind, status CHECK in the five, reason_code, reason_budget, trigger json, consumed json, version bigint, created_at, updated_at)`;
  `UNIQUE (instance, trigger_id)`; partial `UNIQUE (instance) WHERE status IN ('runnable','waiting')`
  (the one-non-terminal-run rule as a backstop to the lock); index `(instance, created_at, id)` for `Runs`
  and `(status) WHERE status = 'runnable'` for `Claimable`
- `cancel_requests(run PK REFERENCES runs, cause CHECK in the three, requested_at)`
- `triggers(instance, id, seq bigint, kind, payload json, enqueued_at)`, PK `(instance, id)`, `UNIQUE (instance, seq)`
- `checkpoints(instance, seq, scope_kind, scope_id, state json, record_seq, format)`, PK `(instance, seq)`
- `entries(run REFERENCES runs, seq, step, kind, payload json, at)`, PK `(run, seq)`
- `artifacts(digest PK CHECK 64 lowercase hex, media_type, size bigint, content bytea NULL)`:
  content nullable now so PR B's backend adds a table without altering this one; PR A always writes it
  (`CHECK` none yet: PR B's ADR says what NULL means)
- `artifact_links(instance, digest REFERENCES artifacts)`, PK `(instance, digest)`
- `objects(namespace, key, version bigint, json json, bytes bytea, deleted bool)`, PK `(namespace, key)`;
  a deletion leaves a tombstone row, so versions never repeat
- `events(run, seq, at, kind, payload json)`, PK `(run, seq)`; no FK (the reference stores accept events for any run)
- `schema_version(version PK, applied_at)`; the up file's last statement inserts its version

No foreign key to `instances`: purging (ADR 0024 item 8) stays a matter of
deleting by instance or run. The down file drops the schema.

## Fencing and serialization (HOST-6, ADR 0005, ADR 0027's core)

**One lock per instance: its `instances` row, `SELECT ... FOR UPDATE`.**
Every write to an instance's records takes it first, in its own
transaction at READ COMMITTED: `Commit`, `Claim`, `Heartbeat`, `Release`,
`CreateRun`, `EnqueueTrigger`, `RemoveTrigger`, and `RequestCancel` (on its
run's instance, read first; the run's instance never changes). The row is
created on first need (`INSERT ... ON CONFLICT DO NOTHING`, then the
locking select), except by `Commit`, `Heartbeat` and `Release`, for which a
missing row is `ErrOwnership`.

Why READ COMMITTED suffices: every record a commit's preconditions read
(the instance's runs, entries, checkpoints, links, cancel request, queued
triggers) is written only under that instance's lock, so once the lock is
granted each later statement (a fresh snapshot per statement) sees every
earlier writer's committed state, and no one else changes it until we
commit. Objects are shared across instances and get their own row locks
(below). Run status changes only in a fenced commit, so `CreateRun`'s busy
check under the lock is exact; the partial unique index is a backstop.

**Commit order:** validate (outside any transaction, as `checkCommit`);
pause `before-commit`; `BEGIN`; optional `SET LOCAL lock_timeout`; lock
the instance row; pause `after-ownership-read` (holding the lock, so a
claim blocks: TEST-6's second interleaving); compare owner and epoch
(`ErrOwnership`); read the clock (below); **lock every object the commit
touches, in sorted (namespace, key) order**; apply the operations in
order; `COMMIT`.

**Object locks without deadlock.** For each touched key, sorted:
`INSERT (namespace, key, version 0, deleted true) ON CONFLICT DO NOTHING`
then `SELECT version, deleted ... FOR UPDATE`. A version-0 tombstone reads
exactly as a key never written (absent, version 0), and a rolled-back
commit leaves none, so absent keys are lockable too and two creators of
one key serialize instead of racing to a unique violation. Every
transaction takes at most one instance lock, then object locks in one
global order, so no cycle exists. The versions read here are the
committed versions a `*ConflictError` reports as `Current` (never one only
the commit's own earlier operations wrote, as the engine's
`committedVersion`).

**Records shared across instances: one class, one rule.** The instance
lock serializes everything keyed by an instance or its runs. Exactly four
tables can be written by transactions holding *different* instance locks
(or none), and each is handled at one place, the commit's (or call's)
lock phase, so no unique-key race ever surfaces as an unclassified error
and no two transactions wait on each other in a cycle:

| Table | Written by | Handling |
|---|---|---|
| `objects` | commits on any instance sharing a namespace | sorted lock phase above |
| `artifacts` | commits on any instance storing one digest | sorted lock phase below |
| `runs` (its `id` key) | `CreateRun` on any instance | insert `ON CONFLICT DO NOTHING`; zero rows then means the ID is in use (`ErrInvalid`) |
| `events` | `AppendEvents`, unfenced, no lock | rows inserted in sorted `(run, seq)` order, `ON CONFLICT DO NOTHING` |

The `instances` row itself is one row per transaction, so its first-need
insert never waits in a cycle.

- **Artifacts.** After the object locks, the commit inserts each distinct
  digest its `put_artifact` operations name, in sorted digest order, with
  the metadata and content of the first operation (in operation order)
  naming it, `ON CONFLICT DO NOTHING`, so the first metadata stored, in
  this commit or an earlier one, stands as in the engine. Each digest's
  validity (lowercase hex, matching its content, a media type) is
  computed before the transaction; an invalid one is skipped by the lock
  phase and fails at its own operation in operation order, so the error
  reported is the engine's. Two commits on different instances storing
  new artifacts A and B in opposite operation order therefore both insert
  A first: one waits for the other and then finds A present, never a
  deadlock. The link rows are keyed by the committing instance, under its
  lock. The insert is the same statement a re-store makes, so a digest
  already stored costs a no-op insert, never a lock wait on a committed
  row.
- **Run IDs across instances.** `CreateRun` holds only its own instance's
  lock, so two instances creating the same unused run ID both pass the
  existence check. The insert is `ON CONFLICT DO NOTHING` (it waits for
  the other inserter to commit or abort); zero rows inserted means a
  unique key was taken: under the instance lock `(instance, trigger_id)`
  and the one-active-run index cannot have been, so it is the run ID, and
  `CreateRun` returns `ErrInvalid` (re-reading the row to confirm; if no
  row explains it, the error is indeterminate). The same handling covers
  a run ID taken by a committed run, so the earlier existence read is an
  optimization only.
- **Events.** `AppendEvents` validates every event, sorts the batch by
  `(run, seq)` and inserts in that order, so two overlapping batches in
  different orders cannot deadlock; the first event written with an
  identity stays.

**Operations** apply as SQL statements in the transaction, so each
precondition sees the commit's earlier operations (ADR 0005 item 13), with
the engine's exact rules and error classes: `put_object`/`delete_object`
compare against the version as updated so far in this commit (tracked in
Go from the lock read); `append_entry` and `put_checkpoint` require the
sequence absent and its predecessor present (conflict otherwise);
`update_run` checks instance ownership of the run (`ErrInvalid`), status
validity, terminal-stays-terminal, and the version (conflict, `Current`
the committed version cached from the run's first read in the commit);
`put_artifact` verifies the digest and media type, inserts the artifact
`ON CONFLICT DO NOTHING` (first metadata stands) and the link the same
way; `release` clears owner and lease, keeping the epoch. A commit that
changes nothing still takes the lock and checks the fence.

**Errors.** Definite errors (`ErrOwnership`, `ErrInvalid`, `*ConflictError`
and the control plane's) are decided before `COMMIT` and roll back. Any
database error is returned wrapped and not classified, so `IsDefinite`
calls it indeterminate, which is always safe; a failed `COMMIT` in
particular may have landed. A missing table or column maps to
`*SchemaError` (Found -1), as the bucket's `schemaErr`.

## Clock

The store's clock is the database's: `SELECT clock_timestamp()` as its own
statement after the instance lock is granted (bucket: a long lock wait
never yields a stale time), used for lease expiry, `AsOf`, `CreatedAt`,
`UpdatedAt`, `EnqueuedAt`, `RequestedAt` and entries' `At` (with the
engine's never-earlier-than-the-previous rules). Reads that return
`AsOf` (`Ownership`) and `Claimable` read it in the same statement's
snapshot. `WithClock` replaces it for `storetest`. Leases are durable in
the row (the suite accepts a store that keeps leases across a reopen).

## Reads

Single statements (a consistent snapshot each), no locks: `Ownership`
(absent: no owner, epoch 0), `Claimable` (runnable runs whose instance has
no owner or an expired lease, ordered by instance), `Run`,
`CancelRequest`, `ActiveRun`, `Runs` (keyset on `(created_at, id)` from the
`After` run, which must exist (`ErrNotFound`) and be the instance's
(`ErrInvalid`); status filter as `status = ANY(string_to_array($n, ','))`
because sqlc's `database/sql` output would otherwise need `pq.Array`;
`LIMIT limit+1` for `more`), `Triggers`, `LatestCheckpoint`, `Checkpoint`,
`Entries`, `Artifact` (join on the link: no link answers `ErrNotFound`),
`Object`, `ListObjects` (`starts_with(key, $2)`, non-deleted, ordered by
key). The fresh-read rule of ADR 0005 item 5 holds trivially: one
database, read-your-writes.

## Validation and limits

The engine's validation, applied identically (shared where it is already
public: `store.Op.Validate`, `store.ValidJSON`), plus what Postgres needs:

- a string containing NUL (`\x00`), which `text` cannot hold, is
  `ErrInvalid`;
- identifiers (instance, run, trigger, owner, namespace, object key) are
  limited to 1024 bytes (`ErrInvalid`), keeping every btree key under
  Postgres's ~2.7 KB index-row limit; the reference stores are tighter
  (240 encoded bytes), so anything they hold this one holds;
- a sequence, step, record sequence or format beyond `bigint`
  (`math.MaxInt64`) is `ErrInvalid`; an expected version beyond it is
  simply a conflict.

## sqlc

`store/pgstore/sqlc.yaml`: engine postgresql, schema
`migrations/*.up.sql`, queries `queries/*.sql`, output
`store/pgstore/internal/pgdb` (generated, committed, `sql_package:
database/sql`). Statements sqlc cannot express (the per-transaction
`SET LOCAL lock_timeout`) stay hand-written. `make sqlc` regenerates;
`make lint` runs `sqlc diff` (fails on drift); `make deps` installs sqlc at
a pinned version (v1.31.1), pinned in CI too.

## Tests

Following the bucket: Postgres tests run in `make test` when
`MAESTRO_AGENTS_POSTGRES_DSN` names a role that may create databases, skip
otherwise; `MAESTRO_AGENTS_POSTGRES_REQUIRED` (set in CI) turns a missing
DSN into a failure. CI adds a `postgres:17` service container. `TestMain`
creates a database, applies the up migrations as a host's tool would,
drops it afterwards. pgx (`jackc/pgx/v5/stdlib`) is a test-only import;
it is already in the module graph through `maestro-llms`.

- `storetest.Run` (TEST-5, TEST-6, telemetry, durability via `Reopen` = a
  new `Store` over the same database); `Open` truncates every table (the
  suite's subtests are sequential).
- `SchemaVersion` equals the highest migration number; every up has a
  down; up-down-up round trip; `CheckSchema`/`New` on an empty database
  (Found 0), an older version, a newer one (accepted), a non-UTF8 database
  if creatable (`TEMPLATE template0 ENCODING SQL_ASCII`).
- Real concurrency beyond the pause hook, one test per row of the shared
  tables above: commits on two instances cross-writing the same objects
  in opposite operation order, and storing the same two new artifacts in
  opposite operation order (no deadlock; every outcome nil or an object
  conflict; both instances linked to both artifacts); concurrent
  creators of one absent key (one wins, the other conflicts with
  `Current` = 1); concurrent `CreateRun` on one instance with different
  triggers (exactly one created, the others `ErrInstanceBusy`) and on two
  instances with the same run ID (exactly one created, the other
  `ErrInvalid`); overlapping `AppendEvents` batches in opposite orders
  (no error, each identity stored once).
- Exactness: JSON bytes, empty versus null bytes, NUL refused, limits,
  `bigint` bounds, byte ordering of keys and instances with non-ASCII.

## Docs in PR A

ADR 0027 (Proposed), README index row; ADR 0024 status line and item 18
(#28 part A built); `docs/contract.md` (the Postgres store's shape);
CLAUDE.md (layout, bullet, Makefile targets, and the durable rule: a
release raising `SchemaVersion` opens its notes with "Database migration
required"); the carried-over semicolon fix in CLAUDE.md's ADR 0026 bullet
(buggrit f-ca7578); `store` doc on microsecond timestamps.

## Not in PR A

The blob backend and the upload route (PR B); standalone Postgres;
releasing (v0.4.0 after PR B).

## Questions for review

1. Is one row lock per instance plus sorted object locks at READ
   COMMITTED sound for every interleaving `store.Store` allows, or should
   commits run at SERIALIZABLE with retry instead?
2. The version-0 tombstone for lock acquisition: any read or listing that
   could tell it from a never-written key?
3. Anything in the reference engine's semantics this plan misses?
