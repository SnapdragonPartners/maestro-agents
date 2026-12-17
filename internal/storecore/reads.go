package storecore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// rlock takes the read lock and checks the store is usable. On success the
// caller must call e.mu.RUnlock.
func (e *Engine) rlock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("store: read not started: %w", err)
	}
	e.mu.RLock()
	if err := e.usable(); err != nil {
		e.mu.RUnlock()
		return err
	}
	return nil
}

// Ownership implements store.Reader.
func (e *Engine) Ownership(ctx context.Context, instance string) (store.Ownership, error) {
	if err := e.rlock(ctx); err != nil {
		return store.Ownership{}, err
	}
	defer e.mu.RUnlock()
	_, f, err := e.readOwnership(instance)
	if err != nil {
		return store.Ownership{}, err
	}
	return e.ownership(instance, f), nil
}

// Claimable implements store.Reader.
func (e *Engine) Claimable(ctx context.Context) ([]store.Claimable, error) {
	if err := e.rlock(ctx); err != nil {
		return nil, err
	}
	defer e.mu.RUnlock()
	names, err := e.b.List("instances")
	if err != nil {
		return nil, fmt.Errorf("store: list instances: %w", err)
	}
	now := e.now()
	var out []store.Claimable
	for _, name := range names {
		instance, ok := decode(name)
		if !ok {
			continue
		}
		_, f, err := e.readOwnership(instance)
		if err != nil {
			return nil, err
		}
		if e.ownership(instance, f).Live(now) {
			continue
		}
		run, ok, err := e.activeRun(name)
		if err != nil {
			return nil, err
		}
		if ok && run.Status == store.StatusRunnable {
			out = append(out, store.Claimable{Instance: instance, Run: run.ID})
		}
	}
	slices.SortFunc(out, func(a, b store.Claimable) int { return strings.Compare(a.Instance, b.Instance) })
	return out, nil
}

// Run implements store.Reader.
func (e *Engine) Run(ctx context.Context, id string) (store.Run, error) {
	if err := e.rlock(ctx); err != nil {
		return store.Run{}, err
	}
	defer e.mu.RUnlock()
	run, ok, err := e.readRun(id)
	if err != nil {
		return store.Run{}, err
	}
	if !ok {
		return store.Run{}, fmt.Errorf("%w: run %q", store.ErrNotFound, id)
	}
	return run, nil
}

// CancelRequest implements store.Reader.
func (e *Engine) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	if _, err := component("run", run); err != nil {
		return store.CancelRequest{}, false, err
	}
	if err := e.rlock(ctx); err != nil {
		return store.CancelRequest{}, false, err
	}
	defer e.mu.RUnlock()
	_, ok, err := e.readRun(run)
	if err != nil {
		return store.CancelRequest{}, false, err
	}
	if !ok {
		return store.CancelRequest{}, false, fmt.Errorf("%w: run %q", store.ErrNotFound, run)
	}
	return e.readCancel(run)
}

// ActiveRun implements store.Reader.
func (e *Engine) ActiveRun(ctx context.Context, instance string) (store.Run, bool, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.Run{}, false, err
	}
	if err := e.rlock(ctx); err != nil {
		return store.Run{}, false, err
	}
	defer e.mu.RUnlock()
	return e.activeRun(inst)
}

// RunByTrigger implements store.Reader.
func (e *Engine) RunByTrigger(ctx context.Context, instance, triggerID string) (store.Run, bool, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.Run{}, false, err
	}
	trig, err := component("trigger", triggerID)
	if err != nil {
		return store.Run{}, false, err
	}
	if err := e.rlock(ctx); err != nil {
		return store.Run{}, false, err
	}
	defer e.mu.RUnlock()
	return e.runForTrigger(inst, trig, triggerID)
}

// Runs page sizes of the memory and file stores: the page a zero limit asks for,
// and the cap on any page (ADR 0024, item 7).
const (
	DefaultRunsLimit = 100
	MaxRunsLimit     = 1000
)

