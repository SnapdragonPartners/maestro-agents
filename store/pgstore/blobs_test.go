package pgstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/blobtest"
	"github.com/SnapdragonPartners/maestro-agents/store/storehttp"
	"github.com/SnapdragonPartners/maestro-agents/store/storetest"
)

const blobPrefix = "test/artifacts/"

// TestConformanceWithBlobs runs the whole suite over a store whose
// artifact content lives in a blob backend (ADR 0028): every case passes
// with content outside Postgres.
func TestConformanceWithBlobs(t *testing.T) {
	needDB(t)
	var mem *blobtest.Memory
	open := func(t testing.TB, o storetest.Options) store.Store {
		t.Helper()
		s, err := pgstore.New(context.Background(), mainDB, pgstore.WithClock(o.Now), pgstore.WithPauseHook(o.Pause),
			pgstore.WithBlobs(mem, blobPrefix))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return s
	}
	storetest.Run(t, storetest.Harness{
		Open: func(t testing.TB, o storetest.Options) store.Store {
			truncate(t, mainDB)
			mem = blobtest.NewMemory()
			return open(t, o)
		},
		Reopen: func(t testing.TB, s store.Store, o storetest.Options) store.Store {
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return open(t, o)
		},
	})
}

// clock is a manual clock shared by a store and its blob backend.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type blobFixture struct {
	s   *pgstore.Store
	mem *blobtest.Memory
	clk *clock
}

// newBlobStore returns a store with an in-memory blob backend, both on a
// manual clock, over the emptied main database. wrap, if set, wraps the
// backend the store sees.
func newBlobStore(t testing.TB, wrap func(pgstore.Blobs) pgstore.Blobs, opts ...pgstore.Option) blobFixture {
	t.Helper()
	clk := newClock()
	mem := blobtest.NewMemory()
	mem.Now = clk.Now
	var b pgstore.Blobs = mem
	if wrap != nil {
		b = wrap(mem)
	}
	opts = append([]pgstore.Option{pgstore.WithClock(clk.Now), pgstore.WithBlobs(b, blobPrefix)}, opts...)
	return blobFixture{s: newStore(t, opts...), mem: mem, clk: clk}
}

func artifactOp(content []byte) store.Op {
	return store.PutArtifactOp(store.Artifact{Digest: digestOf(content), MediaType: "application/octet-stream", Content: content})
}

func uploadedOp(digest string) store.Op {
	return store.PutArtifactOp(store.Artifact{Digest: digest, MediaType: "application/octet-stream", Uploaded: true})
}

func upload(t testing.TB, s *pgstore.Store, f store.Fence, content []byte) {
	t.Helper()
	if err := s.Upload(context.Background(), f, digestOf(content), int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatalf("Upload: %v", err)
	}
}

func wantArtifact(t testing.TB, s *pgstore.Store, instance string, content []byte) {
	t.Helper()
	ctx := context.Background()
	meta, got, err := s.Artifact(ctx, instance, digestOf(content))
	if err != nil || !bytes.Equal(got, content) || meta.Size != int64(len(content)) {
		t.Fatalf("Artifact = %+v, %d bytes, %v; want the content", meta, len(got), err)
	}
	meta, rc, err := s.OpenArtifact(ctx, instance, digestOf(content))
	if err != nil {
		t.Fatalf("OpenArtifact: %v", err)
	}
	defer func() { _ = rc.Close() }()
	streamed, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(streamed, content) || meta.Digest != digestOf(content) {
		t.Fatalf("OpenArtifact read %d bytes, %v; want the content", len(streamed), err)
	}
}

func wantConflict(t testing.TB, err error) {
	t.Helper()
	var ce *store.ConflictError
	if !errors.As(err, &ce) || ce.Kind != store.OpPutArtifact || !store.IsDefinite(err) {
		t.Fatalf("error = %v; want a definite put_artifact conflict", err)
	}
}

