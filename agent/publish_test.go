package agent_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

// pubData is the publisher agent's state data: the names to publish, one
// step each, and how many it has published.
type pubData struct {
	Names []string `json:"names"`
	I     int      `json:"i"`
}

// pubContent is the content the publisher publishes under name.
func pubContent(name string) []byte { return []byte("content of " + name) }

// publisherType publishes the trigger's names, one per step, each
// returned by publish; a step's names may be a comma-separated list.
func publisherType(publish func(ctx context.Context, env *agent.Env, name string) ([]agent.Publication, error)) *agent.Type[pubData] {
	if publish == nil {
		publish = func(_ context.Context, _ *agent.Env, name string) ([]agent.Publication, error) {
			var out []agent.Publication
			for n := range strings.SplitSeq(name, ",") {
				p, err := agent.PublishBytes(n, "text/plain; charset=utf-8", pubContent(n))
				if err != nil {
					return nil, err
				}
				out = append(out, p)
			}
			return out, nil
		}
	}
	return &agent.Type[pubData]{
		Name:     "counter",
		Version:  "1",
		Triggers: []string{agent.TriggerOneShot},
		Initial:  "publish",
		Init: func(_ context.Context, env *agent.Env) (pubData, error) {
			var d pubData
			err := json.Unmarshal(env.Trigger(), &d)
			return d, err
		},
		States: []agent.State[pubData]{
			{Name: "publish", Next: []string{"publish", "done"}, Code: func(ctx context.Context, env *agent.Env, d pubData) (agent.Transition[pubData], error) {
				pubs, err := publish(ctx, env, d.Names[d.I])
				if err != nil {
					return agent.Transition[pubData]{}, err
				}
				d.I++
				to := "publish"
				if d.I == len(d.Names) {
					to = "done"
				}
				return agent.Transition[pubData]{To: to, Data: d, Publish: pubs}, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func pubTrigger(names ...string) string {
	raw, _ := json.Marshal(pubData{Names: names})
	return string(raw)
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func artifactNames(as []agent.ArtifactStatus) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Name
	}
	return out
}

// recordedPublications are the run's artifact_published entries, from the
// whole record.
func recordedPublications(t testing.TB, s store.Store, run string) []agent.ArtifactStatus {
	t.Helper()
	out := []agent.ArtifactStatus{}
	for _, e := range entries(t, s, run) {
		if e.Kind == agent.EntryArtifactPublished {
			p := payload[agent.ArtifactPublished](t, e)
			out = append(out, agent.ArtifactStatus{Name: p.Name, MediaType: p.MediaType, Digest: p.Digest, Size: p.Size})
		}
	}
	return out
}

// checkpointPublished returns the latest checkpoint's publications.
func checkpointPublished(t testing.TB, s store.Store) []agent.ArtifactStatus {
	t.Helper()
	cp, ok, err := s.LatestCheckpoint(context.Background(), inst)
	if err != nil || !ok {
		t.Fatalf("LatestCheckpoint = %v, %v", ok, err)
	}
	var cs struct {
		Published []agent.ArtifactStatus `json:"published"`
	}
	if err := json.Unmarshal(cp.State, &cs); err != nil {
		t.Fatal(err)
	}
	if cs.Published == nil {
		cs.Published = []agent.ArtifactStatus{}
	}
	return cs.Published
}

// A code state's publications commit with its transition, each a
// put_artifact and an artifact_published entry after the transition entry;
// the status lists them in order, while the run is in progress and once it
// has ended, and the content reads with the run's instance.
func TestPublishFromCodeState(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		createRun(t, s, "r1", pubTrigger("a.txt", "b.txt,c.txt", "d.txt"))
		c := agent.NewController(s, registry(t, publisherType(nil)))
		out, err := activate(context.Background(), c, claim(t, s), "r1", 2)
		if err != nil || out.Status != store.StatusRunnable {
			t.Fatalf("first activation = %+v, %v", out, err)
		}
		// In progress: the checkpoint covers both steps' publications.
		if got := artifactNames(status(t, s, "r1").Artifacts); !slices.Equal(got, []string{"a.txt", "b.txt", "c.txt"}) {
			t.Fatalf("artifacts in progress = %v", got)
		}
		cp, ok, err := s.LatestCheckpoint(context.Background(), inst)
		if err != nil || !ok || !strings.Contains(string(cp.State), `"published":[`) {
			t.Fatalf("checkpoint = %s, %v, %v; want it to carry the publications", cp.State, ok, err)
		}
		out, err = activate(context.Background(), c, claim(t, s), "r1", 0)
		if err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("second activation = %+v, %v", out, err)
		}
		st := status(t, s, "r1")
		want := recordedPublications(t, s, "r1")
		if !slices.Equal(st.Artifacts, want) || !slices.Equal(artifactNames(want), []string{"a.txt", "b.txt", "c.txt", "d.txt"}) {
			t.Fatalf("artifacts = %+v, recorded %+v", st.Artifacts, want)
		}
		for _, a := range st.Artifacts {
			meta, content, err := s.Artifact(context.Background(), inst, a.Digest)
			if err != nil || !bytes.Equal(content, pubContent(a.Name)) || meta.MediaType != a.MediaType ||
				a.Size != int64(len(content)) || a.Digest != digest(content) {
				t.Fatalf("artifact %+v = %+v, %q, %v", a, meta, content, err)
			}
		}
		// Each publication follows its transition entry, in the same step.
		es := entries(t, s, "r1")
		for i, e := range es {
			if e.Kind != agent.EntryArtifactPublished {
				continue
			}
			j := i - 1
			for es[j].Kind == agent.EntryArtifactPublished {
				j--
			}
			if es[j].Kind != agent.EntryTransition || es[j].Step != e.Step {
				t.Fatalf("entry %d (%s) follows %s at step %d", e.Seq, e.Kind, es[j].Kind, es[j].Step)
			}
		}
	})
}

// A publication ADR 0029 item 3 refuses fails the run with state_error
// from a code state, before anything of the step commits.
func TestPublishRefusedFromCodeState(t *testing.T) {
	zero := func(context.Context, *agent.Env, string) ([]agent.Publication, error) {
		return []agent.Publication{{}}, nil
	}
	tooMany := func(context.Context, *agent.Env, string) ([]agent.Publication, error) {
		out := make([]agent.Publication, agent.MaxPublished+1)
		for i := range out {
			out[i], _ = agent.PublishBytes(fmt.Sprintf("f%d", i), "text/plain", nil)
		}
		return out, nil
	}
	cases := map[string]struct {
		publish func(context.Context, *agent.Env, string) ([]agent.Publication, error)
		names   []string
		want    string
	}{
		"repeated in a later step": {names: []string{"a", "b", "a"}, want: `already published "a"`},
		"repeated in one step":     {names: []string{"a,b,a"}, want: `already published "a"`},
		"not made by the runtime":  {publish: zero, names: []string{"x"}, want: "not made by PublishBytes"},
		"too many":                 {publish: tooMany, names: []string{"x"}, want: "limit of 1024"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createRun(t, s, "r1", pubTrigger(tc.names...))
			out, err := activate(context.Background(), agent.NewController(s, registry(t, publisherType(tc.publish))), claim(t, s), "r1", 0)
			if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, tc.want) {
				t.Fatalf("outcome = %+v, %v; want state_error naming %q", out, err, tc.want)
			}
			// Only the steps before the refused one published.
			got := artifactNames(status(t, s, "r1").Artifacts)
			if want := uniqueSteps(tc.names); !slices.Equal(got, want) {
				t.Fatalf("artifacts = %v, want %v", got, want)
			}
		})
	}
}

