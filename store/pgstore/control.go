package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// lockOrCreate locks an instance's ownership row, creating it first if the
// instance has none. Every write to an instance's records holds this lock
// (ADR 0027).
func lockOrCreate(ctx context.Context, q *pgdb.Queries, instance string) (pgdb.LockInstanceRow, error) {
	if err := q.EnsureInstance(ctx, instance); err != nil {
		return pgdb.LockInstanceRow{}, dbErr("create instance row", err)
	}
	row, err := q.LockInstance(ctx, instance)
	if err != nil {
		return row, dbErr("lock instance", err)
	}
	return row, nil
}

// lockFenced locks an instance's ownership row and checks the fence. An
// instance with no row has no owner.
func lockFenced(ctx context.Context, q *pgdb.Queries, f store.Fence) (pgdb.LockInstanceRow, error) {
	row, err := q.LockInstance(ctx, f.Instance)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return row, dbErr("lock instance", err)
	}
	if !fenceMatches(row.Owner, row.Epoch, f) {
		return row, errOwnership(f, row.Owner, row.Epoch)
	}
	return row, nil
}

func ownership(instance, owner string, epoch int64, lease sql.NullTime, asOf time.Time) store.Ownership {
	o := store.Ownership{Instance: instance, Owner: owner, Epoch: u64(epoch), AsOf: asOf}
	if owner != "" && lease.Valid {
		o.LeaseExpiry = utc(lease.Time)
	}
	return o
}