func count(t testing.TB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := mainDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestUploadThenCommit(t *testing.T) {
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("uploaded ahead of its commit")
	if !fx.s.Uploads() {
		t.Fatal("Uploads() = false with a backend")
	}
	upload(t, fx.s, f, content)
	if n := len(fx.mem.Keys()); n != 1 {
		t.Fatalf("%d objects after an upload, want 1", n)
	}
	if err := fx.s.Commit(ctx, f, []store.Op{uploadedOp(digestOf(content))}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	wantArtifact(t, fx.s, "inst-1", content)
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifact_pins`); n != 0 {
		t.Fatalf("%d pins after the commit, want 0 (spent)", n)
	}
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifacts WHERE content IS NULL AND blob_key = $1`, fx.mem.Keys()[0]); n != 1 {
		t.Fatal("the artifact's row does not name the uploaded object")
	}
}

// A commit carrying content uploads it itself.
func TestCommitWithContentUploads(t *testing.T) {
	fx := newBlobStore(t, nil)
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("content in the commit")
	if err := fx.s.Commit(context.Background(), f, []store.Op{artifactOp(content), artifactOp(content)}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	wantArtifact(t, fx.s, "inst-1", content)
	if n := len(fx.mem.Keys()); n != 1 {
		t.Fatalf("%d objects, want 1", n)
	}
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifacts WHERE content IS NOT NULL`); n != 0 {
		t.Fatalf("%d artifacts with content in Postgres, want 0", n)
	}
}

func TestUploadRefusals(t *testing.T) {
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("the real content")
	d := digestOf(content)
	cases := map[string]struct {
		f       store.Fence
		digest  string
		size    int64
		content []byte
		want    error
	}{
		"other content":  {f, d, int64(len(content)), []byte("something else!!"), store.ErrInvalid},
		"short":          {f, d, int64(len(content)), content[:4], store.ErrInvalid},
		"size too small": {f, d, 3, content, store.ErrInvalid},
		"bad digest":     {f, "nothex", int64(len(content)), content, store.ErrInvalid},
		"negative size":  {f, d, -1, content, store.ErrInvalid},
		"moved epoch":    {store.Fence{Instance: "inst-1", Owner: "owner", Epoch: f.Epoch + 1}, d, int64(len(content)), content, store.ErrOwnership},
		"other owner":    {store.Fence{Instance: "inst-1", Owner: "intruder", Epoch: f.Epoch}, d, int64(len(content)), content, store.ErrOwnership},
		"never claimed":  {store.Fence{Instance: "inst-2", Owner: "owner", Epoch: 1}, d, int64(len(content)), content, store.ErrOwnership},
		"empty instance": {store.Fence{Owner: "owner", Epoch: 1}, d, int64(len(content)), content, store.ErrInvalid},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := fx.s.Upload(ctx, c.f, c.digest, c.size, bytes.NewReader(c.content))
			wantDefinite(t, err, c.want)
			if keys := fx.mem.Keys(); len(keys) != 0 {
				t.Fatalf("objects left: %v", keys)
			}
			if n := count(t, `SELECT count(*) FROM maestro_agents.artifact_pins`); n != 0 {
				t.Fatalf("%d pins, want 0", n)
			}
		})
	}
}

// An uploaded put_artifact needs the instance's own upload, even when the
// digest is already stored for another instance: naming a digest never
// links, and so never reads, another instance's content (round 1, P1).
func TestUploadedNeedsThisInstancesUpload(t *testing.T) {
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	fa, _ := owned(t, fx.s, "inst-a")
	fb, _ := owned(t, fx.s, "inst-b")
	secret := []byte("instance a's artifact")
	d := digestOf(secret)
	if err := fx.s.Commit(ctx, fa, []store.Op{artifactOp(secret)}); err != nil {
		t.Fatal(err)
	}
	wantConflict(t, fx.s.Commit(ctx, fb, []store.Op{uploadedOp(d)}))
	if _, _, err := fx.s.Artifact(ctx, "inst-b", d); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Artifact for inst-b = %v, want ErrNotFound", err)
	}
	// With the content, b's upload proves possession without a new object.
	upload(t, fx.s, fb, secret)
	if n := len(fx.mem.Keys()); n != 1 {
		t.Fatalf("%d objects after a proof upload, want 1", n)
	}
	if err := fx.s.Commit(ctx, fb, []store.Op{uploadedOp(d)}); err != nil {
		t.Fatalf("Commit after the upload: %v", err)
	}
	wantArtifact(t, fx.s, "inst-b", secret)
	// A pin is spent by its commit.
	wantConflict(t, fx.s.Commit(ctx, fb, []store.Op{uploadedOp(d)}))
}

func TestUploadedWithoutUploadConflicts(t *testing.T) {
	fx := newBlobStore(t, nil)
	f, _ := owned(t, fx.s, "inst-1")
	wantConflict(t, fx.s.Commit(context.Background(), f, []store.Op{uploadedOp(digestOf([]byte("never uploaded")))}))
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifacts`); n != 0 {
		t.Fatalf("%d artifacts, want 0", n)
	}
}

// Without a backend the store accepts no uploads, and a store with one
// reads content written inline by one without.
func TestWithoutBackend(t *testing.T) {
	plain := newStore(t)
	ctx := context.Background()
	f, _ := owned(t, plain, "inst-1")
	content := []byte("inline")
	if plain.Uploads() {
		t.Fatal("Uploads() = true without a backend")
	}
	wantDefinite(t, plain.Upload(ctx, f, digestOf(content), int64(len(content)), bytes.NewReader(content)), store.ErrInvalid)
	wantDefinite(t, plain.Commit(ctx, f, []store.Op{uploadedOp(digestOf(content))}), store.ErrInvalid)
	if err := plain.Commit(ctx, f, []store.Op{artifactOp(content)}); err != nil {
		t.Fatal(err)
	}
	mem := blobtest.NewMemory()
	withBlobs, err := pgstore.New(ctx, mainDB, pgstore.WithBlobs(mem, blobPrefix))
	if err != nil {
		t.Fatal(err)
	}
	wantArtifact(t, withBlobs, "inst-1", content)

	// And one without a backend says so for content in one.
	inBlob := []byte("in a blob")
	if err = withBlobs.Commit(ctx, f, []store.Op{artifactOp(inBlob)}); err != nil {
		t.Fatal(err)
	}
	_, _, err = plain.Artifact(ctx, "inst-1", digestOf(inBlob))
	if err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "blob backend") {
		t.Fatalf("Artifact without a backend = %v; want an error naming the blob backend", err)
	}
	if _, err := pgstore.New(ctx, mainDB, pgstore.WithBlobs(mem, "")); err == nil {
		t.Fatal("New with an empty prefix succeeded")
	}
	if _, err := plain.Sweep(ctx, time.Hour); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Sweep without a backend = %v, want ErrInvalid", err)
	}
}