// uniqueSteps returns the names the steps before the first refused one
// publish.
func uniqueSteps(steps []string) []string {
	out := []string{}
	for _, step := range steps {
		names := strings.Split(step, ",")
		seen := slices.Clone(out)
		for _, n := range names {
			if n == "x" || slices.Contains(seen, n) {
				return out
			}
			seen = append(seen, n)
		}
		out = seen
	}
	return out
}

func TestPublicationNames(t *testing.T) {
	ok := []string{"a.csv", "statement 2026-Q3 (final).pdf", "ünïcödé.txt", strings.Repeat("n", agent.MaxPublicationName), "..."}
	for _, n := range ok {
		p, err := agent.PublishBytes(n, "text/csv", []byte("x"))
		if err != nil || p.Name() != n || p.MediaType() != "text/csv" || p.Size() != 1 || p.Digest() != digest([]byte("x")) {
			t.Errorf("PublishBytes(%q) = %+v, %v", n, p, err)
		}
	}
	bad := []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", "a\x7fb", "a\u0085b", "bad\xff", strings.Repeat("n", agent.MaxPublicationName+1)}
	for _, n := range bad {
		if _, err := agent.PublishBytes(n, "text/csv", nil); !errors.Is(err, agent.ErrInvalidPublication) {
			t.Errorf("PublishBytes(%q) = %v, want ErrInvalidPublication", n, err)
		}
	}
	for _, mt := range []string{"", "text", "text/csv; =x", "text/\xff", "text/" + strings.Repeat("x", agent.MaxPublicationName)} {
		if _, err := agent.PublishBytes("a", mt, nil); !errors.Is(err, agent.ErrInvalidPublication) {
			t.Errorf("PublishBytes media type %q = %v, want ErrInvalidPublication", mt, err)
		}
	}
	var env agent.Env
	if _, err := env.Publish(context.Background(), "a/b", "text/csv", nil); !errors.Is(err, agent.ErrInvalidPublication) {
		t.Errorf("Env.Publish of a bad name = %v", err)
	}
	if _, err := env.Publish(context.Background(), "a", "text/csv", nil); !errors.Is(err, agent.ErrInvalidPublication) {
		t.Errorf("Env.Publish with no content = %v", err)
	}
}

