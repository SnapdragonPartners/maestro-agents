package agent_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
	"github.com/SnapdragonPartners/maestro-agents/store/storehttp"
)

// stageAndRead stages content on inst and runs the input reader over the
// reference, through the store source.
func stageAndRead(t *testing.T, s store.Store, content []byte, o *opener) {
	t.Helper()
	in, err := agent.StageInput(context.Background(), s, inst, "stager", "in.pdf", "application/pdf", o.open)
	if err != nil {
		t.Fatalf("StageInput: %v", err)
	}
	if in.Source != agent.StoreSource || in.Key != "sha256:"+digest(content) || in.SHA256 != digest(content) || in.Size != int64(len(content)) || in.Name != "in.pdf" {
		t.Fatalf("reference = %+v", in)
	}
	if own, oerr := s.Ownership(context.Background(), inst); oerr != nil || own.Owner != "" {
		t.Fatalf("ownership after staging = %+v, %v; want released", own, oerr)
	}
	createRun(t, s, "r1", inputTrigger(in))
	out, err := activateInputs(context.Background(), agent.NewController(s, registry(t, inputReaderType())), claim(t, s),
		map[string]agent.InputSource{agent.StoreSource: agent.StoreInputSource(s)}, 0)
	if err != nil || out.Status != store.StatusSucceeded {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
}

// StageInput links small content in the commit, reading it once; over
// either reference store, the run on the instance reads it back.
func TestStageInputInline(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := unchecked(b.open())
		o := &opener{content: []byte(inputContent)}
		stageAndRead(t, s, o.content, o)
		if o.opens != 1 {
			t.Fatalf("opened %d times, want 1", o.opens)
		}
		if _, _, err := s.Artifact(context.Background(), "inst-2", digest(o.content)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("another instance reads the staged input: %v", err)
		}
	})
}

// Over the wire client, staging links the content and a run reads it.
func TestStageInputOverTheWire(t *testing.T) {
	h, err := storehttp.NewHandler(memstore.New(), storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	o := &opener{content: bytes.Repeat([]byte("w"), agent.PublishInlineBytes+10)}
	stageAndRead(t, c, o.content, o)
}

// pipeOpener opens content through an io.Pipe each time, so no opening is
// seekable or held whole by the opener.
type pipeOpener struct {
	content []byte
	opens   int
}

func (p *pipeOpener) open() (io.ReadCloser, error) {
	p.opens++
	pr, pw := io.Pipe()
	go func() {
		for b := p.content; len(b) > 0; {
			n := min(len(b), 32<<10)
			if _, err := pw.Write(b[:n]); err != nil {
				return
			}
			b = b[n:]
		}
		_ = pw.Close()
	}()
	return pr, nil
}

// Large content with a store that takes uploads is read twice, the second
// time streamed to Upload under the staging claim's fence, then committed
// as uploaded, which links it: the run reads it back.
func TestStageInputUploads(t *testing.T) {
	up := newUploadingStore()
	content := bytes.Repeat([]byte("L"), 3*agent.PublishInlineBytes)
	p := &pipeOpener{content: content}
	in, err := agent.StageInput(context.Background(), up, inst, "stager", "in.pdf", "application/pdf", p.open)
	if err != nil {
		t.Fatalf("StageInput: %v", err)
	}
	if p.opens != 2 || up.uploads != 1 || up.fences[0].Instance != inst || up.fences[0].Owner != "stager" {
		t.Fatalf("opened %d times, uploaded %d with %+v", p.opens, up.uploads, up.fences)
	}
	_, got, err := up.Artifact(context.Background(), inst, in.SHA256)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("staged artifact = %d bytes, %v", len(got), err)
	}
}

// sweepingStore loses the instance's upload before the first uploaded
// commit, as a sweep racing it would; always, before every commit.
type sweepingStore struct {
	*uploadingStore
	swept  bool
	always bool
}

func (s *sweepingStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	if !s.swept || s.always {
		s.swept = true
		s.mu.Lock()
		clear(s.held)
		s.mu.Unlock()
	}
	return s.uploadingStore.Commit(ctx, f, ops)
}

// A put_artifact conflict (the upload swept) uploads again and commits.
func TestStageInputUploadsAgainAfterSweep(t *testing.T) {
	s := &sweepingStore{uploadingStore: newUploadingStore()}
	o := &opener{content: bytes.Repeat([]byte("S"), agent.PublishInlineBytes+1)}
	in, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", o.open)
	if err != nil || s.uploads != 2 || o.opens != 3 {
		t.Fatalf("StageInput = %+v, %v; uploads %d, opens %d", in, err, s.uploads, o.opens)
	}
	if _, _, err := s.Artifact(context.Background(), inst, in.SHA256); err != nil {
		t.Fatalf("staged artifact: %v", err)
	}
}

// stallingStore's renewals and release block until their context ends,
// and its commit outlasts a renewal's tick.
type stallingStore struct {
	store.Store
	beats atomic.Int32
}

func (s *stallingStore) Heartbeat(ctx context.Context, _ store.Fence, _ time.Duration) (store.Ownership, *store.CancelRequest, error) {
	s.beats.Add(1)
	<-ctx.Done()
	return store.Ownership{}, nil, ctx.Err()
}

func (s *stallingStore) Release(ctx context.Context, _ store.Fence) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *stallingStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	time.Sleep(60 * time.Millisecond)
	return s.Store.Commit(ctx, f, ops) //nolint:wrapcheck // test
}

