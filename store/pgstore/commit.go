package pgstore

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// maxCommitAttempts bounds a commit's attempts when a sweep removes the
// pin of content it uploaded for the caller (ADR 0028).
const maxCommitAttempts = 3

// Commit implements store.Committer (ADR 0005, item 1; ADR 0027).
//
// In one transaction: lock the instance's ownership row, check the fence,
// lock every object the commit touches in sorted order, insert every new
// artifact in sorted digest order, then apply the operations in order,
// each precondition seeing the commit's earlier operations.
//
// With a blob backend (ADR 0028), content the commit carries for a digest
// not yet stored is uploaded first ([Store.Upload]), and each new
// artifact's row names the object its pin recorded, under the digest's
// lock. A pin a sweep removed meanwhile is a put_artifact conflict, which
// Commit answers by uploading again and retrying, so its caller sees it
// only for an uploaded operation ([store.Artifact.Uploaded]), whose
// content it does not hold.
func (s *Store) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	if err := s.begin(ctx, "commit"); err != nil {
		return err
	}
	if err := checkCommit(f, ops); err != nil {
		return err
	}
	if s.blobs == nil {
		return s.commitOnce(ctx, f, ops)
	}
	for attempt := 1; ; attempt++ {
		if err := s.uploadContent(ctx, f, ops); err != nil {
			return err
		}
		err := s.commitOnce(ctx, f, ops)
		if attempt < maxCommitAttempts && heldContentConflict(err, ops) {
			continue
		}
		return err
	}
}

// uploadContent uploads the content of every valid put_artifact whose
// digest is not stored yet, once per digest, in sorted order.
func (s *Store) uploadContent(ctx context.Context, f store.Fence, ops []store.Op) error {
	content := map[string][]byte{}
	for _, op := range ops {
		if a := op.PutArtifact; a != nil && !a.Uploaded && artifactProblem(a, true) == nil {
			content[a.Digest] = a.Content
		}
	}
	digests := slices.Sorted(maps.Keys(content))
	for _, d := range digests {
		stored, err := s.q.ArtifactStored(ctx, d)
		if err != nil {
			return dbErr("look up artifact", err)
		}
		if stored {
			continue
		}
		if err := s.Upload(ctx, f, d, int64(len(content[d])), bytes.NewReader(content[d])); err != nil {
			return err
		}
	}
	return nil
}

// heldContentConflict reports a put_artifact conflict on a digest the
// commit carries content for, which Commit can upload again.
func heldContentConflict(err error, ops []store.Op) bool {
	var ce *store.ConflictError
	if !errors.As(err, &ce) || ce.Kind != store.OpPutArtifact || ce.Op < 0 || ce.Op >= len(ops) || ops[ce.Op].PutArtifact == nil {
		return false
	}
	digest := ops[ce.Op].PutArtifact.Digest
	for _, op := range ops {
		if a := op.PutArtifact; a != nil && a.Digest == digest && !a.Uploaded {
			return true
		}
	}
	return false
}

func (s *Store) commitOnce(ctx context.Context, f store.Fence, ops []store.Op) error {
	if s.pause != nil {
		s.pause(ctx, store.PauseBeforeCommit, f)
	}
	return s.inTx(ctx, func(q *pgdb.Queries) error {
		own, err := q.LockInstance(ctx, f.Instance)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return dbErr("lock instance", err)
		}
		if s.pause != nil {
			s.pause(ctx, store.PauseAfterOwnershipRead, f)
		}
		if !fenceMatches(own.Owner, own.Epoch, f) {
			return errOwnership(f, own.Owner, own.Epoch)
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		c := &commitTx{q: q, f: f, now: now, epoch: own.Epoch, blobs: s.blobs != nil,
			objects: map[objectKey]objectState{}, committed: map[objectKey]uint64{}, runVersions: map[string]uint64{}}
		if err = c.lockObjects(ctx, ops); err != nil {
			return err
		}
		valid, err := c.insertArtifacts(ctx, ops)
		if err != nil {
			return err
		}
		for i, op := range ops {
			if err = c.apply(ctx, i, op, valid[i]); err != nil {
				return fmt.Errorf("operation %d: %w", i, err)
			}
		}
		return nil
	})
}