// publishTools are the ledger agent's tools with record publishing
// item-<item>.txt with each item, as an atomic local transaction.
func publishTools(execs *execLog) []agent.Tool[ledgerData] {
	tools := ledgerTools(execs)
	rec := tools[1].Execute
	tools[1].Execute = func(ctx context.Context, c *agent.Call[ledgerData]) (agent.Result[ledgerData], error) {
		res, err := rec(ctx, c)
		if err != nil || res.IsError {
			return res, err
		}
		var args struct {
			Item string `json:"item"`
		}
		_ = json.Unmarshal(c.ToolCall.Parameters, &args)
		name := "item-" + args.Item + ".txt"
		p, err := agent.PublishBytes(name, "text/plain", pubContent(name))
		if err != nil {
			return res, err
		}
		res.Publish = []agent.Publication{p}
		return res, nil
	}
	return tools
}

// An atomic local transaction's publications commit with its result, and
// survive a crash at every commit: the status, read from the checkpoint
// and the tail, always lists what the whole record holds, and the
// continued run publishes each item exactly once.
func TestPublishFromToolAcrossCrashes(t *testing.T) {
	want := []string{"item-a.txt", "item-b.txt", "item-c.txt"}
	total := func() int {
		s := &countingStore{Store: memstore.New()}
		createLedgerRun(t, s)
		execs := &execLog{}
		out, err := activateWith(context.Background(), agent.NewController(s, registry(t, ledgerType(execs, publishTools(execs)...))), claim(t, s), scripted(ledgerScript), 0)
		if err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
		if got := artifactNames(status(t, s, "r1").Artifacts); !slices.Equal(got, want) {
			t.Fatalf("artifacts = %v, want %v", got, want)
		}
		return s.n
	}()
	sawTail := false
	for _, landing := range []bool{false, true} {
		for at := 2; at <= total; at++ {
			t.Run(fmt.Sprintf("commit-%d-landing-%t", at, landing), func(t *testing.T) {
				b := newBackend(t, "memstore")
				s := b.open()
				createLedgerRun(t, s)
				execs := &execLog{}
				reg := registry(t, ledgerType(execs, publishTools(execs)...))
				cs := &crashStore{Store: s, at: at, landing: landing}
				if _, err := activateWith(context.Background(), agent.NewController(cs, reg), claim(t, s), scripted(ledgerScript), 0); !errors.Is(err, agent.ErrStoreFailure) {
					t.Fatalf("crashed activation = %v", err)
				}
				st := status(t, s, "r1")
				if rec := recordedPublications(t, s, "r1"); !slices.Equal(st.Artifacts, rec) {
					t.Fatalf("status artifacts = %v, record holds %v", st.Artifacts, rec)
				}
				cp, _, err := s.LatestCheckpoint(context.Background(), inst)
				if err != nil {
					t.Fatal(err)
				}
				es := entries(t, s, "r1")
				terminal := runRecord(t, s, "r1").Status.Terminal()
				if !terminal && countKind(es[cp.RecordSeq:], agent.EntryArtifactPublished) > 0 {
					sawTail = true
				}
				if terminal {
					return
				}
				// Release the crashed activation's claim and continue.
				if rerr := s.Release(context.Background(), ownershipFence(t, s)); rerr != nil {
					t.Fatal(rerr)
				}
				out, err := activateWith(context.Background(), agent.NewController(s, reg), claim(t, s), scripted(ledgerScript), 0)
				if err != nil || out.Status != store.StatusSucceeded {
					t.Fatalf("continued activation = %+v, %v", out, err)
				}
				if got := artifactNames(status(t, s, "r1").Artifacts); !slices.Equal(got, want) {
					t.Fatalf("artifacts = %v, want %v", got, want)
				}
				rec := recordedPublications(t, s, "r1")
				if !slices.Equal(artifactNames(rec), want) {
					t.Fatalf("recorded = %v, want %v", rec, want)
				}
				// The final checkpoint carries every publication, the
				// crashed activation's tail included.
				if got := checkpointPublished(t, s); !slices.Equal(got, rec) {
					t.Fatalf("final checkpoint's publications = %v, want %v", got, rec)
				}
			})
		}
	}
	if !sawTail {
		t.Fatal("no crash point left a publication past the checkpoint")
	}
}

