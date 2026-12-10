package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

const inputContent = "the input's bytes"

// inputRef is a reference to content under source and key.
func inputRef(source, key string, content []byte) agent.Input {
	return agent.Input{Source: source, Key: key, SHA256: digest(content), Size: int64(len(content)), Name: "in.pdf", MediaType: "application/pdf"}
}

// inputTrigger is a trigger payload carrying in, beside a field of its
// own.
func inputTrigger(in agent.Input) string {
	raw, _ := json.Marshal(map[string]any{"input": in, "note": "mine"})
	return string(raw)
}

// fakeSource serves content by key; err fails the open, readErr a read
// after the first byte. It records each request.
type fakeSource struct {
	content map[string][]byte
	err     error
	readErr error
	reqs    []agent.InputOpen
	mu      sync.Mutex
}

func (f *fakeSource) Open(_ context.Context, req *agent.InputOpen) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, *req)
	if f.err != nil {
		return nil, f.err
	}
	c, ok := f.content[req.Input.Key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", agent.ErrInputNotFound, req.Input.Key)
	}
	var r io.Reader = bytes.NewReader(c)
	if f.readErr != nil {
		r = io.MultiReader(bytes.NewReader(c[:1]), errReader{f.readErr})
	}
	return io.NopCloser(r), nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// inputData is the input reader's state data: what it read.
type inputData struct {
	Read string `json:"read"`
	N    int    `json:"n"`
}