// Claim implements store.ControlPlane.
func (s *Store) Claim(ctx context.Context, instance, owner string, lease time.Duration) (store.Ownership, error) {
	if err := s.begin(ctx, "claim"); err != nil {
		return store.Ownership{}, err
	}
	if owner == "" || lease <= 0 {
		return store.Ownership{}, fmt.Errorf("%w: a claim needs an owner and a positive lease", store.ErrInvalid)
	}
	if err := firstErr(ident("instance", instance), ident("owner", owner)); err != nil {
		return store.Ownership{}, err
	}
	var out store.Ownership
	err := s.inTx(ctx, func(q *pgdb.Queries) error {
		cur, err := lockOrCreate(ctx, q, instance)
		if err != nil {
			return err
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		if ownership(instance, cur.Owner, cur.Epoch, cur.LeaseExpiry, now).Live(now) {
			return fmt.Errorf("%w: instance %q", store.ErrNotClaimable, instance)
		}
		exp := expiry(now, lease)
		if err := q.SetOwner(ctx, pgdb.SetOwnerParams{
			Instance: instance, Owner: owner, Epoch: cur.Epoch + 1, LeaseExpiry: nullTime(exp),
		}); err != nil {
			return dbErr("claim", err)
		}
		out = store.Ownership{Instance: instance, Owner: owner, Epoch: u64(cur.Epoch + 1), LeaseExpiry: exp, AsOf: now}
		return nil
	})
	if err != nil {
		return store.Ownership{}, err
	}
	return out, nil
}

// Heartbeat implements store.ControlPlane.
func (s *Store) Heartbeat(ctx context.Context, f store.Fence, lease time.Duration) (store.Ownership, *store.CancelRequest, error) {
	if err := s.begin(ctx, "heartbeat"); err != nil {
		return store.Ownership{}, nil, err
	}
	if lease <= 0 {
		return store.Ownership{}, nil, fmt.Errorf("%w: a heartbeat needs a positive lease", store.ErrInvalid)
	}
	if err := ident("instance", f.Instance); err != nil {
		return store.Ownership{}, nil, err
	}
	var out store.Ownership
	var req *store.CancelRequest
	err := s.inTx(ctx, func(q *pgdb.Queries) error {
		cur, err := lockFenced(ctx, q, f)
		if err != nil {
			return err
		}
		run, err := q.ActiveRun(ctx, f.Instance)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return dbErr("read active run", err)
		default:
			c, cancelErr := q.GetCancel(ctx, run.ID)
			switch {
			case errors.Is(cancelErr, sql.ErrNoRows):
			case cancelErr != nil:
				return dbErr("read cancel request", cancelErr)
			default:
				r := toCancel(c)
				req = &r
			}
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		exp := expiry(now, lease)
		if err := q.SetOwner(ctx, pgdb.SetOwnerParams{
			Instance: f.Instance, Owner: cur.Owner, Epoch: cur.Epoch, LeaseExpiry: nullTime(exp),
		}); err != nil {
			return dbErr("heartbeat", err)
		}
		out = store.Ownership{Instance: f.Instance, Owner: cur.Owner, Epoch: u64(cur.Epoch), LeaseExpiry: exp, AsOf: now}
		return nil
	})
	if err != nil {
		return store.Ownership{}, nil, err
	}
	return out, req, nil
}

// Release implements store.ControlPlane.
func (s *Store) Release(ctx context.Context, f store.Fence) error {
	if err := s.begin(ctx, "release"); err != nil {
		return err
	}
	if err := ident("instance", f.Instance); err != nil {
		return err
	}
	return s.inTx(ctx, func(q *pgdb.Queries) error {
		cur, err := lockFenced(ctx, q, f)
		if err != nil {
			return err
		}
		if err := q.SetOwner(ctx, pgdb.SetOwnerParams{Instance: f.Instance, Epoch: cur.Epoch}); err != nil {
			return dbErr("release", err)
		}
		return nil
	})
}

// RequestCancel implements store.ControlPlane. It locks the run's
// instance, so it is serialized with the run's commits.
func (s *Store) RequestCancel(ctx context.Context, run string, cause store.CancelCause) (store.CancelRequest, bool, error) {
	if err := s.begin(ctx, "cancel request"); err != nil {
		return store.CancelRequest{}, false, err
	}
	if err := ident("run", run); err != nil {
		return store.CancelRequest{}, false, err
	}
	if !cause.Valid() {
		return store.CancelRequest{}, false, fmt.Errorf("%w: cancel cause %q", store.ErrInvalid, cause)
	}
	// A run's instance never changes, so it is read before the lock.
	r, readErr := s.q.GetRun(ctx, run)
	if errors.Is(readErr, sql.ErrNoRows) {
		return store.CancelRequest{}, false, fmt.Errorf("%w: run %q", store.ErrNotFound, run)
	}
	if readErr != nil {
		return store.CancelRequest{}, false, dbErr("read run", readErr)
	}
	var out store.CancelRequest
	var recorded bool
	err := s.inTx(ctx, func(q *pgdb.Queries) error {
		if _, err := lockOrCreate(ctx, q, r.Instance); err != nil {
			return err
		}
		existing, err := q.GetCancel(ctx, run)
		if err == nil {
			out, recorded = toCancel(existing), true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return dbErr("read cancel request", err)
		}
		cur, err := q.GetRun(ctx, run)
		if err != nil {
			return dbErr("read run", err)
		}
		if store.Status(cur.Status).Terminal() {
			return nil
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		if err := q.InsertCancel(ctx, pgdb.InsertCancelParams{Run: run, Cause: string(cause), RequestedAt: now}); err != nil {
			return dbErr("record cancel request", err)
		}
		out, recorded = store.CancelRequest{Run: run, Cause: cause, RequestedAt: now}, true
		return nil
	})
	if err != nil {
		return store.CancelRequest{}, false, err
	}
	return out, recorded, nil
}

// EnqueueTrigger implements store.ControlPlane.
func (s *Store) EnqueueTrigger(ctx context.Context, t store.Trigger) (store.Trigger, error) {
	if err := s.begin(ctx, "enqueue"); err != nil {
		return store.Trigger{}, err
	}
	if err := firstErr(ident("instance", t.Instance), ident("trigger", t.ID), text("trigger kind", t.Kind),
		rawJSON("trigger payload", t.Payload)); err != nil {
		return store.Trigger{}, err
	}
	var out store.Trigger
	err := s.inTx(ctx, func(q *pgdb.Queries) error {
		if _, err := lockOrCreate(ctx, q, t.Instance); err != nil {
			return err
		}
		existing, err := q.GetTrigger(ctx, pgdb.GetTriggerParams{Instance: t.Instance, ID: t.ID})
		if err == nil {
			out = toTrigger(existing)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return dbErr("read trigger", err)
		}
		last, err := q.MaxTriggerSeq(ctx, t.Instance)
		if err != nil {
			return dbErr("read trigger sequence", err)
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		out = t
		out.Seq, out.EnqueuedAt = u64(last+1), now
		if err := q.InsertTrigger(ctx, pgdb.InsertTriggerParams{
			Instance: t.Instance, ID: t.ID, Seq: last + 1, Kind: t.Kind, Payload: t.Payload, EnqueuedAt: now,
		}); err != nil {
			return dbErr("enqueue trigger", err)
		}
		return nil
	})
	if err != nil {
		return store.Trigger{}, err
	}
	return out, nil
}

// RemoveTrigger implements store.ControlPlane.
func (s *Store) RemoveTrigger(ctx context.Context, instance, id string) error {
	if err := s.begin(ctx, "remove"); err != nil {
		return err
	}
	if err := ident("instance", instance); err != nil {
		return err
	}
	if !holdable(id) {
		return nil // never queued
	}
	return s.inTx(ctx, func(q *pgdb.Queries) error {
		_, err := q.LockInstance(ctx, instance)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // an instance with no row has no triggers
		}
		if err != nil {
			return dbErr("lock instance", err)
		}
		if err := q.DeleteTrigger(ctx, pgdb.DeleteTriggerParams{Instance: instance, ID: id}); err != nil {
			return dbErr("remove trigger", err)
		}
		return nil
	})
}

// CreateRun implements store.ControlPlane.
func (s *Store) CreateRun(ctx context.Context, r store.Run) (store.Run, bool, error) {
	if err := s.begin(ctx, "create run"); err != nil {
		return store.Run{}, false, err
	}
	if err := firstErr(ident("instance", r.Instance), ident("trigger", r.TriggerID)); err != nil {
		return store.Run{}, false, err
	}
	var out store.Run
	var created bool
	err := s.inTx(ctx, func(q *pgdb.Queries) error {
		if _, err := lockOrCreate(ctx, q, r.Instance); err != nil {
			return err
		}
		// The trigger lookup comes first: an existing run is returned
		// whatever r's other fields say, so they are validated only for a
		// new record.
		existing, err := q.RunForTrigger(ctx, pgdb.RunForTriggerParams{Instance: r.Instance, TriggerID: r.TriggerID})
		if err == nil {
			out = toRun(existing)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return dbErr("read run for trigger", err)
		}
		if err = validNewRun(r); err != nil {
			return err
		}
		if err = checkNewRun(ctx, q, r); err != nil {
			return err
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		n, err := q.InsertRun(ctx, pgdb.InsertRunParams{
			ID: r.ID, Instance: r.Instance, AgentType: r.AgentType, AgentVersion: r.AgentVersion,
			TriggerID: r.TriggerID, TriggerKind: r.TriggerKind, Trigger: r.Trigger, Consumed: r.Consumed, CreatedAt: now,
		})
		if err != nil {
			return dbErr("create run", err)
		}
		if n == 0 {
			// Under the instance lock neither (instance, trigger) nor the
			// instance's active run can have been taken, so another
			// instance took the run ID meanwhile (ADR 0027).
			return runIDTaken(ctx, q, r.ID)
		}
		r.Status, r.Reason, r.Version, r.CreatedAt, r.UpdatedAt = store.StatusRunnable, store.Reason{}, 1, now, now
		out, created = r, true
		return nil
	})
	if err != nil {
		return store.Run{}, false, err
	}
	return out, created, nil
}

// validNewRun checks the fields of a run record about to be created.
func validNewRun(r store.Run) error {
	if err := ident("run", r.ID); err != nil {
		return err
	}
	if r.AgentType == "" {
		return fmt.Errorf("%w: run %q has no agent type", store.ErrInvalid, r.ID)
	}
	return firstErr(text("agent type", r.AgentType), text("agent version", r.AgentVersion),
		text("trigger kind", r.TriggerKind), rawJSON("trigger payload", r.Trigger), rawJSON("consumed budgets", r.Consumed))
}

// checkNewRun refuses a run ID in use and a busy instance. The caller
// holds the instance lock.
func checkNewRun(ctx context.Context, q *pgdb.Queries, r store.Run) error {
	_, err := q.GetRun(ctx, r.ID)
	if err == nil {
		return fmt.Errorf("%w: run ID %q is already in use", store.ErrInvalid, r.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return dbErr("read run", err)
	}
	active, err := q.ActiveRun(ctx, r.Instance)
	if err == nil {
		return fmt.Errorf("%w: instance %q has run %q", store.ErrInstanceBusy, r.Instance, active.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return dbErr("read active run", err)
	}
	return nil
}

// runIDTaken confirms that a run insert that inserted nothing lost the run
// ID, returning ErrInvalid; anything else is unexplained, so
// indeterminate.
func runIDTaken(ctx context.Context, q *pgdb.Queries, id string) error {
	_, err := q.GetRun(ctx, id)
	if err == nil {
		return fmt.Errorf("%w: run ID %q is already in use", store.ErrInvalid, id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("pgstore: run %q was not created and no record explains it", id)
	}
	return dbErr("read run", err)
}