// A blob that is missing or does not match is an error, never ErrNotFound.
func TestBrokenBlobIsNotNotFound(t *testing.T) {
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("will be corrupted")
	if err := fx.s.Commit(ctx, f, []store.Op{artifactOp(content)}); err != nil {
		t.Fatal(err)
	}
	key := fx.mem.Keys()[0]
	if err := fx.mem.Put(ctx, key, strings.NewReader("will be CORRUPTED")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.s.Artifact(ctx, "inst-1", digestOf(content)); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Artifact of a corrupt blob = %v; want an error, not ErrNotFound", err)
	}
	_, rc, err := fx.s.OpenArtifact(ctx, "inst-1", digestOf(content))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(rc); err == nil {
		t.Fatal("reading a corrupt blob to its end succeeded")
	}
	_ = rc.Close()
	if err := fx.mem.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.s.Artifact(ctx, "inst-1", digestOf(content)); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Artifact of a missing blob = %v; want an error, not ErrNotFound", err)
	}
}

// A row-backed artifact's content is checked as it is read, as a blob's
// is: a row whose content no longer matches its digest is an error from
// both reads, never content returned as the artifact.
func TestCorruptRowIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt string
	}{
		{"Changed", "will be CORRUPTED"},
		{"Truncated", "will be"},
		{"Longer", "will be corrupted, and more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			f, _ := owned(t, s, "inst-1")
			content := []byte("will be corrupted")
			if err := s.Commit(ctx, f, []store.Op{artifactOp(content)}); err != nil {
				t.Fatal(err)
			}
			if _, err := mainDB.ExecContext(ctx,
				`UPDATE maestro_agents.artifacts SET content = $1 WHERE digest = $2`,
				[]byte(tc.corrupt), digestOf(content)); err != nil {
				t.Fatal(err)
			}
			if _, got, err := s.Artifact(ctx, "inst-1", digestOf(content)); err == nil || errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Artifact of a corrupt row = %q, %v; want an error, not ErrNotFound", got, err)
			}
			_, rc, err := s.OpenArtifact(ctx, "inst-1", digestOf(content))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			if got, err := io.ReadAll(rc); err == nil {
				t.Fatalf("reading a corrupt row to its end = %q, nil; want an error", got)
			}
		})
	}
}

