package storecore

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

var (
	_ store.RunLister     = (*Engine)(nil)
	_ store.RecordScanner = (*Engine)(nil)
)

// RunsByPrefix implements store.RunLister. It reads the run records of
// every instance with the prefix, one instance at a time, letting go of the
// lock between them, and pages in memory as Runs does.
func (e *Engine) RunsByPrefix(ctx context.Context, prefix string, types []string, q store.RunQuery) ([]store.Run, bool, error) {
	if prefix == "" {
		return nil, false, fmt.Errorf("%w: empty instance prefix", store.ErrInvalid)
	}
	if err := text("instance prefix", prefix); err != nil {
		return nil, false, err
	}
	limit, err := runsLimit(q)
	if err != nil {
		return nil, false, err
	}
	var after *store.Run
	if q.After != "" {
		run, aerr := e.Run(ctx, q.After)
		if aerr != nil {
			return nil, false, aerr
		}
		if !strings.HasPrefix(run.Instance, prefix) {
			return nil, false, fmt.Errorf("%w: run %q belongs to instance %q, outside %q", store.ErrInvalid, q.After, run.Instance, prefix)
		}
		after = &run
	}
	insts, err := e.list(ctx, "instances")
	if err != nil {
		return nil, false, err
	}
	// An ID is encoded byte by byte, so a prefix's encoding is a prefix.
	enc := encode(prefix)
	var runs []store.Run
	for _, inst := range insts {
		if !strings.HasPrefix(inst, enc) {
			continue
		}
		if err = e.rlock(ctx); err != nil {
			return nil, false, err
		}
		rs, rerr := e.instanceRuns(inst)
		e.mu.RUnlock()
		if rerr != nil {
			return nil, false, rerr
		}
		runs = append(runs, rs...)
	}
	page, more := pageRuns(runs, after, q, limit, func(r *store.Run) bool {
		return len(types) == 0 || slices.Contains(types, r.AgentType)
	})
	return page, more, nil
}

// RunIDs implements store.RunLister.
func (e *Engine) RunIDs(ctx context.Context) ([]string, error) {
	names, err := e.list(ctx, "runs")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if id, ok := decode(name); ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// list returns a directory's names under the lock.
func (e *Engine) list(ctx context.Context, dir string) ([]string, error) {
	if err := e.rlock(ctx); err != nil {
		return nil, err
	}
	defer e.mu.RUnlock()
	names, err := e.b.List(dir)
	if err != nil {
		return nil, fmt.Errorf("store: list %s: %w", dir, err)
	}
	return names, nil
}

// ScanEntries implements store.RecordScanner. The record is as it stood
// when its entries were listed: they are only ever added, and never change.
// Each is read under a lock of its own, so a long record holds up no write.
func (e *Engine) ScanEntries(ctx context.Context, run string, after uint64, fn func(store.Entry) error) error {
	enc, err := component("run", run)
	if err != nil {
		return err
	}
	dir := recordDir(enc)
	if err = e.rlock(ctx); err != nil {
		return err
	}
	seqs, err := e.seqs(dir)
	e.mu.RUnlock()
	if err != nil {
		return err
	}
	for _, n := range seqs {
		if n <= after {
			continue
		}
		if err = e.rlock(ctx); err != nil {
			return err
		}
		var v store.Entry
		found, rerr := readJSON(e.b, dir+"/"+seqName(n), &v)
		e.mu.RUnlock()
		if rerr != nil {
			return rerr
		}
		if !found {
			continue
		}
		if err = fn(v); err != nil {
			return err
		}
	}
	return nil
}
