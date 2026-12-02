package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// optional converts a row a query may not find: none is ok false.
func optional[R, T any](row R, err error, what string, conv func(R) T) (T, bool, error) {
	var zero T
	if errors.Is(err, sql.ErrNoRows) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, dbErr(what, err)
	}
	return conv(row), true, nil
}

// convert converts a query's rows; none is nil, as the memory and file
// stores return.
func convert[R, T any](rows []R, conv func(R) T) []T {
	if len(rows) == 0 {
		return nil
	}
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		out = append(out, conv(r))
	}
	return out
}

// Reads are single statements, each its own snapshot, without locks. One
// database serves every read and write, so an owner's reads after its
// claim reflect every earlier commit (ADR 0005, item 5).

// Ownership implements store.Reader. The record and its AsOf are read so
// that no heartbeat can fall between them and pair an old lease expiry
// with a later clock (ADR 0024, item 7): the database clock in the same
// statement, or a test clock before the record, so an intervening
// heartbeat can only make the lease look newer.
func (s *Store) Ownership(ctx context.Context, instance string) (store.Ownership, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Ownership{}, err
	}
	if err := ident("instance", instance); err != nil {
		return store.Ownership{}, err
	}
	var before time.Time
	if s.clock != nil {
		before = s.clock().UTC().Truncate(time.Microsecond)
	}
	row, err := s.q.GetOwnership(ctx, instance)
	if err != nil {
		return store.Ownership{}, dbErr("read ownership", err)
	}
	asOf := row.AsOf.UTC().Truncate(time.Microsecond)
	if s.clock != nil {
		asOf = before
	}
	return ownership(instance, row.Owner, row.Epoch, row.LeaseExpiry, asOf), nil
}

// Claimable implements store.Reader. The clock is read before the runs,
// so a lease renewed meanwhile is never taken for expired.
func (s *Store) Claimable(ctx context.Context) ([]store.Claimable, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, err
	}
	now, err := s.now(ctx, s.q)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Claimable(ctx, now)
	if err != nil {
		return nil, dbErr("read claimable runs", err)
	}
	return convert(rows, func(r pgdb.ClaimableRow) store.Claimable {
		return store.Claimable{Instance: r.Instance, Run: r.ID}
	}), nil
}

// readRun reads a run record, with ok false for none.
func (s *Store) readRun(ctx context.Context, id string) (store.Run, bool, error) {
	r, err := s.q.GetRun(ctx, id)
	return optional(r, err, "read run", toRun)
}

// Run implements store.Reader.
func (s *Store) Run(ctx context.Context, id string) (store.Run, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Run{}, err
	}
	if err := ident("run", id); err != nil {
		return store.Run{}, err
	}
	run, ok, err := s.readRun(ctx, id)
	if err != nil {
		return store.Run{}, err
	}
	if !ok {
		return store.Run{}, fmt.Errorf("%w: run %q", store.ErrNotFound, id)
	}
	return run, nil
}

// CancelRequest implements store.Reader.
func (s *Store) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.CancelRequest{}, false, err
	}
	if err := ident("run", run); err != nil {
		return store.CancelRequest{}, false, err
	}
	if _, ok, err := s.readRun(ctx, run); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("%w: run %q", store.ErrNotFound, run)
		}
		return store.CancelRequest{}, false, err
	}
	c, err := s.q.GetCancel(ctx, run)
	return optional(c, err, "read cancel request", toCancel)
}

// ActiveRun implements store.Reader.
func (s *Store) ActiveRun(ctx context.Context, instance string) (store.Run, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Run{}, false, err
	}
	if err := ident("instance", instance); err != nil {
		return store.Run{}, false, err
	}
	r, err := s.q.ActiveRun(ctx, instance)
	return optional(r, err, "read active run", toRun)
}

// RunByTrigger implements store.Reader, answering from the unique index on
// (instance, trigger_id).
func (s *Store) RunByTrigger(ctx context.Context, instance, triggerID string) (store.Run, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Run{}, false, err
	}
	if err := ident("instance", instance); err != nil {
		return store.Run{}, false, err
	}
	if err := ident("trigger", triggerID); err != nil {
		return store.Run{}, false, err
	}
	r, err := s.q.RunForTrigger(ctx, pgdb.RunForTriggerParams{Instance: instance, TriggerID: triggerID})
	return optional(r, err, "read run for trigger", toRun)
}