func TestSweep(t *testing.T) {
	const grace = time.Hour

	t.Run("StalePinThenItsObject", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		f, _ := owned(t, fx.s, "inst-1")
		upload(t, fx.s, f, []byte("never committed"))
		fx.clk.Advance(grace + time.Minute)
		res, err := fx.s.Sweep(context.Background(), grace)
		if err != nil || res.Pins != 1 || res.Blobs != 1 {
			t.Fatalf("Sweep = %+v, %v; want one pin and one blob", res, err)
		}
		if keys := fx.mem.Keys(); len(keys) != 0 {
			t.Fatalf("objects left: %v", keys)
		}
		if n := count(t, `SELECT count(*) FROM maestro_agents.blob_tombstones`); n != 0 {
			t.Fatalf("%d tombstones left, want 0", n)
		}
	})

	t.Run("YoungPinKept", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		f, _ := owned(t, fx.s, "inst-1")
		content := []byte("about to be committed")
		upload(t, fx.s, f, content)
		fx.clk.Advance(grace / 2)
		if res, err := fx.s.Sweep(context.Background(), grace); err != nil || res != (pgstore.SweepResult{}) {
			t.Fatalf("Sweep = %+v, %v; want nothing removed", res, err)
		}
		if err := fx.s.Commit(context.Background(), f, []store.Op{uploadedOp(digestOf(content))}); err != nil {
			t.Fatalf("Commit after the sweep: %v", err)
		}
	})

	t.Run("LinkedKeptAndSpareSwept", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		fa, _ := owned(t, fx.s, "inst-a")
		fb, _ := owned(t, fx.s, "inst-b")
		content := []byte("linked")
		if err := fx.s.Commit(context.Background(), fa, []store.Op{artifactOp(content)}); err != nil {
			t.Fatal(err)
		}
		// b's stale proof pin and an orphan object written for the same
		// digest (a racing upload that lost) go; the linked object stays.
		upload(t, fx.s, fb, content)
		orphan := blobPrefix + digestOf(content) + "/" + strings.Repeat("ab", 16)
		if err := fx.mem.Put(context.Background(), orphan, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		fx.clk.Advance(grace + time.Minute)
		res, err := fx.s.Sweep(context.Background(), grace)
		if err != nil || res.Pins != 1 || res.Blobs != 1 {
			t.Fatalf("Sweep = %+v, %v; want one pin and the orphan", res, err)
		}
		wantArtifact(t, fx.s, "inst-a", content)
	})

	t.Run("RecentUnnamedObjectKept", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		key := blobPrefix + digestOf([]byte("x")) + "/" + strings.Repeat("cd", 16)
		if err := fx.mem.Put(context.Background(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		fx.clk.Advance(grace / 2)
		if res, err := fx.s.Sweep(context.Background(), grace); err != nil || res.Blobs != 0 {
			t.Fatalf("Sweep = %+v, %v; want the recent object kept", res, err)
		}
		fx.clk.Advance(grace)
		if res, err := fx.s.Sweep(context.Background(), grace); err != nil || res.Blobs != 1 {
			t.Fatalf("later Sweep = %+v, %v; want it deleted", res, err)
		}
	})

	t.Run("ForeignKeysLeft", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		for _, k := range []string{blobPrefix + "not-a-store-key", "elsewhere/" + digestOf(nil) + "/" + strings.Repeat("ef", 16)} {
			if err := fx.mem.Put(context.Background(), k, strings.NewReader("y")); err != nil {
				t.Fatal(err)
			}
		}
		fx.clk.Advance(2 * grace)
		if res, err := fx.s.Sweep(context.Background(), grace); err != nil || res.Blobs != 0 || len(fx.mem.Keys()) != 2 {
			t.Fatalf("Sweep = %+v, %v, objects %v; want both left", res, err, fx.mem.Keys())
		}
	})

	t.Run("FailedDeleteLeavesTombstone", func(t *testing.T) {
		failing := &hookBlobs{}
		fx := newBlobStore(t, func(b pgstore.Blobs) pgstore.Blobs { failing.Blobs = b; return failing })
		f, _ := owned(t, fx.s, "inst-1")
		upload(t, fx.s, f, []byte("hard to delete"))
		fx.clk.Advance(grace + time.Minute)
		failing.deleteErr = errors.New("backend down")
		if _, err := fx.s.Sweep(context.Background(), grace); err == nil {
			t.Fatal("Sweep with a failing delete succeeded")
		}
		if n := count(t, `SELECT count(*) FROM maestro_agents.blob_tombstones`); n != 1 {
			t.Fatalf("%d tombstones after a failed delete, want 1", n)
		}
		failing.deleteErr = nil
		if res, err := fx.s.Sweep(context.Background(), grace); err != nil || res.Blobs != 1 || len(fx.mem.Keys()) != 0 {
			t.Fatalf("retried Sweep = %+v, %v; want the object deleted", res, err)
		}
	})

	t.Run("BadGrace", func(t *testing.T) {
		fx := newBlobStore(t, nil)
		if _, err := fx.s.Sweep(context.Background(), 0); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("Sweep(0) = %v, want ErrInvalid", err)
		}
	})
}

