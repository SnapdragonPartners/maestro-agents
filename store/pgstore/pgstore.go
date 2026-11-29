// Package pgstore is the Postgres reference store: a [store.Store] and
// [store.Telemetry] over PostgreSQL 13+ (STORE-4, STORE-5; ADR 0024, item
// 8; ADR 0027), shaped like maestro-llms' bucket/postgres, which shares its
// database in its own schema.
//
// The package imports no database driver: pass a *sql.DB (pgx users:
// stdlib.OpenDBFromPool). It never runs DDL: apply [Migrations] with your
// own migration tool. [New] fails with [*SchemaError] when the schema is
// behind. The store's records live in the maestro_agents schema, which
// holds only the records store.Store and store.Telemetry fix: an agent's
// own data is JSON or bytes inside them, so a new agent never changes the
// schema.
//
// Fencing (HOST-6): every write to an instance's records takes the
// instance's ownership row FOR UPDATE first, so a commit checks the fence
// and applies its operations with no claim able to commit in between.
// Objects, shared across instances, are locked in sorted order after it,
// and new artifacts inserted in sorted order, so no two commits wait on
// each other in a cycle. Timestamps come from the database clock, read
// after the lock is granted, and are kept at microsecond precision.
//
// Artifact content is kept in Postgres unless the store has a blob backend
// ([WithBlobs], ADR 0028): then it lives in the host's object store (Morris:
// Cloud Storage), streamed in through [Store.Upload] and out through
// [Store.OpenArtifact], so no caller needs a whole artifact in memory, and
// the host runs [Store.Sweep] to remove uploads no commit linked. Each new
// link needs proof that the instance holds the content: the content in the
// commit, or the instance's own upload.
//
// Identifiers (instances, runs, triggers, owners, namespaces, object keys)
// are non-empty valid UTF-8 without NUL, at most [MaxIdentifierBytes]
// bytes; text fields are valid UTF-8 without NUL; sequence numbers fit a
// signed 64-bit integer. Anything else is [store.ErrInvalid].
package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// MaxIdentifierBytes bounds an identifier, keeping every index key below
// Postgres's index-row limit. The memory and file stores are tighter, so any
// identifier they hold this store holds.
const MaxIdentifierBytes = 1024

// Runs page sizes: the page a zero limit asks for, and the cap on any page
// (ADR 0024, item 7), the memory and file stores' values.
const (
	DefaultRunsLimit = 100
	MaxRunsLimit     = 1000
)

// Option configures a Store.
type Option func(*Store)

// WithClock replaces the database clock, for tests (storetest advances a
// manual clock to expire leases). Production code never sets it.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.clock = now } }

// WithPauseHook sets the test-only pause hook (ADR 0005, item 6).
// Production code never sets one.
func WithPauseHook(h store.PauseHook) Option { return func(s *Store) { s.pause = h } }

// WithLockTimeout bounds every lock wait of the store's transactions
// (SET LOCAL lock_timeout). The default, zero, waits as long as the
// caller's context allows.
func WithLockTimeout(d time.Duration) Option { return func(s *Store) { s.lockTimeout = d } }

// Store is the Postgres store. It is safe for concurrent use, and any
// number of Stores across processes may share one database.
type Store struct {
	blobs       Blobs
	db          *sql.DB
	q           *pgdb.Queries
	clock       func() time.Time
	pause       store.PauseHook
	log         *slog.Logger
	prefix      string
	lockTimeout time.Duration
	closed      atomic.Bool
}

var (
	_ store.Store     = (*Store)(nil)
	_ store.Telemetry = (*Store)(nil)
)

// New returns a store over db. It checks the schema first ([CheckSchema])
// and returns [*SchemaError] when it is missing or older than
// [SchemaVersion], so a missed migration fails at startup. The caller owns
// db: [Store.Close] does not close it.
func New(ctx context.Context, db *sql.DB, opts ...Option) (*Store, error) {
	if db == nil {
		return nil, errors.New("pgstore: nil *sql.DB")
	}
	s := &Store{db: db, q: pgdb.New(db)}
	for _, o := range opts {
		o(s)
	}
	if s.lockTimeout < 0 {
		return nil, fmt.Errorf("pgstore: negative lock timeout %v", s.lockTimeout)
	}
	if s.blobs != nil && s.prefix == "" {
		return nil, errors.New("pgstore: WithBlobs needs a non-empty prefix")
	}
	if err := CheckSchema(ctx, db); err != nil {
		return nil, err
	}
	return s, nil
}

// Close implements store.Store: every later call returns
// [store.ErrUnusable]. It does not close the *sql.DB.
func (s *Store) Close() error {
	s.closed.Store(true)
	return nil
}

// begin checks the store is usable and the context live before a call.
func (s *Store) begin(ctx context.Context, what string) error {
	if s.closed.Load() {
		return fmt.Errorf("%w: store closed", store.ErrUnusable)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("pgstore: %s not started: %w", what, err)
	}
	return nil
}

// inTx runs fn in a READ COMMITTED transaction. fn's error rolls back and
// is returned as is; a nil error commits. A failed COMMIT may have landed,
// so its error is left unclassified (indeterminate).
func (s *Store) inTx(ctx context.Context, fn func(q *pgdb.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return dbErr("begin", err)
	}
	defer func() { _ = tx.Rollback() }()
	if s.lockTimeout > 0 {
		// SET LOCAL takes no bind parameters; the value is an integer we
		// format.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", max(s.lockTimeout.Milliseconds(), 1))); err != nil {
			return dbErr("set lock_timeout", err)
		}
	}
	if err := fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return dbErr("commit, outcome indeterminate", err)
	}
	return nil
}