// Runs implements store.Reader. The memory and file stores read every run
// of the instance through its run index and page in memory; a database
// store such as pgstore answers from an index on (instance, created_at, id).
func (e *Engine) Runs(ctx context.Context, instance string, q store.RunQuery) ([]store.Run, bool, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return nil, false, err
	}
	limit, err := runsLimit(q)
	if err != nil {
		return nil, false, err
	}
	if err = e.rlock(ctx); err != nil {
		return nil, false, err
	}
	defer e.mu.RUnlock()
	runs, err := e.instanceRuns(inst)
	if err != nil {
		return nil, false, err
	}
	var after *store.Run
	if q.After != "" {
		run, ok, rerr := e.readRun(q.After)
		switch {
		case rerr != nil:
			return nil, false, rerr
		case !ok:
			return nil, false, fmt.Errorf("%w: run %q", store.ErrNotFound, q.After)
		case run.Instance != instance:
			return nil, false, fmt.Errorf("%w: run %q belongs to instance %q, not %q", store.ErrInvalid, q.After, run.Instance, instance)
		}
		after = &run
	}
	page, more := pageRuns(runs, after, q, limit)
	return page, more, nil
}

// runOrder compares two runs by creation time and then ID, reversed for
// newest first.
func runOrder(newest bool) func(a, b store.Run) int {
	return func(a, b store.Run) int {
		c := a.CreatedAt.Compare(b.CreatedAt)
		if c == 0 {
			c = strings.Compare(a.ID, b.ID)
		}
		if newest {
			return -c
		}
		return c
	}
}

// pageRuns sorts runs in the query's order and returns the page of at most
// limit that follows the run after (nil for the first page), of the runs
// with the query's statuses, and whether more follow. The run after need
// not be among them.
func pageRuns(runs []store.Run, after *store.Run, q store.RunQuery, limit int) ([]store.Run, bool) {
	order := runOrder(q.Newest)
	slices.SortFunc(runs, order)
	if after != nil {
		i, found := slices.BinarySearchFunc(runs, *after, order)
		if found {
			i++
		}
		runs = runs[i:]
	}
	out := make([]store.Run, 0, min(limit, len(runs)))
	for i := range runs {
		if len(q.Status) > 0 && !slices.Contains(q.Status, runs[i].Status) {
			continue
		}
		if len(out) == limit {
			return out, true
		}
		out = append(out, runs[i])
	}
	return out, false
}

// runsLimit checks a runs query and returns its page size: the default
// for zero, capped.
func runsLimit(q store.RunQuery) (int, error) {
	if q.Limit < 0 {
		return 0, fmt.Errorf("%w: negative runs limit %d", store.ErrInvalid, q.Limit)
	}
	for _, st := range q.Status {
		if !st.Valid() {
			return 0, fmt.Errorf("%w: invalid status %q", store.ErrInvalid, st)
		}
	}
	if q.Limit == 0 {
		return DefaultRunsLimit, nil
	}
	return min(q.Limit, MaxRunsLimit), nil
}

// instanceRuns reads every run of the instance through its run index. The
// caller holds mu for reading.
func (e *Engine) instanceRuns(inst string) ([]store.Run, error) {
	names, err := e.b.List(runIndexDir(inst))
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	out := make([]store.Run, 0, len(names))
	for _, name := range names {
		run, ok, err := e.indexedRun(inst, name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, run)
		}
	}
	return out, nil
}

// indexedRun reads the run an entry of the instance's run index names. The
// caller holds mu for reading.
func (e *Engine) indexedRun(inst, name string) (store.Run, bool, error) {
	var idx runIndexFile
	found, err := readJSON(e.b, runIndexDir(inst)+"/"+name, &idx)
	if err != nil || !found {
		return store.Run{}, false, err
	}
	return e.readRun(idx.Run)
}

// Triggers implements store.Reader.
func (e *Engine) Triggers(ctx context.Context, instance string) ([]store.Trigger, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return nil, err
	}
	if err = e.rlock(ctx); err != nil {
		return nil, err
	}
	defer e.mu.RUnlock()
	out, _, err := e.triggers(inst)
	return out, err
}