// hookBlobs wraps a backend with hooks and injected failures.
type hookBlobs struct {
	pgstore.Blobs
	mu        sync.Mutex
	afterPut  func(key string)
	onDelete  func(key string)
	deleteErr error
}

func (h *hookBlobs) Put(ctx context.Context, key string, r io.Reader) error {
	err := h.Blobs.Put(ctx, key, r)
	h.mu.Lock()
	hook := h.afterPut
	h.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return err
}

func (h *hookBlobs) Delete(ctx context.Context, key string) error {
	h.mu.Lock()
	hook, err := h.onDelete, h.deleteErr
	h.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if err != nil {
		return err
	}
	return h.Blobs.Delete(ctx, key)
}

// A sweep removes the pin of content a commit uploaded for its caller,
// between the upload and the commit: the commit conflicts, uploads again
// and succeeds, and its caller never sees the conflict.
func TestCommitRetriesASweptUpload(t *testing.T) {
	const grace = time.Hour
	var fx blobFixture
	sweeps := 0
	pause := func(ctx context.Context, p store.PausePoint, _ store.Fence) {
		if p != store.PauseBeforeCommit || sweeps >= 1 {
			return
		}
		sweeps++
		fx.clk.Advance(grace + time.Minute)
		if res, err := fx.s.Sweep(ctx, grace); err != nil || res.Pins != 1 {
			t.Errorf("Sweep = %+v, %v; want the commit's pin removed", res, err)
		}
	}
	fx = newBlobStore(t, nil, pgstore.WithPauseHook(pause))
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("swept once")
	if err := fx.s.Commit(context.Background(), f, []store.Op{artifactOp(content)}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	wantArtifact(t, fx.s, "inst-1", content)
}

// A sweep that keeps removing the pin: after three attempts the conflict
// is returned.
func TestCommitGivesUpAfterThreeAttempts(t *testing.T) {
	const grace = time.Hour
	var fx blobFixture
	attempts := 0
	pause := func(ctx context.Context, p store.PausePoint, _ store.Fence) {
		if p != store.PauseBeforeCommit {
			return
		}
		attempts++
		fx.clk.Advance(grace + time.Minute)
		if _, err := fx.s.Sweep(ctx, grace); err != nil {
			t.Errorf("Sweep: %v", err)
		}
	}
	fx = newBlobStore(t, nil, pgstore.WithPauseHook(pause))
	f, _ := owned(t, fx.s, "inst-1")
	wantConflict(t, fx.s.Commit(context.Background(), f, []store.Op{artifactOp([]byte("always swept"))}))
	if attempts != 3 {
		t.Fatalf("%d attempts, want 3", attempts)
	}
}

// An uploaded operation whose pin was swept is returned at once: the store
// does not hold its content.
func TestUploadedSweptPinIsReturned(t *testing.T) {
	const grace = time.Hour
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("uploaded, then swept")
	upload(t, fx.s, f, content)
	fx.clk.Advance(grace + time.Minute)
	if _, err := fx.s.Sweep(ctx, grace); err != nil {
		t.Fatal(err)
	}
	wantConflict(t, fx.s.Commit(ctx, f, []store.Op{uploadedOp(digestOf(content))}))
	upload(t, fx.s, f, content)
	if err := fx.s.Commit(ctx, f, []store.Op{uploadedOp(digestOf(content))}); err != nil {
		t.Fatalf("Commit after uploading again: %v", err)
	}
}

// A sweep's delete still in flight when an upload of that object records
// it: the tombstone, committed before the delete was sent, refuses the
// record, so no pin names an object the delete then removes (round 1, P1).
func TestDeleteInFlightRefusesRecord(t *testing.T) {
	const grace = time.Hour
	hb := &hookBlobs{}
	fx := newBlobStore(t, func(b pgstore.Blobs) pgstore.Blobs { hb.Blobs = b; return hb })
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("slow upload")

	written, proceed := make(chan struct{}), make(chan struct{})
	hb.afterPut = func(string) { close(written); <-proceed }
	deleting, finishDelete := make(chan struct{}), make(chan struct{})
	hb.onDelete = func(string) { close(deleting); <-finishDelete }

	uploadErr := make(chan error, 1)
	go func() {
		uploadErr <- fx.s.Upload(ctx, f, digestOf(content), int64(len(content)), bytes.NewReader(content))
	}()
	<-written
	hb.mu.Lock()
	hb.afterPut = nil
	hb.mu.Unlock()
	fx.clk.Advance(grace + time.Minute)
	sweepDone := make(chan error, 1)
	go func() {
		_, err := fx.s.Sweep(ctx, grace)
		sweepDone <- err
	}()
	<-deleting // the tombstone is committed; the delete is in flight
	close(proceed)
	err := <-uploadErr
	if err == nil || store.IsDefinite(err) {
		t.Fatalf("Upload recording a tombstoned object = %v; want an indeterminate error", err)
	}
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifact_pins`); n != 0 {
		t.Fatalf("%d pins, want 0", n)
	}
	close(finishDelete)
	if err := <-sweepDone; err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if keys := fx.mem.Keys(); len(keys) != 0 {
		t.Fatalf("objects left: %v", keys)
	}
}

// An upload whose object a sweep deleted completely before it recorded it
// finds it gone and records nothing.
func TestSweptBeforeRecordRefused(t *testing.T) {
	const grace = time.Hour
	hb := &hookBlobs{}
	fx := newBlobStore(t, func(b pgstore.Blobs) pgstore.Blobs { hb.Blobs = b; return hb })
	ctx := context.Background()
	f, _ := owned(t, fx.s, "inst-1")
	content := []byte("slower upload")
	hb.afterPut = func(string) {
		fx.clk.Advance(grace + time.Minute)
		if res, err := fx.s.Sweep(ctx, grace); err != nil || res.Blobs != 1 {
			t.Errorf("Sweep = %+v, %v; want the object deleted", res, err)
		}
	}
	err := fx.s.Upload(ctx, f, digestOf(content), int64(len(content)), bytes.NewReader(content))
	if err == nil || store.IsDefinite(err) {
		t.Fatalf("Upload = %v; want an indeterminate error", err)
	}
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifact_pins`); n != 0 {
		t.Fatalf("%d pins, want 0", n)
	}
}