// checkCommit validates a commit before it starts: the operations' shapes
// (store.Op.Validate) and what Postgres cannot hold (NUL, oversized
// identifiers, sequences beyond int64).
func checkCommit(f store.Fence, ops []store.Op) error {
	if len(ops) == 0 {
		return fmt.Errorf("%w: commit with no operations", store.ErrInvalid)
	}
	if err := ident("instance", f.Instance); err != nil {
		return err
	}
	for i, op := range ops {
		if err := op.Validate(); err != nil {
			return fmt.Errorf("operation %d: %w", i, err)
		}
		if err := holdableOp(op); err != nil {
			return fmt.Errorf("operation %d: %w", i, err)
		}
	}
	return nil
}

// holdableOp refuses an operation holding a value the store cannot keep.
func holdableOp(op store.Op) error {
	switch op.Kind {
	case store.OpPutObject:
		p := op.PutObject
		return firstErr(ident("namespace", p.Namespace), ident("key", p.Key))
	case store.OpDeleteObject:
		d := op.DeleteObject
		return firstErr(ident("namespace", d.Namespace), ident("key", d.Key))
	case store.OpAppendEntry:
		e := op.AppendEntry
		return firstErr(ident("run", e.Run), text("entry kind", e.Kind), checkSeq("entry sequence", e.Seq),
			checkSeq("entry step", e.Step))
	case store.OpPutCheckpoint:
		c := op.PutCheckpoint
		return firstErr(ident("checkpoint instance", c.Instance), text("scope kind", string(c.Scope.Kind)),
			text("scope ID", c.Scope.ID), checkSeq("checkpoint sequence", c.Seq),
			checkSeq("checkpoint record sequence", c.RecordSeq))
	case store.OpUpdateRun:
		u := op.UpdateRun
		return firstErr(ident("run", u.Run), text("status", string(u.Status)), text("reason code", u.Reason.Code),
			text("reason budget", u.Reason.Budget))
	case store.OpPutArtifact:
		return text("media type", op.PutArtifact.MediaType)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type objectKey struct{ ns, key string }

func compareKeys(a, b objectKey) int {
	return cmp.Or(cmp.Compare(a.ns, b.ns), cmp.Compare(a.key, b.key))
}

// objectState is an object's version as this commit has left it so far.
// A key never written is a version-0 tombstone.
type objectState struct {
	version uint64
	deleted bool
}

// commitTx is one commit's state inside its transaction.
type commitTx struct {
	// objects holds each touched object's state as updated by the
	// commit's operations so far; committed its version before the commit,
	// which a conflict reports.
	objects   map[objectKey]objectState
	committed map[objectKey]uint64
	// runVersions holds each run's version before the commit, read the
	// first time the commit reads the run.
	runVersions map[string]uint64
	q           *pgdb.Queries
	// now is the commit's time, stamped on its entries and its run-record
	// changes, each never earlier than its record's latest.
	now   time.Time
	f     store.Fence
	epoch int64
	// blobs is set when the store has a blob backend (ADR 0028).
	blobs bool
}

// lockObjects locks every object the commit touches, in sorted (namespace,
// key) order. A key never written gets a version-0 tombstone, which reads
// exactly as an absent key, so it can be locked too; a commit that rolls
// back leaves none.
func (c *commitTx) lockObjects(ctx context.Context, ops []store.Op) error {
	var keys []objectKey
	for _, op := range ops {
		switch op.Kind {
		case store.OpPutObject:
			keys = append(keys, objectKey{op.PutObject.Namespace, op.PutObject.Key})
		case store.OpDeleteObject:
			keys = append(keys, objectKey{op.DeleteObject.Namespace, op.DeleteObject.Key})
		}
	}
	slices.SortFunc(keys, compareKeys)
	keys = slices.Compact(keys)
	for _, k := range keys {
		if err := c.q.EnsureObject(ctx, pgdb.EnsureObjectParams{Namespace: k.ns, Key: k.key}); err != nil {
			return dbErr("create object row", err)
		}
		row, err := c.q.LockObject(ctx, pgdb.LockObjectParams{Namespace: k.ns, Key: k.key})
		if err != nil {
			return dbErr("lock object", err)
		}
		c.objects[k] = objectState{version: u64(row.Version), deleted: row.Deleted}
		c.committed[k] = u64(row.Version)
	}
	return nil
}

// artifactProblem reports why a put_artifact cannot be stored, or nil.
// An uploaded one is valid only in a store that accepts uploads; its
// content was checked when it was uploaded.
func artifactProblem(a *store.Artifact, uploads bool) error {
	if !validDigest(a.Digest) {
		return fmt.Errorf("%w: artifact digest %q is not lowercase hex SHA-256", store.ErrInvalid, a.Digest)
	}
	if a.Uploaded {
		if !uploads {
			return fmt.Errorf("%w: artifact %s: this store has no blob backend and accepts no uploads", store.ErrInvalid, a.Digest)
		}
	} else {
		sum := sha256.Sum256(a.Content)
		if hex.EncodeToString(sum[:]) != a.Digest {
			return fmt.Errorf("%w: artifact digest %s does not match its content", store.ErrInvalid, a.Digest)
		}
	}
	if a.MediaType == "" {
		return fmt.Errorf("%w: artifact %s has no media type", store.ErrInvalid, a.Digest)
	}
	return nil
}

// artifactGroup is a commit's valid put_artifact operations for one digest.
type artifactGroup struct {
	ops        []int
	hasContent bool
}

// insertArtifacts stores every new artifact the commit names, in sorted
// digest order, with the metadata of the first valid operation naming it:
// the first metadata stored, in this commit or an earlier one, stands. It
// returns each operation's problem, if any, for the operation to report in
// operation order, as the reference engine does.
//
// Without a blob backend the content goes in the row. With one (ADR 0028),
// each digest is handled under its lock: a link needs proof that the
// instance holds the content, which is content in the commit or the
// instance's pin, even when the digest is already stored for another
// instance; a new row names its pin's object; the instance's pin is then
// spent. A missing proof or object is a put_artifact conflict on every
// operation for the digest.
func (c *commitTx) insertArtifacts(ctx context.Context, ops []store.Op) ([]error, error) {
	problems := make([]error, len(ops))
	groups := map[string]*artifactGroup{}
	for i, op := range ops {
		a := op.PutArtifact
		if op.Kind != store.OpPutArtifact {
			continue
		}
		if problems[i] = artifactProblem(a, c.blobs); problems[i] != nil {
			continue
		}
		g := groups[a.Digest]
		if g == nil {
			g = &artifactGroup{}
			groups[a.Digest] = g
		}
		g.ops = append(g.ops, i)
		g.hasContent = g.hasContent || !a.Uploaded
	}
	for _, d := range slices.Sorted(maps.Keys(groups)) {
		g := groups[d]
		first := ops[g.ops[0]].PutArtifact
		if !c.blobs {
			content := first.Content
			if content == nil {
				content = []byte{}
			}
			if err := c.q.InsertArtifact(ctx, pgdb.InsertArtifactParams{
				Digest: d, MediaType: first.MediaType, Size: int64(len(first.Content)), Content: content,
			}); err != nil {
				return nil, dbErr("store artifact", err)
			}
			continue
		}
		problem, err := c.storeBlobArtifact(ctx, d, first.MediaType, g)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			for _, i := range g.ops {
				problems[i] = conflict(g.ops[0], store.OpPutArtifact, 0, "artifact %s: %s", d, problem)
			}
		}
	}
	return problems, nil
}

// storeBlobArtifact handles one digest in a store with a blob backend,
// returning a conflict's detail when the instance's proof or object is
// missing.
func (c *commitTx) storeBlobArtifact(ctx context.Context, digest, mediaType string, g *artifactGroup) (string, error) {
	if err := c.q.LockDigest(ctx, digestLockKey(digest)); err != nil {
		return "", dbErr("lock digest", err)
	}
	stored, err := c.q.ArtifactStored(ctx, digest)
	if err != nil {
		return "", dbErr("look up artifact", err)
	}
	pin, err := c.q.GetPin(ctx, pgdb.GetPinParams{Digest: digest, Instance: c.f.Instance})
	hasPin := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", dbErr("read pin", err)
	}
	switch {
	case !g.hasContent && !hasPin:
		return "no upload by this instance; upload it again", nil
	case !stored && (!hasPin || !pin.BlobKey.Valid):
		return "its upload is gone; upload it again", nil
	}
	if !stored {
		if err := c.q.InsertBlobArtifact(ctx, pgdb.InsertBlobArtifactParams{
			Digest: digest, MediaType: mediaType, Size: pin.Size, BlobKey: pin.BlobKey,
		}); err != nil {
			return "", dbErr("store artifact", err)
		}
	}
	if hasPin {
		if err := c.q.DeletePin(ctx, pgdb.DeletePinParams{Digest: digest, Instance: c.f.Instance}); err != nil {
			return "", dbErr("spend pin", err)
		}
	}
	return "", nil
}