// seqs lists the sequence numbers in a directory, ascending.
func (e *Engine) seqs(dir string) ([]uint64, error) {
	names, err := e.b.List(dir)
	if err != nil {
		return nil, fmt.Errorf("store: list %s: %w", dir, err)
	}
	var out []uint64
	for _, name := range names {
		if n, ok := parseSeqName(name); ok {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// LatestCheckpoint implements store.Reader.
func (e *Engine) LatestCheckpoint(ctx context.Context, instance string) (store.Checkpoint, bool, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.Checkpoint{}, false, err
	}
	if err = e.rlock(ctx); err != nil {
		return store.Checkpoint{}, false, err
	}
	defer e.mu.RUnlock()
	seqs, err := e.seqs(checkpointDir(inst))
	if err != nil || len(seqs) == 0 {
		return store.Checkpoint{}, false, err
	}
	var c store.Checkpoint
	found, err := readJSON(e.b, checkpointDir(inst)+"/"+seqName(seqs[len(seqs)-1]), &c)
	return c, found, err
}

// Checkpoint implements store.Reader.
func (e *Engine) Checkpoint(ctx context.Context, instance string, seq uint64) (store.Checkpoint, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.Checkpoint{}, err
	}
	if err = e.rlock(ctx); err != nil {
		return store.Checkpoint{}, err
	}
	defer e.mu.RUnlock()
	var c store.Checkpoint
	found, err := readJSON(e.b, checkpointDir(inst)+"/"+seqName(seq), &c)
	if err != nil {
		return store.Checkpoint{}, err
	}
	if !found {
		return store.Checkpoint{}, fmt.Errorf("%w: checkpoint %d of instance %q", store.ErrNotFound, seq, instance)
	}
	return c, nil
}

// Entries implements store.Reader.
func (e *Engine) Entries(ctx context.Context, run string, after uint64) ([]store.Entry, error) {
	var out []store.Entry
	err := e.ScanEntries(ctx, run, after, func(en store.Entry) error {
		out = append(out, en)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readSeqDir reads the sequence-named files in dir with sequence numbers
// greater than after, in order. The caller holds mu for reading.
func readSeqDir[T any](e *Engine, dir string, after uint64) ([]T, error) {
	seqs, err := e.seqs(dir)
	if err != nil {
		return nil, err
	}
	var out []T
	for _, n := range seqs {
		if n <= after {
			continue
		}
		var v T
		found, err := readJSON(e.b, dir+"/"+seqName(n), &v)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, v)
		}
	}
	return out, nil
}

// Artifact implements store.Reader. A digest not linked to the instance
// answers exactly as one never stored (ADR 0024, item 9).
func (e *Engine) Artifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, []byte, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	if !validDigest(digest) {
		return store.ArtifactMeta{}, nil, fmt.Errorf("%w: artifact digest %q is not lowercase hex SHA-256", store.ErrInvalid, digest)
	}
	if err = e.rlock(ctx); err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	defer e.mu.RUnlock()
	_, linked, err := e.b.Read(linkPath(inst, digest))
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: read artifact link: %w", err)
	}
	if !linked {
		return store.ArtifactMeta{}, nil, fmt.Errorf("%w: artifact %s", store.ErrNotFound, digest)
	}
	var meta store.ArtifactMeta
	found, err := readJSON(e.b, artifactMetaPath(digest), &meta)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	if !found {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: corrupt artifact %s: link without metadata", digest)
	}
	content, ok, err := e.b.Read(artifactPath(digest))
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: read artifact %s: %w", digest, err)
	}
	if !ok {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: corrupt artifact %s: metadata without content", digest)
	}
	return meta, content, nil
}

