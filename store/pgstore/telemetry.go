package pgstore

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// AppendEvents implements store.Telemetry (ADR 0016, item 8). Telemetry is
// not fenced and takes no instance lock. The batch is inserted in sorted
// (run, seq) order, so two overlapping batches never wait on each other in
// a cycle (ADR 0027); the first event written with an identity is kept.
func (s *Store) AppendEvents(ctx context.Context, events []store.Event) error {
	if err := s.begin(ctx, "append events"); err != nil {
		return err
	}
	for i := range events {
		ev := &events[i]
		if err := ident("event run", ev.Run); err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
		if ev.Seq == 0 {
			return fmt.Errorf("event %d: %w: sequence numbers start at 1", i, store.ErrInvalid)
		}
		if err := checkSeq("event sequence", ev.Seq); err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
		if err := firstErr(text("event kind", ev.Kind), rawJSON("event payload", ev.Payload)); err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
	}
	if len(events) == 0 {
		return nil
	}
	// Sort a copy by identity; a stable sort keeps the first of repeated
	// identities first, so it is the one kept.
	sorted := slices.Clone(events)
	slices.SortStableFunc(sorted, func(a, b store.Event) int {
		return cmp.Or(cmp.Compare(a.Run, b.Run), cmp.Compare(a.Seq, b.Seq))
	})
	return s.inTx(ctx, func(q *pgdb.Queries) error {
		for _, ev := range sorted {
			if err := q.InsertEvent(ctx, pgdb.InsertEventParams{
				Run: ev.Run, Seq: i64(ev.Seq), At: ev.At.UTC(), Kind: ev.Kind, Payload: ev.Payload,
			}); err != nil {
				return dbErr("append event", err)
			}
		}
		return nil
	})
}

// Events implements store.Telemetry.
func (s *Store) Events(ctx context.Context, run string, after uint64) ([]store.Event, error) {
	if err := s.begin(ctx, "read"); err != nil {
		return nil, err
	}
	if err := ident("run", run); err != nil {
		return nil, err
	}
	if after >= math.MaxInt64 {
		return nil, nil
	}
	rows, err := s.q.ListEvents(ctx, pgdb.ListEventsParams{Run: run, Seq: i64(after)})
	if err != nil {
		return nil, dbErr("read events", err)
	}
	return convert(rows, func(e pgdb.MaestroAgentsEvent) store.Event {
		return store.Event{Run: e.Run, Seq: u64(e.Seq), At: utc(e.At), Kind: e.Kind, Payload: raw(e.Payload)}
	}), nil
}