// A publication from a tool that is not an atomic local transaction, or a
// repeated name, fails the run with tool_error.
func TestPublishRefusedFromTool(t *testing.T) {
	cases := map[string]struct {
		tools  func(*execLog) []agent.Tool[ledgerData]
		script []llms.ChatResponse
		want   string
	}{
		"not atomic local": {
			tools: func(execs *execLog) []agent.Tool[ledgerData] {
				tools := publishTools(execs)
				tools[1].Contract = ""
				tools[1].Effect = agent.EffectRead
				return tools
			},
			script: ledgerScript,
			want:   "only an atomic local transaction may",
		},
		"repeated": {
			tools:  publishTools,
			script: []llms.ChatResponse{callsResp(tc("c1", "record", `{"item":"a"}`), tc("c2", "record", `{"item":"a"}`))},
			want:   `already published "item-a.txt"`,
		},
	}
	for name, tcase := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createLedgerRun(t, s)
			execs := &execLog{}
			out, err := activateWith(context.Background(), agent.NewController(s, registry(t, ledgerType(execs, tcase.tools(execs)...))), claim(t, s), scripted(tcase.script), 0)
			if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonToolError || !strings.Contains(out.Detail, tcase.want) {
				t.Fatalf("outcome = %+v, %v; want tool_error naming %q", out, err, tcase.want)
			}
		})
	}
}

// uploadingStore is a memory store that takes uploads (ADR 0028): an
// upload is checked and held for the fenced instance, and a commit's
// uploaded put_artifact is given the held content, as a store with a blob
// backend links it.
type uploadingStore struct {
	store.Store
	err     error
	held    map[string][]byte
	fences  []store.Fence
	uploads int
	mu      sync.Mutex
	off     bool
	// offOnRefusal turns uploads off when Upload returns err, as a wire
	// client does once a server says it takes none.
	offOnRefusal bool
}

func newUploadingStore() *uploadingStore {
	return &uploadingStore{Store: memstore.New(), held: map[string][]byte{}}
}

func (u *uploadingStore) Uploads() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.off
}

func (u *uploadingStore) Upload(_ context.Context, f store.Fence, d string, size int64, r io.Reader) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.uploads++
	u.fences = append(u.fences, f)
	if u.err != nil {
		u.off = u.off || u.offOnRefusal
		return u.err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalid, err)
	}
	if int64(len(b)) != size || digest(b) != d {
		return fmt.Errorf("%w: content does not match", store.ErrInvalid)
	}
	u.held[f.Instance+"/"+d] = b
	return nil
}