// Two instances upload and commit one new digest concurrently: both are
// linked, and once the spare object is swept one object remains.
func TestTwoInstancesOneDigest(t *testing.T) {
	const grace = time.Hour
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	content := bytes.Repeat([]byte("shared"), 1000)
	fences := map[string]store.Fence{}
	for _, inst := range []string{"inst-a", "inst-b"} {
		fences[inst], _ = owned(t, fx.s, inst)
	}
	for range 10 {
		truncateArtifacts(t)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, f := range fences {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- fx.s.Commit(ctx, f, []store.Op{artifactOp(content)})
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("Commit: %v", err)
			}
		}
		for inst := range fences {
			wantArtifact(t, fx.s, inst, content)
		}
		if n := count(t, `SELECT count(*) FROM maestro_agents.artifact_pins`); n != 0 {
			t.Fatalf("%d pins left, want 0", n)
		}
	}
	fx.clk.Advance(grace + time.Minute)
	if _, err := fx.s.Sweep(ctx, grace); err != nil {
		t.Fatal(err)
	}
	if keys := fx.mem.Keys(); len(keys) != 1 {
		t.Fatalf("objects after the sweep: %v; want the linked one", keys)
	}
	for inst := range fences {
		wantArtifact(t, fx.s, inst, content)
	}
}