func (c *commitTx) apply(ctx context.Context, i int, op store.Op, problem error) error {
	switch op.Kind {
	case store.OpPutObject:
		return c.putObject(ctx, i, op.PutObject)
	case store.OpDeleteObject:
		return c.deleteObject(ctx, i, op.DeleteObject)
	case store.OpAppendEntry:
		return c.appendEntry(ctx, i, op.AppendEntry)
	case store.OpPutCheckpoint:
		return c.putCheckpoint(ctx, i, op.PutCheckpoint)
	case store.OpUpdateRun:
		return c.updateRun(ctx, i, op.UpdateRun)
	case store.OpPutArtifact:
		if problem != nil {
			return problem
		}
		if err := c.q.InsertLink(ctx, pgdb.InsertLinkParams{Instance: c.f.Instance, Digest: op.PutArtifact.Digest}); err != nil {
			return dbErr("link artifact", err)
		}
		return nil
	case store.OpRelease:
		if err := c.q.SetOwner(ctx, pgdb.SetOwnerParams{Instance: c.f.Instance, Epoch: c.epoch}); err != nil {
			return dbErr("release", err)
		}
		return nil
	}
	return fmt.Errorf("%w: unknown operation kind %q", store.ErrInvalid, op.Kind)
}

func conflict(i int, kind store.OpKind, current uint64, format string, args ...any) error {
	return &store.ConflictError{Op: i, Kind: kind, Current: current, Detail: fmt.Sprintf(format, args...)}
}

