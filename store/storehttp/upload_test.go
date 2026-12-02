package storehttp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
	"github.com/SnapdragonPartners/maestro-agents/store/storehttp"
)

// uploadStore is a memory store that accepts uploads, enough to drive the
// wire's upload route and the client's flow without Postgres: an upload is
// kept per (instance, digest) until a commit's uploaded put_artifact spends
// it, and a missing one is a put_artifact conflict, as the Postgres store
// answers (ADR 0028).
type uploadStore struct {
	store.Store
	mu      sync.Mutex
	uploads map[[2]string][]byte
	// sweeps is the number of commits before which every upload is
	// dropped, as a sweep removing pins would.
	sweeps   int
	uploaded int
	opened   int
	// corrupt makes OpenArtifact serve other content.
	corrupt bool
	// discard keeps no content: Upload only counts and checks it.
	discard bool
}

func newUploadStore() *uploadStore {
	return &uploadStore{Store: memstore.New(), uploads: map[[2]string][]byte{}}
}

func (u *uploadStore) Uploads() bool { return true }

func (u *uploadStore) Upload(ctx context.Context, f store.Fence, digest string, size int64, r io.Reader) error {
	own, err := u.Ownership(ctx, f.Instance)
	if err != nil {
		return err
	}
	if own.Owner != f.Owner || own.Epoch != f.Epoch || own.Owner == "" {
		return store.ErrOwnership
	}
	v := digestio.NewReader(r, digest, size)
	var data []byte
	if u.discard {
		_, err = io.Copy(io.Discard, v)
	} else {
		data, err = io.ReadAll(v)
	}
	if err != nil {
		if errors.Is(err, digestio.ErrMismatch) {
			return fmt.Errorf("%w: %w", store.ErrInvalid, err)
		}
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.uploads[[2]string{f.Instance, digest}] = data
	u.uploaded++
	return nil
}

func (u *uploadStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	u.mu.Lock()
	if u.sweeps > 0 {
		u.sweeps--
		clear(u.uploads)
	}
	resolved := make([]store.Op, len(ops))
	var spent [][2]string
	for i, op := range ops {
		resolved[i] = op
		if a := op.PutArtifact; a != nil && a.Uploaded {
			k := [2]string{f.Instance, a.Digest}
			content, ok := u.uploads[k]
			if !ok {
				u.mu.Unlock()
				return &store.ConflictError{Kind: store.OpPutArtifact, Op: i, Detail: "no upload"}
			}
			resolved[i] = store.PutArtifactOp(store.Artifact{Digest: a.Digest, MediaType: a.MediaType, Content: content})
			spent = append(spent, k)
		}
	}
	u.mu.Unlock()
	if err := u.Store.Commit(ctx, f, resolved); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, k := range spent {
		delete(u.uploads, k)
	}
	return nil
}

func (u *uploadStore) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	meta, content, err := u.Artifact(ctx, instance, digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.opened++
	if u.corrupt {
		content = bytes.Repeat([]byte{'x'}, len(content))
	}
	return meta, digestio.NewReadCloser(io.NopCloser(bytes.NewReader(content)), meta.Digest, meta.Size), nil
}

func (u *uploadStore) counts() (uploaded, opened int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.uploaded, u.opened
}

// countingHandler counts healthz requests, answering them while
// failHealth is set as a server whose store is unavailable does: 503 with
// a JSON body.
type countingHandler struct {
	http.Handler
	health     atomic.Int32
	failHealth atomic.Bool
}

func (c *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/healthz" {
		c.health.Add(1)
		if c.failHealth.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"version":"test","store":"unavailable","artifact_upload":true}`))
			return
		}
	}
	c.Handler.ServeHTTP(w, r)
}

type uploadEnv struct {
	inner *uploadStore
	c     *storehttp.Client
	h     *countingHandler
	rec   *recorder
	fence store.Fence
}

// newUploadEnv serves an uploadStore with instance "inst" claimed, to a
// client with the given upload threshold.
func newUploadEnv(t testing.TB, threshold int64, ho storehttp.HandlerOptions) uploadEnv {
	t.Helper()
	inner := newUploadStore()
	ctx := context.Background()
	_, _, err := inner.CreateRun(ctx, newRun("run", "inst"))
	must(t, err)
	own, err := inner.Claim(ctx, "inst", "owner", time.Hour)
	must(t, err)
	rec := &recorder{}
	ho.Authorizer, ho.Logger = rec, quiet
	h, err := storehttp.NewHandler(inner, ho)
	must(t, err)
	ch := &countingHandler{Handler: h}
	srv := httptest.NewServer(ch)
	t.Cleanup(srv.Close)
	c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{HTTPClient: srv.Client(), UploadThreshold: threshold})
	must(t, err)
	return uploadEnv{inner: inner, c: c, h: ch, rec: rec, fence: own.Fence()}
}

func artifactOp(content []byte) store.Op {
	return store.PutArtifactOp(store.Artifact{Digest: digest(content), MediaType: "application/octet-stream", Content: content})
}

func TestCommitUploadsAboveThreshold(t *testing.T) {
	e := newUploadEnv(t, 100, storehttp.HandlerOptions{})
	ctx := context.Background()
	big, small := bytes.Repeat([]byte("big "), 100), []byte("small")
	must(t, e.c.Commit(ctx, e.fence, []store.Op{artifactOp(big), artifactOp(small), artifactOp(big)}))
	if up, _ := e.inner.counts(); up != 1 {
		t.Fatalf("%d uploads, want 1 (the big artifact, once)", up)
	}
	for _, want := range [][]byte{big, small} {
		if _, got, err := e.c.Artifact(ctx, "inst", digest(want)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Artifact = %d bytes, %v", len(got), err)
		}
	}
	var sawUpload bool
	for _, call := range e.rec.take() {
		if call.Op == storehttp.OpUploadArtifact {
			sawUpload = true
			if call.Instance != "inst" || call.Fence == nil || *call.Fence != e.fence {
				t.Fatalf("upload authorized as %+v, want instance inst and the fence", call)
			}
		}
	}
	if !sawUpload {
		t.Fatal("the Authorizer saw no upload")
	}
	// healthz was read once, and the answer cached.
	must(t, e.c.Commit(ctx, e.fence, []store.Op{artifactOp(bytes.Repeat([]byte("other"), 100))}))
	if n := e.h.health.Load(); n != 1 {
		t.Fatalf("%d healthz reads, want 1", n)
	}
	if !e.c.Uploads() {
		t.Fatal("Client.Uploads() = false against a store that uploads")
	}
}

// Uploads answers true, uncached, while healthz fails, so a caller about
// to hold content in memory instead uploads and sees the server's failure
// (ADR 0029, item 1); only the server's answer that it accepts none is
// false, and that answer is cached.
func TestUploadsWhenHealthzFails(t *testing.T) {
	h, err := storehttp.NewHandler(memstore.New(), storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}, Logger: quiet})
	must(t, err)
	ch := &countingHandler{Handler: h}
	srv := httptest.NewServer(ch)
	t.Cleanup(srv.Close)
	c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{HTTPClient: srv.Client()})
	must(t, err)
	ch.failHealth.Store(true)
	for i := range 2 {
		if !c.Uploads() {
			t.Fatalf("Uploads() = false with healthz failing (read %d)", i+1)
		}
	}
	if n := ch.health.Load(); n != 2 {
		t.Fatalf("%d healthz reads, want 2: a failed read is not cached", n)
	}
	ch.failHealth.Store(false)
	for range 2 {
		if c.Uploads() {
			t.Fatal("Uploads() = true against a store without uploads")
		}
	}
	if n := ch.health.Load(); n != 3 {
		t.Fatalf("%d healthz reads, want 3: the server's answer is cached", n)
	}
}

// Upload sends nothing until healthz says the server accepts uploads:
// while healthz fails it is ErrUnavailable, indeterminate, never
// ErrInvalid, so a caller treats a server's ErrInvalid as final only when
// it really refused the upload (ADR 0029).
func TestUploadWaitsForHealthz(t *testing.T) {
	e := newUploadEnv(t, 100, storehttp.HandlerOptions{})
	ctx := context.Background()
	content := []byte("uploaded once healthz answers")
	e.h.failHealth.Store(true)
	err := e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content))
	if !errors.Is(err, storehttp.ErrUnavailable) || errors.Is(err, store.ErrInvalid) || store.IsDefinite(err) {
		t.Fatalf("Upload with healthz failing = %v; want indeterminate ErrUnavailable", err)
	}
	if up, _ := e.inner.counts(); up != 0 {
		t.Fatalf("%d uploads reached the store, want none", up)
	}
	e.h.failHealth.Store(false)
	must(t, e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content)))
	if up, _ := e.inner.counts(); up != 1 {
		t.Fatalf("%d uploads, want 1", up)
	}
}

// decorated is a host's store wrapping a Client, forwarding the uploads
// probe (storehttp.UploadsProber) as well as store.Uploader.
type decorated struct {
	store.Store
	c *storehttp.Client
}

func (d decorated) Uploads() bool { return d.c.Uploads() }

func (d decorated) Upload(ctx context.Context, f store.Fence, digest string, size int64, r io.Reader) error {
	return d.c.Upload(ctx, f, digest, size, r) //nolint:wrapcheck // forwarded
}

func (d decorated) ProbeUploads(ctx context.Context) (bool, error) {
	return d.c.ProbeUploads(ctx) //nolint:wrapcheck // forwarded
}

// A handler in front of another server passes on that it cannot tell
// whether uploads are accepted, as an unavailable healthz, so the client
// behind it never caches a guess: once the far server answers, the
// client sees its answer (ADR 0029). A host's store wrapping the Client
// keeps this by forwarding ProbeUploads.
func TestUploadsThroughProxy(t *testing.T) {
	for _, wrap := range []struct {
		name string
		fn   func(*storehttp.Client) store.Store
	}{
		{"client", func(c *storehttp.Client) store.Store { return c }},
		{"decorated", func(c *storehttp.Client) store.Store { return decorated{Store: c, c: c} }},
	} {
		t.Run(wrap.name, func(t *testing.T) {
			far, err := storehttp.NewHandler(memstore.New(), storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}, Logger: quiet})
			must(t, err)
			fch := &countingHandler{Handler: far}
			fsrv := httptest.NewServer(fch)
			t.Cleanup(fsrv.Close)
			upstream, err := storehttp.NewClient(fsrv.URL, storehttp.ClientOptions{HTTPClient: fsrv.Client()})
			must(t, err)
			proxy, err := storehttp.NewHandler(wrap.fn(upstream), storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}, Logger: quiet})
			must(t, err)
			psrv := httptest.NewServer(proxy)
			t.Cleanup(psrv.Close)
			c, err := storehttp.NewClient(psrv.URL, storehttp.ClientOptions{HTTPClient: psrv.Client()})
			must(t, err)
			fch.failHealth.Store(true)
			if h, err := c.Health(context.Background()); err != nil || h.Store != "unavailable" || h.ArtifactUpload {
				t.Fatalf("proxy Health = %+v, %v; want unavailable, no artifact_upload", h, err)
			}
			if !c.Uploads() {
				t.Fatal("Uploads() = false while the far server's healthz fails")
			}
			fch.failHealth.Store(false)
			if c.Uploads() {
				t.Fatal("Uploads() = true after the far server answered that it takes none")
			}
		})
	}
}

// A client never uploads with a negative threshold, nor to a server whose
// store accepts no uploads.
func TestCommitWithoutUploads(t *testing.T) {
	e := newUploadEnv(t, -1, storehttp.HandlerOptions{})
	must(t, e.c.Commit(context.Background(), e.fence, []store.Op{artifactOp(bytes.Repeat([]byte("x"), 1<<20))}))
	if up, _ := e.inner.counts(); up != 0 || e.h.health.Load() != 0 {
		t.Fatalf("%d uploads, %d healthz reads; want none", up, e.h.health.Load())
	}

	inner := memstore.New()
	ctx := context.Background()
	_, _, err := inner.CreateRun(ctx, newRun("run", "inst"))
	must(t, err)
	own, err := inner.Claim(ctx, "inst", "owner", time.Hour)
	must(t, err)
	h, err := storehttp.NewHandler(inner, storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}, Logger: quiet})
	must(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{HTTPClient: srv.Client(), UploadThreshold: 1})
	must(t, err)
	health, err := c.Health(ctx)
	if err != nil || health.ArtifactUpload {
		t.Fatalf("Health = %+v, %v; want no artifact_upload", health, err)
	}
	content := []byte("travels in the commit")
	must(t, c.Commit(ctx, own.Fence(), []store.Op{artifactOp(content)}))
	if _, got, err := inner.Artifact(ctx, "inst", digest(content)); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("Artifact = %q, %v", got, err)
	}
	if err := c.Upload(ctx, own.Fence(), digest(content), int64(len(content)), bytes.NewReader(content)); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Upload to a store without uploads = %v, want ErrInvalid", err)
	}
}

// A sweep removing an upload before its commit: the client uploads again
// and retries, three attempts in all.
func TestCommitRetriesSweptUploads(t *testing.T) {
	ctx := context.Background()
	content := bytes.Repeat([]byte("swept"), 100)

	e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
	e.inner.sweeps = 1
	must(t, e.c.Commit(ctx, e.fence, []store.Op{artifactOp(content)}))
	if up, _ := e.inner.counts(); up != 2 {
		t.Fatalf("%d uploads, want 2", up)
	}

	e = newUploadEnv(t, 1, storehttp.HandlerOptions{})
	e.inner.sweeps = 10
	err := e.c.Commit(ctx, e.fence, []store.Op{artifactOp(content)})
	var ce *store.ConflictError
	if !errors.As(err, &ce) || ce.Kind != store.OpPutArtifact {
		t.Fatalf("Commit = %v, want a put_artifact conflict", err)
	}
	if up, _ := e.inner.counts(); up != 3 {
		t.Fatalf("%d uploads, want 3", up)
	}

	// An operation the caller marked uploaded is not retried: the client
	// does not hold its content.
	e = newUploadEnv(t, 1, storehttp.HandlerOptions{})
	must(t, e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content)))
	e.inner.sweeps = 1
	err = e.c.Commit(ctx, e.fence, []store.Op{store.PutArtifactOp(store.Artifact{Digest: digest(content), MediaType: "text/plain", Uploaded: true})})
	if !errors.As(err, &ce) {
		t.Fatalf("Commit of a swept caller upload = %v, want the conflict", err)
	}
	must(t, e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content)))
	must(t, e.c.Commit(ctx, e.fence, []store.Op{store.PutArtifactOp(store.Artifact{Digest: digest(content), MediaType: "text/plain", Uploaded: true})}))
}

func TestUploadRoute(t *testing.T) {
	ctx := context.Background()
	content := []byte("route content")
	d := digest(content)
	e := newUploadEnv(t, 1, storehttp.HandlerOptions{MaxUploadBytes: 64})

	moved := e.fence
	moved.Epoch++
	if err := e.c.Upload(ctx, moved, d, int64(len(content)), bytes.NewReader(content)); !errors.Is(err, store.ErrOwnership) {
		t.Fatalf("Upload with a moved fence = %v, want ErrOwnership", err)
	}
	if err := e.c.Upload(ctx, e.fence, d, int64(len(content)), strings.NewReader("other content")); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Upload of other content = %v, want ErrInvalid", err)
	}
	big := bytes.Repeat([]byte("x"), 65)
	err := e.c.Upload(ctx, e.fence, digest(big), int64(len(big)), bytes.NewReader(big))
	var re *storehttp.RemoteError
	if !errors.Is(err, store.ErrInvalid) || !errors.As(err, &re) || re.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("Upload over MaxUploadBytes = %v, want ErrInvalid with 413", err)
	}
	e.rec.allow = func(c storehttp.Call) error {
		if c.Op == storehttp.OpUploadArtifact {
			return errors.New("no uploads for you")
		}
		return nil
	}
	if err := e.c.Upload(ctx, e.fence, d, int64(len(content)), bytes.NewReader(content)); !errors.Is(err, storehttp.ErrForbidden) {
		t.Fatalf("refused Upload = %v, want ErrForbidden", err)
	}
	e.rec.allow = nil
	if err := e.c.Upload(ctx, e.fence, d, int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if up, _ := e.inner.counts(); up != 1 {
		t.Fatalf("%d uploads reached the store, want 1", up)
	}
}

// Raw upload requests the client never sends are refused before the store.
func TestRawUploadRequests(t *testing.T) {
	e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
	content := []byte("raw")
	path := "/v1/instances/inst/artifacts/" + digest(content)
	fenceQ := fmt.Sprintf("?owner=%s&epoch=%d", e.fence.Owner, e.fence.Epoch)
	for _, tc := range []struct {
		name, query, ct string
		chunked         bool
	}{
		{"no fence", "", "application/octet-stream", false},
		{"no epoch", "?owner=owner", "application/octet-stream", false},
		{"unknown parameter", fenceQ + "&x=1", "application/octet-stream", false},
		{"bad epoch", "?owner=owner&epoch=-1", "application/octet-stream", false},
		{"not octet-stream", fenceQ, "text/plain", false},
		{"no Content-Length", fenceQ, "application/octet-stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = bytes.NewReader(content)
			if tc.chunked {
				body = io.MultiReader(bytes.NewReader(content))
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, e.c.BaseURLForTest()+path+tc.query, body)
			must(t, err)
			req.Header.Set("Content-Type", tc.ct)
			resp, err := http.DefaultClient.Do(req)
			must(t, err)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", resp.StatusCode)
			}
			if up, _ := e.inner.counts(); up != 0 {
				t.Fatal("a refused upload reached the store")
			}
		})
	}
}

// An uploaded put_artifact travels without a part, in a JSON or multipart
// commit; a part for one is refused.
func TestUploadedCommitShapes(t *testing.T) {
	e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
	ctx := context.Background()
	content := []byte("uploaded")
	uploaded := store.PutArtifactOp(store.Artifact{Digest: digest(content), MediaType: "text/plain", Uploaded: true})
	post := func(ct string, body []byte) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.c.BaseURLForTest()+"/v1/instances/inst/commit", bytes.NewReader(body))
		must(t, err)
		req.Header.Set("Content-Type", ct)
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	must(t, e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content)))
	body, err := json.Marshal(map[string]any{"fence": e.fence, "ops": []store.Op{uploaded}})
	must(t, err)
	if status := post("application/json", body); status != http.StatusOK {
		t.Fatalf("JSON commit of an uploaded artifact: status %d", status)
	}
	must(t, e.c.Upload(ctx, e.fence, digest(content), int64(len(content)), bytes.NewReader(content)))
	mp, ct := multipartBody(t, []part{jsonPart(t, map[string]any{"fence": e.fence, "ops": []store.Op{uploaded}}), artifactPart(digest(content), content)})
	if status := post(ct, mp); status != http.StatusBadRequest {
		t.Fatalf("a part for an uploaded artifact: status %d, want 400", status)
	}
	withContent, err := json.Marshal(map[string]any{"fence": e.fence, "ops": []any{map[string]any{"kind": "put_artifact",
		"put_artifact": map[string]any{"digest": digest(content), "media_type": "text/plain", "uploaded": true, "content": "eA=="}}}})
	must(t, err)
	if status := post("application/json", withContent); status != http.StatusBadRequest {
		t.Fatalf("an uploaded artifact with content: status %d, want 400", status)
	}
}

func TestOpenArtifactStreams(t *testing.T) {
	e := newUploadEnv(t, -1, storehttp.HandlerOptions{})
	ctx := context.Background()
	content := bytes.Repeat([]byte("stream "), 1000)
	must(t, e.c.Commit(ctx, e.fence, []store.Op{artifactOp(content)}))
	meta, rc, err := e.c.OpenArtifact(ctx, "inst", digest(content))
	must(t, err)
	got, err := io.ReadAll(rc)
	must(t, err)
	must(t, rc.Close())
	if !bytes.Equal(got, content) || meta.Size != int64(len(content)) {
		t.Fatalf("OpenArtifact read %d bytes, meta %+v", len(got), meta)
	}
	if _, opened := e.inner.counts(); opened != 1 {
		t.Fatalf("the handler opened %d artifacts, want 1 (streamed)", opened)
	}
	if _, _, err = e.c.OpenArtifact(ctx, "inst", digest([]byte("never stored"))); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("OpenArtifact of an unknown digest = %v, want ErrNotFound", err)
	}
	// Content that fails its check mid-stream breaks the response: the
	// reader never reaches io.EOF.
	e.inner.corrupt = true
	_, rc, err = e.c.OpenArtifact(ctx, "inst", digest(content))
	must(t, err)
	if _, err := io.ReadAll(rc); err == nil {
		t.Fatal("reading corrupt content to its end succeeded")
	}
	_ = rc.Close()
	if _, _, err := e.c.Artifact(ctx, "inst", digest(content)); err == nil || store.IsDefinite(err) {
		t.Fatalf("Artifact of corrupt content = %v, want an indeterminate error", err)
	}
}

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

// An upload streams through the client and the handler: 64 MiB across the
// wire allocates a small fraction of it (ADR 0028).
func TestLargeUploadStreams(t *testing.T) {
	const size = 64 << 20
	e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
	e.inner.discard = true
	h := sha256.New()
	_, err := io.Copy(h, io.LimitReader(&pattern{}, size))
	must(t, err)
	d := hex.EncodeToString(h.Sum(nil))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	must(t, e.c.Upload(context.Background(), e.fence, d, size, io.LimitReader(&pattern{}, size)))
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > size/8 {
		t.Fatalf("uploading %d bytes allocated %d bytes", size, alloc)
	}
}

// The client never judges content for the server (round 3): an operation
// whose content does not match its digest is refused in operation order,
// as in process, even when another operation uploaded the digest, and
// nothing in the commit applies; so is an uploaded one carrying content.
func TestCommitDoesNotHideInvalidContent(t *testing.T) {
	content := bytes.Repeat([]byte("valid "), 100)
	bad := store.PutArtifactOp(store.Artifact{Digest: digest(content), MediaType: "text/plain", Content: []byte("not the content")})
	object := store.PutObjectJSON("ns", "k", 0, json.RawMessage(`1`))
	for name, ops := range map[string][]store.Op{
		"same digest, other content": {object, artifactOp(content), bad},
		"bad content first":          {object, bad, artifactOp(content)},
		"uploaded with content": {object, store.PutArtifactOp(store.Artifact{
			Digest: digest(content), MediaType: "text/plain", Content: content, Uploaded: true,
		})},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
			ctx := t.Context()
			if err := e.c.Commit(ctx, e.fence, ops); !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("Commit = %v, want ErrInvalid", err)
			}
			if _, ok, _ := e.inner.Object(ctx, "ns", "k"); ok {
				t.Fatal("a refused commit applied its object write")
			}
			if _, _, err := e.inner.Artifact(ctx, "inst", digest(content)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Artifact = %v, want ErrNotFound", err)
			}
		})
	}
}

// Upload refuses a reader longer or shorter than its size, as the store
// does, and the server records nothing (round 4).
func TestUploadExactSize(t *testing.T) {
	content := []byte("exact content")
	for name, c := range map[string]struct {
		r    io.Reader
		size int64
		d    string
	}{
		"valid prefix, then more": {io.MultiReader(bytes.NewReader(content), strings.NewReader("extra")), int64(len(content)), digest(content)},
		"one byte more":           {bytes.NewReader(append(append([]byte{}, content...), '!')), int64(len(content)), digest(content)},
		"shorter":                 {bytes.NewReader(content[:5]), int64(len(content)), digest(content)},
		"size zero, not empty":    {strings.NewReader("x"), 0, digest(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
			if err := e.c.Upload(t.Context(), e.fence, c.d, c.size, c.r); !errors.Is(err, store.ErrInvalid) || !store.IsDefinite(err) {
				t.Fatalf("Upload = %v, want definite ErrInvalid", err)
			}
			if up, _ := e.inner.counts(); up != 0 {
				t.Fatalf("%d uploads reached the store, want 0", up)
			}
		})
	}
	e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
	for _, r := range []io.Reader{bytes.NewReader(content), iotest.OneByteReader(bytes.NewReader(content))} {
		if err := e.c.Upload(t.Context(), e.fence, digest(content), int64(len(content)), r); err != nil {
			t.Fatalf("Upload of exact content: %v", err)
		}
	}
	if err := e.c.Upload(t.Context(), e.fence, digest(nil), 0, strings.NewReader("")); err != nil {
		t.Fatalf("Upload of empty content: %v", err)
	}
}

// A reader that fails, even after its declared bytes, fails the upload
// with its error, as the store's own check does, and nothing is recorded
// (round 5).
func TestUploadSourceErrors(t *testing.T) {
	boom := errors.New("boom")
	content := []byte("declared bytes")
	for name, c := range map[string]struct {
		r    io.Reader
		size int64
		d    string
	}{
		"after the declared bytes": {io.MultiReader(bytes.NewReader(content), iotest.ErrReader(boom)), int64(len(content)), digest(content)},
		"with the last byte":       {iotest.DataErrReader(io.MultiReader(bytes.NewReader(content), iotest.ErrReader(boom))), int64(len(content)), digest(content)},
		"midway":                   {io.MultiReader(bytes.NewReader(content[:4]), iotest.ErrReader(boom)), int64(len(content)), digest(content)},
		"size zero":                {iotest.ErrReader(boom), 0, digest(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t, 1, storehttp.HandlerOptions{})
			err := e.c.Upload(t.Context(), e.fence, c.d, c.size, c.r)
			if !errors.Is(err, boom) || store.IsDefinite(err) {
				t.Fatalf("Upload = %v, want the reader's error, indeterminate", err)
			}
			if up, _ := e.inner.counts(); up != 0 {
				t.Fatalf("%d uploads reached the store, want 0", up)
			}
		})
	}
}