// OpenArtifact implements store.ArtifactOpener (ADR 0028; ADR 0032, item
// 12) with Artifact's rules, streaming the content from a backend that
// is an Opener and checking it against the metadata as it is read, so a
// corrupted file fails the read rather than reaching io.EOF. Artifact
// content is written once and never replaced, so the reader outlives the
// engine's lock.
func (e *Engine) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	inst, err := component("instance", instance)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	if !validDigest(digest) {
		return store.ArtifactMeta{}, nil, fmt.Errorf("%w: artifact digest %q is not lowercase hex SHA-256", store.ErrInvalid, digest)
	}
	op, streams := e.b.(Opener)
	if !streams {
		meta, content, aerr := e.Artifact(ctx, instance, digest)
		if aerr != nil {
			return store.ArtifactMeta{}, nil, aerr
		}
		return meta, digestio.NewReadCloser(io.NopCloser(bytes.NewReader(content)), meta.Digest, meta.Size), nil
	}
	if err = e.rlock(ctx); err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	defer e.mu.RUnlock()
	_, linked, err := e.b.Read(linkPath(inst, digest))
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: read artifact link: %w", err)
	}
	if !linked {
		return store.ArtifactMeta{}, nil, fmt.Errorf("%w: artifact %s", store.ErrNotFound, digest)
	}
	var meta store.ArtifactMeta
	found, err := readJSON(e.b, artifactMetaPath(digest), &meta)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	if !found {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: corrupt artifact %s: link without metadata", digest)
	}
	rc, ok, err := op.Open(artifactPath(digest))
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: open artifact %s: %w", digest, err)
	}
	if !ok {
		return store.ArtifactMeta{}, nil, fmt.Errorf("store: corrupt artifact %s: metadata without content", digest)
	}
	return meta, digestio.NewReadCloser(rc, meta.Digest, meta.Size), nil
}

// Empty reports whether the store holds no run, object, artifact, trigger
// or telemetry record, nor any instance record but an ownership record
// (ADR 0032, item 8): a new store, or one where an instance was claimed
// and nothing committed. Its format markers do not count. It judges by
// listing, so a directory a deletion left empty counts as a record: it
// errs toward not empty.
func (e *Engine) Empty(ctx context.Context) (bool, error) {
	if err := e.rlock(ctx); err != nil {
		return false, err
	}
	defer e.mu.RUnlock()
	for _, dir := range []string{"runs", "objects", "artifacts", "triggers", "telemetry"} {
		names, err := e.b.List(dir)
		if err != nil {
			return false, fmt.Errorf("store: list %s: %w", dir, err)
		}
		if len(names) > 0 {
			return false, nil
		}
	}
	insts, err := e.b.List("instances")
	if err != nil {
		return false, fmt.Errorf("store: list instances: %w", err)
	}
	for _, inst := range insts {
		names, err := e.b.List(instanceDir(inst))
		if err != nil {
			return false, fmt.Errorf("store: list instance %s: %w", inst, err)
		}
		for _, n := range names {
			if instanceDir(inst)+"/"+n != ownershipPath(inst) {
				return false, nil
			}
		}
	}
	return true, nil
}

// Object implements store.Reader.
func (e *Engine) Object(ctx context.Context, namespace, key string) (store.Object, bool, error) {
	path, err := objectPathFor(namespace, key)
	if err != nil {
		return store.Object{}, false, err
	}
	if err = e.rlock(ctx); err != nil {
		return store.Object{}, false, err
	}
	defer e.mu.RUnlock()
	var f objectFile
	found, err := readJSON(e.b, path, &f)
	if err != nil {
		return store.Object{}, false, err
	}
	obj := store.Object{Namespace: namespace, Key: key, Version: f.Version}
	if !found || f.Deleted {
		return obj, false, nil
	}
	obj.JSON, obj.Bytes = f.JSON, f.Bytes
	return obj, true, nil
}

// ListObjects implements store.Reader.
func (e *Engine) ListObjects(ctx context.Context, namespace, prefix string) ([]store.ObjectInfo, error) {
	ns, err := component("namespace", namespace)
	if err != nil {
		return nil, err
	}
	if err = e.rlock(ctx); err != nil {
		return nil, err
	}
	defer e.mu.RUnlock()
	names, err := e.b.List(objectDir(ns))
	if err != nil {
		return nil, fmt.Errorf("store: list namespace %q: %w", namespace, err)
	}
	var out []store.ObjectInfo
	for _, name := range names {
		base, ok := strings.CutSuffix(name, ".json")
		if !ok {
			continue
		}
		key, ok := decode(base)
		if !ok || !strings.HasPrefix(key, prefix) {
			continue
		}
		var f objectFile
		found, err := readJSON(e.b, objectDir(ns)+"/"+name, &f)
		if err != nil {
			return nil, err
		}
		if found && !f.Deleted {
			out = append(out, store.ObjectInfo{Key: key, Version: f.Version})
		}
	}
	slices.SortFunc(out, func(a, b store.ObjectInfo) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}