func (u *uploadingStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	u.mu.Lock()
	out := make([]store.Op, len(ops))
	for i, op := range ops {
		out[i] = op
		if a := op.PutArtifact; a != nil && a.Uploaded {
			b, ok := u.held[f.Instance+"/"+a.Digest]
			if !ok {
				u.mu.Unlock()
				return &store.ConflictError{Kind: store.OpPutArtifact}
			}
			out[i] = store.PutArtifactOp(store.Artifact{Digest: a.Digest, MediaType: a.MediaType, Content: b})
		}
	}
	u.mu.Unlock()
	return u.Store.Commit(ctx, f, out) //nolint:wrapcheck // a pass-through
}

// opener opens content, counting its openings; changed makes the second
// opening read other bytes.
type opener struct {
	content []byte
	err     error
	opens   int
	changed bool
}

func (o *opener) open() (io.ReadCloser, error) {
	o.opens++
	if o.err != nil {
		return nil, o.err
	}
	if o.changed && o.opens > 1 {
		c := bytes.Clone(o.content)
		c[0] ^= 1
		return io.NopCloser(bytes.NewReader(c)), nil
	}
	return io.NopCloser(bytes.NewReader(o.content)), nil
}

// streamType publishes one artifact through Env.Publish, recording each
// commit's put_artifact.
func streamType(o *opener) *agent.Type[pubData] {
	return publisherType(func(ctx context.Context, env *agent.Env, name string) ([]agent.Publication, error) {
		p, err := env.Publish(ctx, name, "application/pdf", o.open)
		if err != nil {
			return nil, err
		}
		return []agent.Publication{p}, nil
	})
}

// recordingStore records each commit's put_artifact operations for
// publications.
type recordingStore struct {
	store.Store
	arts []store.Artifact
}

func (r *recordingStore) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	for _, op := range ops {
		if a := op.PutArtifact; a != nil && a.MediaType == "application/pdf" {
			r.arts = append(r.arts, *a)
		}
	}
	return r.Store.Commit(ctx, f, ops) //nolint:wrapcheck // a pass-through
}

// Env.Publish keeps content of at most PublishInlineBytes, or any content
// when the store takes no uploads, in the commit, reading it once; larger
// content it uploads under the activation's fence, reading it twice, and
// the commit links it as uploaded.
func TestEnvPublish(t *testing.T) {
	small := bytes.Repeat([]byte("s"), agent.PublishInlineBytes)
	large := bytes.Repeat([]byte("L"), agent.PublishInlineBytes+1)
	cases := map[string]struct {
		content           []byte
		off               bool
		opens, uploads    int
		uploaded, nostore bool
	}{
		"small":                  {content: small, opens: 1},
		"empty":                  {content: []byte{}, opens: 1},
		"large":                  {content: large, opens: 2, uploads: 1, uploaded: true},
		"large, uploads off":     {content: large, off: true, opens: 1},
		"large, not an uploader": {content: large, nostore: true, opens: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			up := newUploadingStore()
			up.off = tc.off
			var base store.Store = up
			if tc.nostore {
				base = memstore.New()
			}
			rs := &recordingStore{Store: base}
			var s store.Store = rs
			if !tc.nostore {
				s = struct {
					store.Store
					store.Uploader
				}{rs, up}
			}
			createRun(t, base, "r1", pubTrigger("doc.pdf"))
			o := &opener{content: tc.content}
			f := claim(t, base)
			out, err := activate(context.Background(), agent.NewController(s, registry(t, streamType(o))), f, "r1", 0)
			if err != nil || out.Status != store.StatusSucceeded {
				t.Fatalf("outcome = %+v, %v", out, err)
			}
			if o.opens != tc.opens || up.uploads != tc.uploads {
				t.Fatalf("opened %d times, uploaded %d; want %d, %d", o.opens, up.uploads, tc.opens, tc.uploads)
			}
			if tc.uploads > 0 && up.fences[0] != f {
				t.Fatalf("uploaded with fence %+v, want %+v", up.fences[0], f)
			}
			if len(rs.arts) != 1 || rs.arts[0].Uploaded != tc.uploaded || (tc.uploaded == (rs.arts[0].Content != nil)) {
				t.Fatalf("put_artifact = %+v, want uploaded %t", rs.arts, tc.uploaded)
			}
			st := status(t, base, "r1")
			if len(st.Artifacts) != 1 || st.Artifacts[0].Size != int64(len(tc.content)) || st.Artifacts[0].Digest != digest(tc.content) {
				t.Fatalf("artifacts = %+v", st.Artifacts)
			}
			_, content, err := base.Artifact(context.Background(), inst, st.Artifacts[0].Digest)
			if err != nil || !bytes.Equal(content, tc.content) {
				t.Fatalf("content = %d bytes, %v", len(content), err)
			}
		})
	}
}