// Runs implements store.Reader, answering from the index on (instance,
// created_at, id).
func (s *Store) Runs(ctx context.Context, instance string, q store.RunQuery) ([]store.Run, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, false, err
	}
	if err := ident("instance", instance); err != nil {
		return nil, false, err
	}
	limit, statuses, err := runsQuery(q)
	if err != nil {
		return nil, false, err
	}
	var after store.Run
	if q.After != "" {
		if err = ident("run", q.After); err != nil {
			return nil, false, err
		}
		run, ok, readErr := s.readRun(ctx, q.After)
		if readErr != nil {
			return nil, false, readErr
		}
		if !ok {
			return nil, false, fmt.Errorf("%w: run %q", store.ErrNotFound, q.After)
		}
		if run.Instance != instance {
			return nil, false, fmt.Errorf("%w: run %q belongs to instance %q, not %q", store.ErrInvalid, q.After, run.Instance, instance)
		}
		after = run
	}
	var rows []pgdb.MaestroAgentsRun
	if q.Newest {
		rows, err = s.q.RunsNewest(ctx, pgdb.RunsNewestParams{
			Instance: instance, HasAfter: q.After != "", AfterCreated: after.CreatedAt, AfterID: after.ID,
			Statuses: statuses, PageLimit: i32(limit + 1),
		})
	} else {
		rows, err = s.q.RunsOldest(ctx, pgdb.RunsOldestParams{
			Instance: instance, HasAfter: q.After != "", AfterCreated: after.CreatedAt, AfterID: after.ID,
			Statuses: statuses, PageLimit: i32(limit + 1),
		})
	}
	if err != nil {
		return nil, false, dbErr("read runs", err)
	}
	more := len(rows) > limit
	rows = rows[:min(len(rows), limit)]
	out := make([]store.Run, 0, len(rows))
	for _, r := range rows {
		out = append(out, toRun(r))
	}
	return out, more, nil
}

// runsQuery checks a runs query and returns its page size (the default for
// zero, capped) and its status filter as the query takes it.
func runsQuery(q store.RunQuery) (int, string, error) {
	if q.Limit < 0 {
		return 0, "", fmt.Errorf("%w: negative runs limit %d", store.ErrInvalid, q.Limit)
	}
	statuses := make([]string, 0, len(q.Status))
	for _, st := range q.Status {
		if !st.Valid() {
			return 0, "", fmt.Errorf("%w: invalid status %q", store.ErrInvalid, st)
		}
		statuses = append(statuses, string(st))
	}
	limit := DefaultRunsLimit
	if q.Limit > 0 {
		limit = min(q.Limit, MaxRunsLimit)
	}
	// The five statuses hold no comma.
	return limit, strings.Join(statuses, ","), nil
}

// Triggers implements store.Reader.
func (s *Store) Triggers(ctx context.Context, instance string) ([]store.Trigger, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, err
	}
	if err := ident("instance", instance); err != nil {
		return nil, err
	}
	rows, err := s.q.ListTriggers(ctx, instance)
	if err != nil {
		return nil, dbErr("read triggers", err)
	}
	return convert(rows, toTrigger), nil
}

// LatestCheckpoint implements store.Reader.
func (s *Store) LatestCheckpoint(ctx context.Context, instance string) (store.Checkpoint, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Checkpoint{}, false, err
	}
	if err := ident("instance", instance); err != nil {
		return store.Checkpoint{}, false, err
	}
	c, err := s.q.LatestCheckpoint(ctx, instance)
	return optional(c, err, "read checkpoint", toCheckpoint)
}

// Checkpoint implements store.Reader.
func (s *Store) Checkpoint(ctx context.Context, instance string, n uint64) (store.Checkpoint, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Checkpoint{}, err
	}
	if err := ident("instance", instance); err != nil {
		return store.Checkpoint{}, err
	}
	notFound := fmt.Errorf("%w: checkpoint %d of instance %q", store.ErrNotFound, n, instance)
	if n > math.MaxInt64 {
		return store.Checkpoint{}, notFound
	}
	c, err := s.q.GetCheckpoint(ctx, pgdb.GetCheckpointParams{Instance: instance, Seq: i64(n)})
	if errors.Is(err, sql.ErrNoRows) {
		return store.Checkpoint{}, notFound
	}
	if err != nil {
		return store.Checkpoint{}, dbErr("read checkpoint", err)
	}
	return toCheckpoint(c), nil
}