// A renewal and a release that stall never hold a confirmed staging back:
// the renewal ends with the commit, the release at its bound.
func TestStageInputDoesNotWaitOnAStalledStore(t *testing.T) {
	defer agent.SetStageTimings(30*time.Millisecond, 50*time.Millisecond)()
	s := &stallingStore{Store: memstore.New()}
	o := &opener{content: []byte("small")}
	done := make(chan error, 1)
	go func() {
		_, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", o.open)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StageInput: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StageInput waited on a stalled renewal or release")
	}
	if s.beats.Load() == 0 {
		t.Fatal("no renewal ran during the commit")
	}
}

// failingCommitStore fails every commit with err.
type failingCommitStore struct {
	store.Store
	err error
}

func (s *failingCommitStore) Commit(context.Context, store.Fence, []store.Op) error { return s.err }

// stealingStore loses the staging claim to another owner just before the
// commit, as an expired lease taken over would: the commit is refused for
// its fence.
type stealingStore struct{ store.Store }

func (s *stealingStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	if err := s.Store.Release(ctx, f); err != nil {
		return err //nolint:wrapcheck // test
	}
	if _, err := s.Store.Claim(ctx, inst, "thief", time.Minute); err != nil {
		return err //nolint:wrapcheck // test
	}
	return s.Store.Commit(ctx, f, ops) //nolint:wrapcheck // test
}

// StageInput's refusals: content that changes between readings, an open
// that fails, an instance with a live owner, a claim lost before the
// commit, an upload swept before every attempt, an indeterminate commit
// error, and a name or media type an
// input may not have; none leaves the instance claimed or the content
// linked.
func TestStageInputFailures(t *testing.T) {
	large := bytes.Repeat([]byte("C"), agent.PublishInlineBytes+1)
	t.Run("changed", func(t *testing.T) {
		up := newUploadingStore()
		_, err := agent.StageInput(context.Background(), up, inst, "stager", "", "", (&opener{content: large, changed: true}).open)
		if err == nil || !strings.Contains(err.Error(), "changed between readings") {
			t.Fatalf("StageInput = %v; want the content changed", err)
		}
		wantNoStaged(t, up, large)
	})
	t.Run("open fails", func(t *testing.T) {
		up := newUploadingStore()
		if _, err := agent.StageInput(context.Background(), up, inst, "stager", "", "", (&opener{err: errors.New("no such file")}).open); err == nil {
			t.Fatal("StageInput succeeded")
		}
	})
	t.Run("live owner", func(t *testing.T) {
		s := memstore.New()
		if _, err := s.Claim(context.Background(), inst, "runner", time.Minute); err != nil {
			t.Fatal(err)
		}
		_, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", (&opener{content: []byte("x")}).open)
		if !errors.Is(err, agent.ErrStageClaim) || !errors.Is(err, store.ErrNotClaimable) {
			t.Fatalf("StageInput = %v; want ErrStageClaim and ErrNotClaimable", err)
		}
	})
	t.Run("claim lost", func(t *testing.T) {
		s := &stealingStore{Store: memstore.New()}
		_, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", (&opener{content: []byte("x")}).open)
		if !errors.Is(err, agent.ErrStageClaim) || !errors.Is(err, agent.ErrOwnershipLost) || !errors.Is(err, store.ErrOwnership) {
			t.Fatalf("StageInput = %v; want ErrStageClaim, ErrOwnershipLost and the store's ErrOwnership", err)
		}
		if _, _, aerr := s.Artifact(context.Background(), inst, digest([]byte("x"))); !errors.Is(aerr, store.ErrNotFound) {
			t.Fatalf("content linked after a lost claim: %v", aerr)
		}
		if own, oerr := s.Ownership(context.Background(), inst); oerr != nil || own.Owner != "thief" {
			t.Fatalf("the new owner's claim was released: %+v, %v", own, oerr)
		}
	})
	t.Run("swept every time", func(t *testing.T) {
		// Three attempts in all (ADR 0031, item 7), then the conflict.
		s := &sweepingStore{uploadingStore: newUploadingStore(), always: true}
		in, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", (&opener{content: large}).open)
		var ce *store.ConflictError
		if !errors.As(err, &ce) || ce.Kind != store.OpPutArtifact || s.uploads != 3 || in != (agent.Input{}) {
			t.Fatalf("StageInput = %+v, %v after %d uploads; want the conflict after 3", in, err, s.uploads)
		}
		wantNoStaged(t, s, large)
	})
	t.Run("indeterminate commit", func(t *testing.T) {
		cause := errors.New("connection reset")
		s := &failingCommitStore{Store: memstore.New(), err: cause}
		in, err := agent.StageInput(context.Background(), s, inst, "stager", "", "", (&opener{content: []byte("x")}).open)
		if !errors.Is(err, cause) || store.IsDefinite(err) || in != (agent.Input{}) {
			t.Fatalf("StageInput = %+v, %v; want the indeterminate error and no reference", in, err)
		}
		wantNoStaged(t, s, []byte("x"))
	})
	t.Run("bad name", func(t *testing.T) {
		o := &opener{content: []byte("x")}
		if _, err := agent.StageInput(context.Background(), memstore.New(), inst, "stager", "a/b", "", o.open); !errors.Is(err, agent.ErrInvalidInput) || o.opens != 0 {
			t.Fatalf("StageInput = %v after %d opens; want ErrInvalidInput before reading", err, o.opens)
		}
	})
}

func wantNoStaged(t testing.TB, s store.Store, content []byte) {
	t.Helper()
	if _, _, err := s.Artifact(context.Background(), inst, digest(content)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("content linked after a failed staging: %v", err)
	}
	if own, err := s.Ownership(context.Background(), inst); err != nil || own.Owner != "" {
		t.Fatalf("ownership = %+v, %v; want released", own, err)
	}
}