// Env.Publish's failures: the content's (opening it, or bytes that change
// between readings) are the agent's, failing the run with state_error;
// the store's upload is a store failure, which ends the activation with
// an error and leaves the run to continue.
func TestEnvPublishFailures(t *testing.T) {
	large := bytes.Repeat([]byte("L"), agent.PublishInlineBytes+1)
	t.Run("open fails", func(t *testing.T) {
		up := newUploadingStore()
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		o := &opener{err: errors.New("no such file")}
		out, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if err != nil || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, "no such file") {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
	})
	t.Run("content changes between readings", func(t *testing.T) {
		up := newUploadingStore()
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		o := &opener{content: large, changed: true}
		out, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if err != nil || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, "changed between readings") {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
	})
	t.Run("the store's upload fails", func(t *testing.T) {
		up := newUploadingStore()
		up.err = errors.New("bucket unavailable")
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		o := &opener{content: large}
		_, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if !errors.Is(err, agent.ErrStoreFailure) || runRecord(t, up, "r1").Status != store.StatusRunnable {
			t.Fatalf("activation = %v, run %s; want a store failure, the run runnable", err, runRecord(t, up, "r1").Status)
		}
		// The next activation uploads again and publishes.
		up.err = nil
		if rerr := up.Release(context.Background(), ownershipFence(t, up)); rerr != nil {
			t.Fatal(rerr)
		}
		out, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if err != nil || out.Status != store.StatusSucceeded || len(status(t, up, "r1").Artifacts) != 1 {
			t.Fatalf("continued = %+v, %v", out, err)
		}
	})
}

// An artifact_published event carries the digest, size and media type;
// its name is Detail, withheld unless the host's redactor keeps it.
func TestPublishTelemetry(t *testing.T) {
	for _, keep := range []bool{false, true} {
		s := memstore.New()
		createRun(t, s, "r1", pubTrigger("a.txt"))
		sink := &recSink{}
		opts := []agent.Option{agent.WithTelemetry(sink)}
		if keep {
			opts = append(opts, agent.WithRedactor(func(*agent.Event) {}))
		}
		if _, err := activate(context.Background(), agent.NewController(s, registry(t, publisherType(nil)), opts...), claim(t, s), "r1", 0); err != nil {
			t.Fatal(err)
		}
		var got []agent.Event
		for _, ev := range sink.events() {
			if ev.Kind == agent.EntryArtifactPublished {
				got = append(got, ev)
			}
		}
		content := pubContent("a.txt")
		wantDetail := ""
		if keep {
			wantDetail = "a.txt"
		}
		if len(got) != 1 || got[0].Digest != digest(content) || got[0].Size != int64(len(content)) ||
			got[0].MediaType != "text/plain; charset=utf-8" || got[0].Detail != wantDetail {
			t.Fatalf("events (redactor keeps: %t) = %+v", keep, got)
		}
	}
}

// earlyFailUploader fails an upload at once, as an HTTP store does on an
// early error response, while its transport goroutine is still reading
// the content.
type earlyFailUploader struct {
	*uploadingStore
	reading chan struct{}
}

func (u *earlyFailUploader) Upload(_ context.Context, _ store.Fence, _ string, _ int64, r io.Reader) error {
	go func() {
		_, _ = io.Copy(io.Discard, r)
	}()
	<-u.reading // the goroutine is inside a read
	return errors.New("HTTP 503")
}

// interruptedReader blocks its first read until it is closed, then fails
// it, and its Close returns only after that read has returned: a source
// whose cleanup interrupts a read in flight.
type interruptedReader struct {
	reading, closed, done chan struct{}
}

func (r *interruptedReader) Read([]byte) (int, error) {
	close(r.reading)
	<-r.closed
	defer close(r.done)
	return 0, errors.New("read on closed file")
}