// Entries implements store.Reader.
func (s *Store) Entries(ctx context.Context, run string, after uint64) ([]store.Entry, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, err
	}
	if err := ident("run", run); err != nil {
		return nil, err
	}
	if after >= math.MaxInt64 {
		return nil, nil
	}
	rows, err := s.q.ListEntries(ctx, pgdb.ListEntriesParams{Run: run, Seq: i64(after)})
	if err != nil {
		return nil, dbErr("read entries", err)
	}
	return convert(rows, func(e pgdb.MaestroAgentsEntry) store.Entry {
		return store.Entry{Run: e.Run, Seq: u64(e.Seq), Step: u64(e.Step), Kind: e.Kind, Payload: raw(e.Payload), At: utc(e.At)}
	}), nil
}

// Artifact implements store.Reader. A digest not linked to the instance
// answers exactly as one never stored (ADR 0024, item 9). The content,
// in its row or a blob backend, is read through [Store.OpenArtifact] and
// checked against its digest and size; to stream it instead, use
// OpenArtifact.
func (s *Store) Artifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, []byte, error) {
	meta, rc, err := s.OpenArtifact(ctx, instance, digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	defer func() { _ = rc.Close() }()
	content, err := io.ReadAll(rc)
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("pgstore: artifact %s: %w", digest, err)
	}
	return meta, content, nil
}

// linkedArtifact reads an artifact's row if its digest is linked to the
// instance.
func (s *Store) linkedArtifact(ctx context.Context, instance, digest string) (pgdb.MaestroAgentsArtifact, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return pgdb.MaestroAgentsArtifact{}, err
	}
	if err := ident("instance", instance); err != nil {
		return pgdb.MaestroAgentsArtifact{}, err
	}
	if !validDigest(digest) {
		return pgdb.MaestroAgentsArtifact{}, fmt.Errorf("%w: artifact digest %q is not lowercase hex SHA-256", store.ErrInvalid, digest)
	}
	a, err := s.q.LinkedArtifact(ctx, pgdb.LinkedArtifactParams{Instance: instance, Digest: digest})
	if errors.Is(err, sql.ErrNoRows) {
		return pgdb.MaestroAgentsArtifact{}, fmt.Errorf("%w: artifact %s", store.ErrNotFound, digest)
	}
	if err != nil {
		return pgdb.MaestroAgentsArtifact{}, dbErr("read artifact", err)
	}
	return a, nil
}

// Object implements store.Reader.
func (s *Store) Object(ctx context.Context, namespace, key string) (store.Object, bool, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return store.Object{}, false, err
	}
	if err := firstErr(ident("namespace", namespace), ident("key", key)); err != nil {
		return store.Object{}, false, err
	}
	obj := store.Object{Namespace: namespace, Key: key}
	row, err := s.q.GetObject(ctx, pgdb.GetObjectParams{Namespace: namespace, Key: key})
	if errors.Is(err, sql.ErrNoRows) {
		return obj, false, nil
	}
	if err != nil {
		return store.Object{}, false, dbErr("read object", err)
	}
	obj.Version = u64(row.Version)
	if row.Deleted {
		return obj, false, nil
	}
	obj.JSON, obj.Bytes = raw(row.Json), row.Bytes
	if obj.JSON == nil && obj.Bytes == nil {
		// The schema allows exactly one of the two, so this is an empty
		// byte value a driver returned as nil.
		obj.Bytes = []byte{}
	}
	return obj, true, nil
}

// ListObjects implements store.Reader. The prefix is matched byte for
// byte, as strings.HasPrefix does.
func (s *Store) ListObjects(ctx context.Context, namespace, prefix string) ([]store.ObjectInfo, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, err
	}
	if err := ident("namespace", namespace); err != nil {
		return nil, err
	}
	rows, err := s.q.ListObjects(ctx, pgdb.ListObjectsParams{Namespace: namespace, Prefix: []byte(prefix)})
	if err != nil {
		return nil, dbErr("list objects", err)
	}
	out := convert(rows, func(r pgdb.ListObjectsRow) store.ObjectInfo {
		return store.ObjectInfo{Key: r.Key, Version: u64(r.Version)}
	})
	// The database orders by key in byte order (COLLATE "C"); sorting
	// again keeps that a property of this code, not only of the schema.
	slices.SortFunc(out, func(a, b store.ObjectInfo) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}