func truncateArtifacts(t testing.TB) {
	t.Helper()
	if _, err := mainDB.Exec(`TRUNCATE maestro_agents.artifacts, maestro_agents.artifact_links, maestro_agents.artifact_pins`); err != nil {
		t.Fatal(err)
	}
}

// patternBlobs stores nothing: Put hashes and counts what it reads, and Get
// regenerates the pattern, so the test measures the store's own memory.
type patternBlobs struct {
	mu    sync.Mutex
	sizes map[string]int64
}

func (p *patternBlobs) Put(_ context.Context, key string, r io.Reader) error {
	n, err := io.Copy(io.Discard, r)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sizes[key] = n
	return nil
}

func (p *patternBlobs) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, ok := p.sizes[key]
	if !ok {
		return nil, pgstore.ErrBlobNotFound
	}
	return io.NopCloser(io.LimitReader(&pattern{}, n)), nil
}

func (p *patternBlobs) Delete(_ context.Context, key string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sizes, key)
	return nil
}

func (p *patternBlobs) Exists(_ context.Context, key string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.sizes[key]
	return ok, nil
}

func (p *patternBlobs) List(context.Context, string, func(pgstore.BlobInfo) error) error { return nil }

// pattern is an endless deterministic byte stream, the same whatever the
// read sizes.
type pattern struct{ pos int64 }

func (p *pattern) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(p.pos % 251)
		p.pos++
	}
	return len(b), nil
}

// The store never needs a whole artifact in memory (ADR 0028): a 64 MiB
// upload and read allocate a small fraction of it.
func TestLargeArtifactStreams(t *testing.T) {
	const size = 64 << 20
	pb := &patternBlobs{sizes: map[string]int64{}}
	s := newStore(t, pgstore.WithBlobs(pb, blobPrefix))
	ctx := context.Background()
	f, _ := owned(t, s, "inst-1")
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(&pattern{}, size)); err != nil {
		t.Fatal(err)
	}
	digest := hex.EncodeToString(h.Sum(nil))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := s.Upload(ctx, f, digest, size, io.LimitReader(&pattern{}, size)); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if err := s.Commit(ctx, f, []store.Op{uploadedOp(digest)}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	_, rc, err := s.OpenArtifact(ctx, "inst-1", digest)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, rc); err != nil || n != size {
		t.Fatalf("read %d bytes, %v", n, err)
	}
	_ = rc.Close()
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > size/8 {
		t.Fatalf("uploading and reading %d bytes allocated %d bytes", size, alloc)
	}
}

// wiredStore is a wire client that also closes the store it serves.
type wiredStore struct {
	*storehttp.Client
	inner store.Store
}

func (w wiredStore) Close() error {
	_ = w.Client.Close()
	return w.inner.Close()
}

// TestConformanceOverWireWithBlobs runs the suite through the wire form
// over a store with a blob backend, the client uploading every non-empty
// artifact ahead of its commit (ADR 0028).
func TestConformanceOverWireWithBlobs(t *testing.T) {
	needDB(t)
	var mem *blobtest.Memory
	open := func(t testing.TB, o storetest.Options) store.Store {
		t.Helper()
		inner, err := pgstore.New(context.Background(), mainDB, pgstore.WithClock(o.Now), pgstore.WithPauseHook(o.Pause),
			pgstore.WithBlobs(mem, blobPrefix))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		h, err := storehttp.NewHandler(inner, storehttp.HandlerOptions{
			Authorizer: storehttp.AllowAll{}, Logger: slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{HTTPClient: srv.Client(), UploadThreshold: 1})
		if err != nil {
			t.Fatal(err)
		}
		return wiredStore{Client: c, inner: inner}
	}
	storetest.Run(t, storetest.Harness{
		Open: func(t testing.TB, o storetest.Options) store.Store {
			truncate(t, mainDB)
			mem = blobtest.NewMemory()
			return open(t, o)
		},
		Reopen: func(t testing.TB, s store.Store, o storetest.Options) store.Store {
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return open(t, o)
		},
	})
}