func (r *interruptedReader) Close() error {
	close(r.closed)
	<-r.done
	return nil
}

// A store's upload failure stays a store failure when closing the content
// interrupts the store's read still in flight: the run is left to
// continue, not failed with state_error (Codex round 1).
func TestEnvPublishUploadFailsWhileReading(t *testing.T) {
	large := bytes.Repeat([]byte("L"), agent.PublishInlineBytes+1)
	up := &earlyFailUploader{uploadingStore: newUploadingStore(), reading: make(chan struct{})}
	createRun(t, up, "r1", pubTrigger("doc.pdf"))
	o := &opener{content: large}
	open := func() (io.ReadCloser, error) {
		if o.opens++; o.opens == 1 {
			return io.NopCloser(bytes.NewReader(o.content)), nil
		}
		return &interruptedReader{reading: up.reading, closed: make(chan struct{}), done: make(chan struct{})}, o.err
	}
	typ := publisherType(func(ctx context.Context, env *agent.Env, name string) ([]agent.Publication, error) {
		p, err := env.Publish(ctx, name, "application/pdf", open)
		if err != nil {
			return nil, err
		}
		return []agent.Publication{p}, nil
	})
	var s store.Store = struct {
		store.Store
		store.Uploader
	}{up.uploadingStore, up}
	_, err := activate(context.Background(), agent.NewController(s, registry(t, typ)), claim(t, up), "r1", 0)
	if !errors.Is(err, agent.ErrStoreFailure) || runRecord(t, up, "r1").Status != store.StatusRunnable {
		t.Fatalf("activation = %v, run %s; want a store failure, the run runnable", err, runRecord(t, up, "r1").Status)
	}
}

// An upload the store refuses for the activation's fence ends the
// activation with ErrOwnershipLost, as a commit's lost claim does, from a
// code state and from a tool alike (buggrit f-57e381).
func TestEnvPublishOwnershipLost(t *testing.T) {
	large := bytes.Repeat([]byte("L"), agent.PublishInlineBytes+1)
	lost := fmt.Errorf("fence epoch 1 is stale: %w", store.ErrOwnership)
	t.Run("code state", func(t *testing.T) {
		up := newUploadingStore()
		up.err = lost
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		_, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(&opener{content: large}))), claim(t, up), "r1", 0)
		if !errors.Is(err, agent.ErrOwnershipLost) || !errors.Is(err, store.ErrOwnership) || runRecord(t, up, "r1").Status != store.StatusRunnable {
			t.Fatalf("activation = %v, run %s; want ErrOwnershipLost, the run runnable", err, runRecord(t, up, "r1").Status)
		}
	})
	t.Run("tool", func(t *testing.T) {
		up := newUploadingStore()
		up.err = lost
		createLedgerRun(t, up)
		execs := &execLog{}
		tools := ledgerTools(execs)
		tools[1].Execute = func(ctx context.Context, c *agent.Call[ledgerData]) (agent.Result[ledgerData], error) {
			o := &opener{content: large}
			p, err := c.Env.Publish(ctx, "doc.pdf", "application/pdf", o.open)
			if err != nil {
				return agent.Result[ledgerData]{}, err
			}
			return agent.Result[ledgerData]{Content: "published", Publish: []agent.Publication{p}}, nil
		}
		_, err := activateWith(context.Background(), agent.NewController(up, registry(t, ledgerType(execs, tools...))), claim(t, up), scripted(ledgerScript), 0)
		if !errors.Is(err, agent.ErrOwnershipLost) || runRecord(t, up, "r1").Status != store.StatusRunnable {
			t.Fatalf("activation = %v, run %s; want ErrOwnershipLost, the run runnable", err, runRecord(t, up, "r1").Status)
		}
	})
}

// cancellingReader serves up to limit bytes, cancelling its context at
// its first read and counting its reads.
type cancellingReader struct {
	cancel context.CancelCauseFunc
	limit  int
	reads  int
}

func (r *cancellingReader) Read(b []byte) (int, error) {
	r.reads++
	r.cancel(nil)
	if r.limit <= 0 {
		return 0, io.EOF
	}
	n := min(len(b), r.limit)
	clear(b[:n])
	r.limit -= n
	return n, nil
}