func (c *commitTx) putObject(ctx context.Context, i int, p *store.PutObject) error {
	k := objectKey{p.Namespace, p.Key}
	cur := c.objects[k]
	if p.ExpectVersion != cur.version {
		return conflict(i, store.OpPutObject, c.committed[k], "object %q/%q is at version %d in this commit, not %d",
			p.Namespace, p.Key, cur.version, p.ExpectVersion)
	}
	next := cur.version + 1
	if err := c.q.PutObject(ctx, pgdb.PutObjectParams{
		Namespace: p.Namespace, Key: p.Key, Version: i64(next), Json: p.JSON, Bytes: bytesValue(p),
	}); err != nil {
		return dbErr("put object", err)
	}
	c.objects[k] = objectState{version: next}
	return nil
}

// bytesValue is a byte object's column value: NULL for a JSON object, and
// an empty, non-NULL value for an empty byte object.
func bytesValue(p *store.PutObject) []byte {
	if p.Bytes != nil && len(p.Bytes) == 0 {
		return []byte{}
	}
	return p.Bytes
}

func (c *commitTx) deleteObject(ctx context.Context, i int, d *store.DeleteObject) error {
	k := objectKey{d.Namespace, d.Key}
	cur := c.objects[k]
	if cur.deleted || d.ExpectVersion != cur.version {
		return conflict(i, store.OpDeleteObject, c.committed[k], "object %q/%q is at version %d in this commit (deleted or absent: %v), not %d",
			d.Namespace, d.Key, cur.version, cur.deleted, d.ExpectVersion)
	}
	next := cur.version + 1
	if err := c.q.DeleteObject(ctx, pgdb.DeleteObjectParams{Namespace: d.Namespace, Key: d.Key, Version: i64(next)}); err != nil {
		return dbErr("delete object", err)
	}
	c.objects[k] = objectState{version: next, deleted: true}
	return nil
}

// ownRun reads a run the fenced instance must own. A missing run, or one
// of another instance, is a caller defect.
func (c *commitTx) ownRun(ctx context.Context, id string) (pgdb.MaestroAgentsRun, error) {
	run, err := c.q.GetRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return run, fmt.Errorf("%w: run %q does not exist", store.ErrInvalid, id)
	}
	if err != nil {
		return run, dbErr("read run", err)
	}
	if run.Instance != c.f.Instance {
		return run, fmt.Errorf("%w: run %q belongs to instance %q, not the fenced %q",
			store.ErrInvalid, id, run.Instance, c.f.Instance)
	}
	if _, seen := c.runVersions[id]; !seen {
		c.runVersions[id] = u64(run.Version)
	}
	return run, nil
}

// checkNext enforces a sequence precondition: n must not exist, and n-1
// must (unless n is 1). exists reads whether a sequence number exists.
func checkNext(i int, kind store.OpKind, n uint64, exists func(int64) (bool, error)) error {
	if n == 0 {
		return fmt.Errorf("%w: %s sequence numbers start at 1", store.ErrInvalid, kind)
	}
	here, err := exists(i64(n))
	if err != nil {
		return err
	}
	if here {
		return conflict(i, kind, 0, "sequence %d already exists", n)
	}
	if n == 1 {
		return nil
	}
	prev, err := exists(i64(n - 1))
	if err != nil {
		return err
	}
	if !prev {
		return conflict(i, kind, 0, "sequence %d is not next: %d does not exist", n, n-1)
	}
	return nil
}