// now reads the store's clock: the database's, unless a test replaced it,
// at microsecond precision, the precision the database keeps.
func (s *Store) now(ctx context.Context, q *pgdb.Queries) (time.Time, error) {
	if s.clock != nil {
		return s.clock().UTC().Truncate(time.Microsecond), nil
	}
	t, err := q.Clock(ctx)
	if err != nil {
		return time.Time{}, dbErr("read the clock", err)
	}
	return t.UTC().Truncate(time.Microsecond), nil
}

// expiry is a lease's end at the precision the database keeps.
func expiry(now time.Time, lease time.Duration) time.Time {
	return now.Add(lease).Truncate(time.Microsecond)
}

// text refuses a string the store cannot keep as written: invalid UTF-8,
// which encoding/json would change, or a NUL, which Postgres text cannot
// hold.
func text(what, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s is not valid UTF-8", store.ErrInvalid, what)
	}
	if strings.IndexByte(s, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL", store.ErrInvalid, what)
	}
	return nil
}

// ident refuses an identifier the store cannot hold: empty, not text, or
// longer than MaxIdentifierBytes.
func ident(what, s string) error {
	if s == "" {
		return fmt.Errorf("%w: empty %s", store.ErrInvalid, what)
	}
	if err := text(what, s); err != nil {
		return err
	}
	if len(s) > MaxIdentifierBytes {
		return fmt.Errorf("%w: %s too long (%d bytes, limit %d)", store.ErrInvalid, what, len(s), MaxIdentifierBytes)
	}
	return nil
}

// holdable reports whether s could have been stored as an identifier, so a
// lookup of one that could not is answered without asking the database
// (which refuses NUL and invalid UTF-8 in a parameter).
func holdable(s string) bool { return ident("", s) == nil }

// rawJSON refuses a raw JSON value the store cannot keep as written.
func rawJSON(what string, raw json.RawMessage) error {
	if err := store.ValidJSON(raw); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// checkSeq refuses a sequence number beyond the database's signed 64-bit
// integers.
func checkSeq(what string, n uint64) error {
	if n > math.MaxInt64 {
		return fmt.Errorf("%w: %s %d exceeds %d", store.ErrInvalid, what, n, int64(math.MaxInt64))
	}
	return nil
}

// u64 converts a stored number, which the schema keeps non-negative, to
// the store's type.
func u64(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// i64 converts a number to the database's type. Every caller has checked
// it (checkSeq) or compares it, so the clamp is never reached by a value
// that is stored.
func i64(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// i32 converts a page size, at most MaxRunsLimit+1, to the query's type.
func i32(n int) int32 {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// raw converts a nullable column to a raw JSON value, nil for NULL.
func raw(b []byte) json.RawMessage {
	if b == nil {
		return nil
	}
	return json.RawMessage(b)
}

// utc returns a time read from the database in UTC, as the reference
// stores return theirs.
func utc(t time.Time) time.Time { return t.UTC() }

func toRun(r pgdb.MaestroAgentsRun) store.Run {
	return store.Run{
		ID: r.ID, Instance: r.Instance, AgentType: r.AgentType, AgentVersion: r.AgentVersion,
		TriggerID: r.TriggerID, TriggerKind: r.TriggerKind, Status: store.Status(r.Status),
		Reason:  store.Reason{Code: r.ReasonCode, Budget: r.ReasonBudget},
		Trigger: raw(r.Trigger), Consumed: raw(r.Consumed), Version: u64(r.Version),
		CreatedAt: utc(r.CreatedAt), UpdatedAt: utc(r.UpdatedAt),
	}
}

func toTrigger(t pgdb.MaestroAgentsTrigger) store.Trigger {
	return store.Trigger{
		Instance: t.Instance, ID: t.ID, Kind: t.Kind, Payload: raw(t.Payload),
		Seq: u64(t.Seq), EnqueuedAt: utc(t.EnqueuedAt),
	}
}

func toCheckpoint(c pgdb.MaestroAgentsCheckpoint) store.Checkpoint {
	return store.Checkpoint{
		Instance: c.Instance, Seq: u64(c.Seq), Scope: store.Scope{Kind: store.ScopeKind(c.ScopeKind), ID: c.ScopeID},
		State: raw(c.State), RecordSeq: u64(c.RecordSeq), Format: int(c.Format),
	}
}

func toCancel(c pgdb.MaestroAgentsCancelRequest) store.CancelRequest {
	return store.CancelRequest{Run: c.Run, Cause: store.CancelCause(c.Cause), RequestedAt: utc(c.RequestedAt)}
}

func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

// fenceMatches reports whether an ownership row names the fence.
func fenceMatches(owner string, epoch int64, f store.Fence) bool {
	return owner != "" && owner == f.Owner && epoch >= 0 && u64(epoch) == f.Epoch
}

func errOwnership(f store.Fence, owner string, epoch int64) error {
	return fmt.Errorf("%w: instance %q is owned by %q at epoch %d, fence names %q at epoch %d",
		store.ErrOwnership, f.Instance, owner, epoch, f.Owner, f.Epoch)
}