func (r *cancellingReader) Close() error { return nil }

// Env.Publish's first reading stops when the activation ends, even for
// content that ignores the context: with a store that takes no uploads it
// would otherwise read, and hold, all of it.
func TestEnvPublishStopsWhenCancelled(t *testing.T) {
	s := memstore.New()
	createRun(t, s, "r1", pubTrigger("doc.pdf"))
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	src := &cancellingReader{cancel: cancel, limit: 64 << 20}
	typ := publisherType(func(ctx context.Context, env *agent.Env, name string) ([]agent.Publication, error) {
		p, err := env.Publish(ctx, name, "application/pdf", func() (io.ReadCloser, error) { return src, nil })
		if err != nil {
			return nil, err
		}
		return []agent.Publication{p}, nil
	})
	out, err := activate(ctx, agent.NewController(s, registry(t, typ)), claim(t, s), "r1", 0)
	if err != nil || out.Status != store.StatusRunnable || out.Reason.Code != agent.ReasonShutdown {
		t.Fatalf("outcome = %+v, %v; want runnable, shutdown", out, err)
	}
	if src.reads > 1 {
		t.Fatalf("%d reads after the context ended at the first, want 1", src.reads)
	}
}

// An upload a store that takes uploads refuses as invalid (content over
// its limit, say) fails the run, since uploading it again would be refused
// again: state_error from a code state, tool_error from a tool. A refusal
// after which the store says it takes no uploads is a store failure
// instead, and the step re-runs with the content kept for the commit.
func TestEnvPublishUploadRefused(t *testing.T) {
	large := bytes.Repeat([]byte("L"), agent.PublishInlineBytes+1)
	refused := fmt.Errorf("upload of 1048577 bytes is over 1024: %w", store.ErrInvalid)
	t.Run("code state", func(t *testing.T) {
		up := newUploadingStore()
		up.err = refused
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		out, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(&opener{content: large}))), claim(t, up), "r1", 0)
		if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, "refused its upload") {
			t.Fatalf("outcome = %+v, %v; want failed, state_error", out, err)
		}
	})
	t.Run("tool", func(t *testing.T) {
		up := newUploadingStore()
		up.err = refused
		createLedgerRun(t, up)
		execs := &execLog{}
		tools := ledgerTools(execs)
		tools[1].Execute = func(ctx context.Context, c *agent.Call[ledgerData]) (agent.Result[ledgerData], error) {
			o := &opener{content: large}
			p, err := c.Env.Publish(ctx, "doc.pdf", "application/pdf", o.open)
			if err != nil {
				return agent.Result[ledgerData]{}, err
			}
			return agent.Result[ledgerData]{Content: "published", Publish: []agent.Publication{p}}, nil
		}
		out, err := activateWith(context.Background(), agent.NewController(up, registry(t, ledgerType(execs, tools...))), claim(t, up), scripted(ledgerScript), 0)
		if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonToolError {
			t.Fatalf("outcome = %+v, %v; want failed, tool_error", out, err)
		}
	})
	t.Run("the store then takes no uploads", func(t *testing.T) {
		up := newUploadingStore()
		up.err = fmt.Errorf("the server accepts no uploads: %w", store.ErrInvalid)
		up.offOnRefusal = true
		createRun(t, up, "r1", pubTrigger("doc.pdf"))
		o := &opener{content: large}
		_, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if !errors.Is(err, agent.ErrStoreFailure) || runRecord(t, up, "r1").Status != store.StatusRunnable {
			t.Fatalf("activation = %v, run %s; want a store failure, the run runnable", err, runRecord(t, up, "r1").Status)
		}
		// The step re-runs and keeps the content for the commit.
		if rerr := up.Release(context.Background(), ownershipFence(t, up)); rerr != nil {
			t.Fatal(rerr)
		}
		out, err := activate(context.Background(), agent.NewController(up, registry(t, streamType(o))), claim(t, up), "r1", 0)
		if err != nil || out.Status != store.StatusSucceeded || len(status(t, up, "r1").Artifacts) != 1 || up.uploads != 1 {
			t.Fatalf("continued = %+v, %v, %d uploads; want succeeded with one artifact, no second upload", out, err, up.uploads)
		}
	})
}