func (c *commitTx) entryAt(ctx context.Context, run string, n int64) (time.Time, bool, error) {
	at, err := c.q.EntryAt(ctx, pgdb.EntryAtParams{Run: run, Seq: n})
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, dbErr("read entry", err)
	}
	return at, true, nil
}

func (c *commitTx) appendEntry(ctx context.Context, i int, en *store.Entry) error {
	if en.Kind == "" {
		return fmt.Errorf("%w: entry with no kind", store.ErrInvalid)
	}
	if _, err := c.ownRun(ctx, en.Run); err != nil {
		return err
	}
	if err := checkNext(i, store.OpAppendEntry, en.Seq, func(n int64) (bool, error) {
		_, ok, err := c.entryAt(ctx, en.Run, n)
		return ok, err
	}); err != nil {
		return err
	}
	// The store stamps the commit time, never earlier than the previous
	// entry's, so a clock stepped back cannot reorder a run's record
	// (ADR 0024, item 7).
	at := c.now
	if en.Seq > 1 {
		prev, _, err := c.entryAt(ctx, en.Run, i64(en.Seq-1))
		if err != nil {
			return err
		}
		if prev.After(at) {
			at = prev
		}
	}
	if err := c.q.InsertEntry(ctx, pgdb.InsertEntryParams{
		Run: en.Run, Seq: i64(en.Seq), Step: i64(en.Step), Kind: en.Kind, Payload: en.Payload, At: at,
	}); err != nil {
		return dbErr("append entry", err)
	}
	return nil
}

func (c *commitTx) putCheckpoint(ctx context.Context, i int, cp *store.Checkpoint) error {
	if cp.Instance != c.f.Instance {
		return fmt.Errorf("%w: checkpoint for instance %q under a fence for %q", store.ErrInvalid, cp.Instance, c.f.Instance)
	}
	if cp.Scope.Kind == "" || cp.Scope.ID == "" {
		return fmt.Errorf("%w: checkpoint with no scope", store.ErrInvalid)
	}
	if cp.Scope.Kind == store.ScopeRun {
		if _, err := c.ownRun(ctx, cp.Scope.ID); err != nil {
			return err
		}
	}
	if err := checkNext(i, store.OpPutCheckpoint, cp.Seq, func(n int64) (bool, error) {
		ok, err := c.q.CheckpointExists(ctx, pgdb.CheckpointExistsParams{Instance: cp.Instance, Seq: n})
		if err != nil {
			return false, dbErr("read checkpoint", err)
		}
		return ok, nil
	}); err != nil {
		return err
	}
	if err := c.q.InsertCheckpoint(ctx, pgdb.InsertCheckpointParams{
		Instance: cp.Instance, Seq: i64(cp.Seq), ScopeKind: string(cp.Scope.Kind), ScopeID: cp.Scope.ID,
		State: cp.State, RecordSeq: i64(cp.RecordSeq), Format: int64(cp.Format),
	}); err != nil {
		return dbErr("put checkpoint", err)
	}
	return nil
}

func (c *commitTx) updateRun(ctx context.Context, i int, u *store.RunUpdate) error {
	run, err := c.ownRun(ctx, u.Run)
	if err != nil {
		return err
	}
	if !u.Status.Valid() {
		return fmt.Errorf("%w: invalid status %q", store.ErrInvalid, u.Status)
	}
	if store.Status(run.Status).Terminal() && !u.Status.Terminal() {
		return fmt.Errorf("%w: run %q is %s, which is final", store.ErrInvalid, u.Run, run.Status)
	}
	if u.ExpectVersion != u64(run.Version) {
		return conflict(i, store.OpUpdateRun, c.runVersions[u.Run], "run %q is at version %d in this commit, not %d",
			u.Run, run.Version, u.ExpectVersion)
	}
	consumed := run.Consumed
	if u.Consumed != nil {
		consumed = u.Consumed
	}
	// Like an entry's time, never earlier than the record's last change
	// (ADR 0024, item 7).
	updated := run.UpdatedAt
	if c.now.After(updated) {
		updated = c.now
	}
	if err := c.q.UpdateRun(ctx, pgdb.UpdateRunParams{
		ID: u.Run, Status: string(u.Status), ReasonCode: u.Reason.Code, ReasonBudget: u.Reason.Budget,
		Consumed: consumed, Version: run.Version + 1, UpdatedAt: updated,
	}); err != nil {
		return dbErr("update run", err)
	}
	return nil
}

func validDigest(d string) bool {
	if len(d) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(d); i++ {
		c := d[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