// inputReaderType waits one step, then reads the run's input in a code
// state, failing with what OpenInput or the read returned.
func inputReaderType() *agent.Type[inputData] {
	return &agent.Type[inputData]{
		Name:     "counter",
		Version:  "1",
		Triggers: []string{agent.TriggerOneShot},
		Initial:  "wait",
		States: []agent.State[inputData]{
			{Name: "wait", Next: []string{"read"}, Code: func(_ context.Context, _ *agent.Env, d inputData) (agent.Transition[inputData], error) {
				return agent.Goto("read", d), nil
			}},
			{Name: "read", Next: []string{"done"}, Code: func(ctx context.Context, env *agent.Env, d inputData) (agent.Transition[inputData], error) {
				rc, in, err := env.OpenInput(ctx)
				if err != nil {
					return agent.Transition[inputData]{}, err
				}
				defer func() { _ = rc.Close() }()
				b, err := io.ReadAll(rc)
				d.N = len(b)
				if err != nil {
					return agent.Transition[inputData]{}, err
				}
				if in.Name != "in.pdf" {
					return agent.Transition[inputData]{}, fmt.Errorf("reference %+v", in)
				}
				d.Read = string(b)
				return agent.Goto("done", d), nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func activateInputs(ctx context.Context, c *agent.Controller, f store.Fence, sources map[string]agent.InputSource, maxSteps int) (agent.Outcome, error) {
	return c.Activate(ctx, agent.ActivationInput{
		Fence: f, Scope: store.Scope{Kind: store.ScopeRun, ID: "r1"}, Namespace: ns, Principal: "alice",
		Inputs: sources, MaxSteps: maxSteps,
	})
}

func readData(t testing.TB, s store.Store) inputData {
	t.Helper()
	cp, ok, err := s.LatestCheckpoint(context.Background(), inst)
	if err != nil || !ok {
		t.Fatalf("LatestCheckpoint = %v, %v", ok, err)
	}
	var cs struct {
		Data inputData `json:"data"`
	}
	if err := json.Unmarshal(cp.State, &cs); err != nil {
		t.Fatal(err)
	}
	return cs.Data
}

func TestTriggerInput(t *testing.T) {
	good := inputRef("folder", "in.pdf", []byte(inputContent))
	raw := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
	with := func(f func(m map[string]any)) string {
		m := map[string]any{"source": good.Source, "key": good.Key, "sha256": good.SHA256, "size": good.Size}
		f(m)
		return raw(map[string]any{"input": m})
	}
	for name, payload := range map[string]string{
		"absent":     "",
		"null":       "null",
		"array":      "[1]",
		"string":     `"x"`,
		"no input":   `{"path":"/x"}`,
		"other keys": `{"inputs":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok, err := agent.TriggerInput(json.RawMessage(payload)); ok || err != nil {
				t.Fatalf("TriggerInput = %t, %v; want none", ok, err)
			}
		})
	}
	in, ok, err := agent.TriggerInput(json.RawMessage(inputTrigger(good)))
	if err != nil || !ok || in != good {
		t.Fatalf("TriggerInput = %+v, %t, %v", in, ok, err)
	}
	for name, payload := range map[string]string{
		"not an object":    `{"input":"x"}`,
		"unknown key":      with(func(m map[string]any) { m["path"] = "/x" }),
		"repeated key":     `{"input":{"source":"a","source":"b","key":"k","sha256":"` + good.SHA256 + `","size":1}}`,
		"empty source":     with(func(m map[string]any) { m["source"] = "" }),
		"source chars":     with(func(m map[string]any) { m["source"] = "Folder" }),
		"source too long":  with(func(m map[string]any) { m["source"] = strings.Repeat("a", agent.MaxInputSource+1) }),
		"empty key":        with(func(m map[string]any) { m["key"] = "" }),
		"key too long":     with(func(m map[string]any) { m["key"] = strings.Repeat("k", agent.MaxInputKey+1) }),
		"key with NUL":     with(func(m map[string]any) { m["key"] = "a\x00b" }),
		"short digest":     with(func(m map[string]any) { m["sha256"] = "abc" }),
		"uppercase digest": with(func(m map[string]any) { m["sha256"] = strings.ToUpper(good.SHA256) }),
		"negative size":    with(func(m map[string]any) { m["size"] = -1 }),
		"name with slash":  with(func(m map[string]any) { m["name"] = "a/b" }),
		"name dot-dot":     with(func(m map[string]any) { m["name"] = ".." }),
		"media type":       with(func(m map[string]any) { m["media_type"] = "pdf" }),
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := agent.TriggerInput(json.RawMessage(payload)); !errors.Is(err, agent.ErrInvalidInput) {
				t.Fatalf("TriggerInput = %v; want ErrInvalidInput", err)
			}
		})
	}
}

// A code state reads the run's input through the host's source, which
// receives the run context and the fence; the bytes are checked against the
// reference.
func TestOpenInputFromCodeState(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		createRun(t, s, "r1", inputTrigger(inputRef("folder", "in.pdf", []byte(inputContent))))
		src := &fakeSource{content: map[string][]byte{"in.pdf": []byte(inputContent)}}
		f := claim(t, s)
		out, err := activateInputs(context.Background(), agent.NewController(s, registry(t, inputReaderType())), f,
			map[string]agent.InputSource{"folder": src}, 0)
		if err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
		if d := readData(t, s); d.Read != inputContent {
			t.Fatalf("read %q", d.Read)
		}
		if len(src.reqs) != 1 {
			t.Fatalf("opened %d times", len(src.reqs))
		}
		req := src.reqs[0]
		if req.Fence != f || req.Run.Principal != "alice" || req.Run.Instance != inst || req.Run.Scope.ID != "r1" || req.Input.Key != "in.pdf" {
			t.Fatalf("request = %+v", req)
		}
	})
}

// The run's failures: a start whose input names a source the host does
// not pass, or whose input is malformed, fails config_error with the check
// named, as CheckTriggerInput reports it; a trigger with no input, a key
// the source does not find and bytes that are not the reference's (changed,
// short or long) are the run's, failing it with state_error.
func TestOpenInputRunFailures(t *testing.T) {
	ref := inputRef("folder", "in.pdf", []byte(inputContent))
	cases := map[string]struct {
		trigger  string
		content  string
		sources  bool
		readErr  error
		openErr  error
		reason   string
		detail   string
		problems int
	}{
		"missing source":  {trigger: inputTrigger(ref), reason: agent.ReasonConfigError, detail: `source "folder"`, problems: 1},
		"malformed input": {trigger: `{"input":{"source":"folder"}}`, sources: true, reason: agent.ReasonConfigError, detail: "invalid input", problems: 1},
		"no input":        {trigger: `{}`, sources: true, reason: agent.ReasonStateError, detail: "carries no input"},
		"not found":       {trigger: inputTrigger(inputRef("folder", "gone.pdf", []byte(inputContent))), sources: true, reason: agent.ReasonStateError, detail: "not found"},
		"changed":         {trigger: inputTrigger(ref), content: "the input's BYTES", sources: true, reason: agent.ReasonStateError, detail: "changed"},
		"shorter":         {trigger: inputTrigger(ref), content: "the input", sources: true, reason: agent.ReasonStateError, detail: "changed"},
		"longer, cut off": {trigger: inputTrigger(ref), content: inputContent + " and more", sources: true, reason: agent.ReasonStateError, detail: "changed"},
		// The source's own word, mid-read, is the run's too.
		"source says changed":         {trigger: inputTrigger(ref), sources: true, readErr: fmt.Errorf("rewritten: %w", agent.ErrInputChanged), reason: agent.ReasonStateError, detail: "rewritten"},
		"source says gone":            {trigger: inputTrigger(ref), sources: true, readErr: fmt.Errorf("deleted: %w", agent.ErrInputNotFound), reason: agent.ReasonStateError, detail: "deleted"},
		"source says changed at open": {trigger: inputTrigger(ref), sources: true, openErr: fmt.Errorf("replaced: %w", agent.ErrInputChanged), reason: agent.ReasonStateError, detail: "replaced"},
		"source refuses at open":      {trigger: inputTrigger(ref), sources: true, openErr: fmt.Errorf("bad key: %w", agent.ErrInvalidInput), reason: agent.ReasonStateError, detail: "bad key"},
		"source refuses mid-read":     {trigger: inputTrigger(ref), sources: true, readErr: fmt.Errorf("bad row: %w", agent.ErrInvalidInput), reason: agent.ReasonStateError, detail: "bad row"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createRun(t, s, "r1", tc.trigger)
			content := cmpOr(tc.content, inputContent)
			var sources map[string]agent.InputSource
			if tc.sources {
				sources = map[string]agent.InputSource{"folder": &fakeSource{content: map[string][]byte{"in.pdf": []byte(content)}, readErr: tc.readErr, err: tc.openErr}}
			}
			if got := agent.CheckTriggerInput(json.RawMessage(tc.trigger), sources); len(got) != tc.problems ||
				(tc.problems > 0 && (got[0].Check != agent.CheckInputSources || got[0].Reason != agent.ReasonConfigError)) {
				t.Fatalf("CheckTriggerInput = %+v", got)
			}
			out, err := activateInputs(context.Background(), agent.NewController(s, registry(t, inputReaderType())), claim(t, s), sources, 0)
			if err != nil || out.Status != store.StatusFailed || out.Reason.Code != tc.reason || !strings.Contains(out.Detail, tc.detail) {
				t.Fatalf("outcome = %+v, %v", out, err)
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Transient failures (ADR 0031, item 4): an unreachable source, an error
// the source does not classify, a failure mid-read (a store's own failed
// content check included, which is never a changed input), and a source missing at
// a later activation end the activation with a store failure wrapping the
// cause and no outcome, leaving the run runnable; once the source answers,
// the next activation completes the run. store.ErrUnusable keeps its
// identity.
func TestOpenInputTransientFailures(t *testing.T) {
	ref := inputRef("folder", "in.pdf", []byte(inputContent))
	cases := map[string]struct {
		src     *fakeSource
		absent  bool
		want    error
		notWant error
	}{
		"unreachable":   {src: &fakeSource{err: fmt.Errorf("dial: %w", agent.ErrInputUnreachable)}, want: agent.ErrInputUnreachable},
		"unclassified":  {src: &fakeSource{err: errors.New("permission denied")}},
		"mid-read":      {src: &fakeSource{readErr: errors.New("connection reset")}},
		"store's check": {src: &fakeSource{readErr: fmt.Errorf("blob content: %w", digestio.ErrMismatch)}, want: digestio.ErrMismatch, notWant: agent.ErrInputChanged},
		"unusable":      {src: &fakeSource{err: fmt.Errorf("wrapped: %w", store.ErrUnusable)}, want: store.ErrUnusable},
		"source gone":   {absent: true, want: agent.ErrInputUnreachable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createRun(t, s, "r1", inputTrigger(ref))
			c := agent.NewController(s, registry(t, inputReaderType()))
			good := &fakeSource{content: map[string][]byte{"in.pdf": []byte(inputContent)}}
			// The first activation starts the run and takes the wait step
			// with the source present, so the start's check passes.
			if out, err := activateInputs(context.Background(), c, claim(t, s), map[string]agent.InputSource{"folder": good}, 1); err != nil || out.Status != store.StatusRunnable {
				t.Fatalf("first activation = %+v, %v", out, err)
			}
			sources := map[string]agent.InputSource{"folder": tc.src}
			if tc.absent {
				sources = nil
			} else {
				tc.src.content = good.content
			}
			out, err := activateInputs(context.Background(), c, claim(t, s), sources, 0)
			if !errors.Is(err, agent.ErrStoreFailure) || out.Status != "" {
				t.Fatalf("activation = %+v, %v; want a store failure", out, err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("error %v does not wrap %v", err, tc.want)
			}
			if tc.notWant != nil && errors.Is(err, tc.notWant) {
				t.Fatalf("error %v wraps %v", err, tc.notWant)
			}
			if r := runRecord(t, s, "r1"); r.Status.Terminal() {
				t.Fatalf("run status %s; want runnable", r.Status)
			}
			if errors.Is(err, store.ErrUnusable) {
				return
			}
			out, err = activateInputs(context.Background(), c, reclaim(t, s), map[string]agent.InputSource{"folder": good}, 0)
			if err != nil || out.Status != store.StatusSucceeded {
				t.Fatalf("after recovery = %+v, %v", out, err)
			}
			if d := readData(t, s); d.Read != inputContent {
				t.Fatalf("read %q", d.Read)
			}
		})
	}
}

// reclaim claims the instance after an activation that ended without an
// outcome, which may still hold it: its lease is broken by releasing with
// the current fence.
func reclaim(t testing.TB, s store.Store) store.Fence {
	t.Helper()
	own, err := s.Ownership(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if own.Owner != "" {
		if err := s.Release(context.Background(), own.Fence()); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}
	return claim(t, s)
}

// inputToolType reads the input from a tool, which transitions to done.
func inputToolType() *agent.Type[ledgerData] {
	read := agent.Tool[ledgerData]{
		Definition: llms.ToolDefinition{Name: "finish", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Effect:     agent.EffectRead,
		Execute: func(ctx context.Context, c *agent.Call[ledgerData]) (agent.Result[ledgerData], error) {
			rc, _, err := c.Env.OpenInput(ctx)
			if err != nil {
				return agent.Result[ledgerData]{}, err
			}
			defer func() { _ = rc.Close() }()
			b, err := io.ReadAll(rc)
			if err != nil {
				return agent.Result[ledgerData]{}, err
			}
			return agent.Result[ledgerData]{Content: string(b), To: "review", Data: ledgerData{Finished: string(b) == inputContent}}, nil
		},
	}
	typ := ledgerType(nil, read)
	typ.States[1].Code = func(_ context.Context, _ *agent.Env, d ledgerData) (agent.Transition[ledgerData], error) {
		if !d.Finished {
			return agent.Goto("rejected", d), nil
		}
		return agent.Goto("done", d), nil
	}
	return typ
}

// A tool reads the input as a code state does; a transient failure there
// is a store failure too, not a tool_error.
func TestOpenInputFromTool(t *testing.T) {
	script := []llms.ChatResponse{callsResp(tc("c1", "finish", `{}`))}
	ref := inputRef("folder", "in.pdf", []byte(inputContent))
	for name, src := range map[string]*fakeSource{
		"reads":     {content: map[string][]byte{"in.pdf": []byte(inputContent)}},
		"transient": {err: agent.ErrInputUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			if _, _, err := s.CreateRun(context.Background(), store.Run{
				ID: "r1", Instance: inst, AgentType: "ledger", TriggerID: "t", TriggerKind: agent.TriggerOneShot, Trigger: json.RawMessage(inputTrigger(ref)),
			}); err != nil {
				t.Fatal(err)
			}
			out, err := agent.NewController(s, registry(t, inputToolType())).Activate(context.Background(), agent.ActivationInput{
				Fence: claim(t, s), Scope: store.Scope{Kind: store.ScopeRun, ID: "r1"}, Namespace: ns,
				Client: modelClient(scripted(script)), Inputs: map[string]agent.InputSource{"folder": src},
			})
			if src.err != nil {
				if !errors.Is(err, agent.ErrStoreFailure) || !errors.Is(err, agent.ErrInputUnreachable) {
					t.Fatalf("activation = %+v, %v; want a store failure", out, err)
				}
				return
			}
			if err != nil || out.Status != store.StatusSucceeded {
				t.Fatalf("outcome = %+v, %v", out, err)
			}
		})
	}
}

// commitArtifact links content to instance, as a host staging an input
// would, and returns its digest.
func commitArtifact(t testing.TB, s store.Store, instance string, content []byte) string {
	t.Helper()
	own, err := s.Claim(context.Background(), instance, "stager", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	d := digest(content)
	if err := s.Commit(context.Background(), own.Fence(), []store.Op{
		store.PutArtifactOp(store.Artifact{Digest: d, MediaType: "application/pdf", Content: content}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(context.Background(), own.Fence()); err != nil {
		t.Fatal(err)
	}
	return d
}

// The store source reads an artifact linked to the run's instance, and
// finds none linked only to another instance.
func TestStoreInputSource(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := unchecked(b.open())
		content := []byte(inputContent)
		mine := commitArtifact(t, s, inst, content)
		other := []byte("another instance's input")
		theirs := commitArtifact(t, s, "inst-2", other)
		for name, tc := range map[string]struct {
			ref    agent.Input
			reason string
			detail string
		}{
			"linked":         {ref: inputRef(agent.StoreSource, "sha256:"+mine, content)},
			"other instance": {ref: inputRef(agent.StoreSource, "sha256:"+theirs, other), reason: agent.ReasonStateError, detail: "not found"},
			// A key not of the source's form is a malformed reference, not
			// a missing input (ADR 0031, item 4).
			"malformed key": {ref: inputRef(agent.StoreSource, mine, content), reason: agent.ReasonStateError, detail: "invalid input"},
		} {
			t.Run(name, func(t *testing.T) {
				run := "r-" + strings.ReplaceAll(name, " ", "-")
				if _, _, err := s.CreateRun(context.Background(), store.Run{
					ID: run, Instance: inst, AgentType: "counter", TriggerID: run, TriggerKind: agent.TriggerOneShot, Trigger: json.RawMessage(inputTrigger(tc.ref)),
				}); err != nil {
					t.Fatal(err)
				}
				out, err := agent.NewController(s, registry(t, inputReaderType())).Activate(context.Background(), agent.ActivationInput{
					Fence: claim(t, s), Scope: store.Scope{Kind: store.ScopeRun, ID: run}, Namespace: ns,
					Inputs: map[string]agent.InputSource{agent.StoreSource: agent.StoreInputSource(s)},
				})
				want := store.StatusSucceeded
				if tc.reason != "" {
					want = store.StatusFailed
				}
				if err != nil || out.Status != want || (tc.reason != "" && out.Reason.Code != tc.reason) {
					t.Fatalf("outcome = %+v, %v", out, err)
				}
				if tc.reason != "" && !strings.Contains(out.Detail, tc.detail) {
					t.Fatalf("detail %q", out.Detail)
				}
			})
		}
	})
}

// A read after the reader's context ends returns the context's error and
// no more bytes, though the source would serve them.
func TestOpenInputStopsWhenTheContextEnds(t *testing.T) {
	ref := inputRef("folder", "in.pdf", []byte(inputContent))
	var got error
	var n int
	typ := inputReaderType()
	typ.States[1].Code = func(ctx context.Context, env *agent.Env, d inputData) (agent.Transition[inputData], error) {
		rctx, cancel := context.WithCancel(ctx)
		rc, _, err := env.OpenInput(rctx)
		if err != nil {
			cancel()
			return agent.Transition[inputData]{}, err
		}
		defer func() { _ = rc.Close() }()
		buf := make([]byte, 1)
		n, _ = rc.Read(buf)
		cancel()
		m, rerr := rc.Read(buf)
		n += m
		got = rerr
		return agent.Goto("done", d), nil
	}
	s := memstore.New()
	createRun(t, s, "r1", inputTrigger(ref))
	src := &fakeSource{content: map[string][]byte{"in.pdf": []byte(inputContent)}}
	out, err := activateInputs(context.Background(), agent.NewController(s, registry(t, typ)), claim(t, s), map[string]agent.InputSource{"folder": src}, 0)
	if err != nil || out.Status != store.StatusSucceeded {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	if !errors.Is(got, context.Canceled) || n != 1 {
		t.Fatalf("read after cancel: %d bytes, %v", n, got)
	}
}
