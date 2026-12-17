package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

const handler = "reviewer"

// askData is the asker agent's state data: how many requests each step
// opens, and the step it is on.
type askData struct {
	Steps []int `json:"steps"`
	I     int   `json:"i"`
}

func askTrigger(steps ...int) string {
	raw, _ := json.Marshal(askData{Steps: steps})
	return string(raw)
}

// review is a valid review request, its title naming i.
func review(i int) agent.Request {
	return agent.Request{
		Kind: agent.RequestReview, Handler: handler, Title: fmt.Sprintf("q%d", i),
		Prompt: "Check it.\nThen answer.", ResponseSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
		Body: []blocks.Block{blocks.Text("body")},
	}
}

// askerType opens the trigger's requests, build making each step's (n is
// the step's count); a nil build opens n review requests. It declares
// review and approval requests handled by the reviewer.
func askerType(build func(env *agent.Env, n int) ([]agent.Request, []agent.Publication, error)) *agent.Type[askData] {
	if build == nil {
		build = func(_ *agent.Env, n int) ([]agent.Request, []agent.Publication, error) { //nolint:unparam // a builder's signature
			var out []agent.Request
			for i := range n {
				out = append(out, review(i))
			}
			return out, nil, nil
		}
	}
	return &agent.Type[askData]{
		Name: "counter", Version: "1", Triggers: []string{agent.TriggerOneShot}, Initial: "ask",
		Requests: []agent.RequestKind{{Kind: agent.RequestReview, Handler: handler}, {Kind: agent.RequestApproval, Handler: handler}},
		Init: func(_ context.Context, env *agent.Env) (askData, error) {
			var d askData
			err := json.Unmarshal(env.Trigger(), &d)
			return d, err
		},
		States: []agent.State[askData]{
			{Name: "ask", Next: []string{"ask", "done"}, Code: func(_ context.Context, env *agent.Env, d askData) (agent.Transition[askData], error) {
				reqs, pubs, err := build(env, d.Steps[d.I])
				if err != nil {
					return agent.Transition[askData]{}, err
				}
				d.I++
				to := "ask"
				if d.I == len(d.Steps) {
					to = "done"
				}
				return agent.Transition[askData]{To: to, Data: d, Requests: reqs, Publish: pubs}, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func requestIDs[T any](rs []T, id func(T) string) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, id(r))
	}
	return out
}

func statusIDs(rs []agent.RequestStatus) []string {
	return requestIDs(rs, func(r agent.RequestStatus) string { return r.ID })
}

func fullIDs(rs []agent.Request) []string {
	return requestIDs(rs, func(r agent.Request) string { return r.ID })
}

// recordedRequests are the run's request_opened entries' IDs, from the
// whole record.
func recordedRequests(t testing.TB, s store.Store, run string) []string { //nolint:unparam // names the run it reads
	t.Helper()
	out := []string{}
	for _, e := range entries(t, s, run) {
		if e.Kind == agent.EntryRequestOpened {
			out = append(out, payload[agent.RequestOpened](t, e).Request.ID)
		}
	}
	return out
}

// answer makes the handler's run for a request, as a host does, and
// finishes it.
func answer(t testing.TB, s store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, store.Run{ID: "answer-" + strings.ReplaceAll(id, ".", "-"), Instance: inst, AgentType: handler, TriggerID: id, TriggerKind: "submitted"}); err != nil {
		t.Fatalf("CreateRun for %s: %v", id, err)
	}
	finishRun(t, s, "answer-"+strings.ReplaceAll(id, ".", "-"))
}

// finishRun makes a run succeeded, as its activation would.
func finishRun(t testing.TB, s store.Store, run string) {
	t.Helper()
	ctx := context.Background()
	own, err := s.Claim(ctx, inst, "finisher", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	r := runRecord(t, s, run)
	if err := s.Commit(ctx, own.Fence(), []store.Op{store.UpdateRunOp(store.RunUpdate{Run: run, ExpectVersion: r.Version, Status: store.StatusSucceeded}), store.ReleaseOp()}); err != nil {
		t.Fatal(err)
	}
}

// A code state's requests commit with its transition, each a
// request_opened entry after the transition's and its publications', with
// IDs <run>.<step>.<n>. The status lists them while open, in progress and
// once the run has ended, and drops each once its handler's run exists;
// FindRequest, RunRequests and the instance's status read them.
func TestRequestFromCodeState(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		createRun(t, s, "r1", askTrigger(2, 0, 1))
		c := agent.NewController(s, registry(t, askerType(nil)))
		if out, err := activate(ctx, c, claim(t, s), "r1", 2); err != nil || out.Status != store.StatusRunnable {
			t.Fatalf("first activation = %+v, %v", out, err)
		}
		es := entries(t, s, "r1")
		var step uint64
		for _, e := range es {
			if e.Kind == agent.EntryRequestOpened {
				step = e.Step
			}
		}
		want := []string{fmt.Sprintf("r1.%d.0", step), fmt.Sprintf("r1.%d.1", step)}
		if got := statusIDs(status(t, s, "r1").Requests); !slices.Equal(got, want) {
			t.Fatalf("in progress: requests = %v, want %v", got, want)
		}
		ks := kinds(es)
		i := slices.Index(ks, agent.EntryTransition)
		if i < 0 || !slices.Equal(ks[i:i+3], []string{agent.EntryTransition, agent.EntryRequestOpened, agent.EntryRequestOpened}) {
			t.Fatalf("entry kinds = %v", ks)
		}
		if out, err := activate(ctx, c, claim(t, s), "r1", 0); err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("second activation = %+v, %v", out, err)
		}
		all := recordedRequests(t, s, "r1")
		if len(all) != 3 || !slices.Equal(all[:2], want) {
			t.Fatalf("recorded = %v", all)
		}
		st := status(t, s, "r1")
		if got := statusIDs(st.Requests); !slices.Equal(got, all) {
			t.Fatalf("terminal: requests = %v, want %v", got, all)
		}
		if st.Requests[0] != (agent.RequestStatus{ID: want[0], Kind: agent.RequestReview, Title: "q0", Handler: handler}) {
			t.Fatalf("request status = %+v", st.Requests[0])
		}
		req, err := agent.FindRequest(ctx, s, want[1])
		if err != nil {
			t.Fatal(err)
		}
		if req.Run != "r1" || req.Instance != inst || req.BlocksVersion != blocks.Version || req.Title != "q1" || req.OpenedAt.IsZero() ||
			string(req.ResponseSchema) != `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}` || len(req.Body) != 1 {
			t.Fatalf("FindRequest = %+v", req)
		}
		answer(t, s, want[0])
		if got := statusIDs(status(t, s, "r1").Requests); !slices.Equal(got, all[1:]) {
			t.Fatalf("after an answer: requests = %v, want %v", got, all[1:])
		}
		if open, oerr := agent.RequestOpen(ctx, s, &req); oerr != nil || !open {
			t.Fatalf("RequestOpen(%s) = %v, %v", req.ID, open, oerr)
		}
		rr, err := agent.RunRequests(ctx, s, "r1")
		if err != nil || !slices.Equal(fullIDs(rr), all) {
			t.Fatalf("RunRequests = %v, %v; want all %v", fullIDs(rr), err, all)
		}
		is := instanceStatus(t, s)
		if got := statusIDs(is.Requests); !slices.Equal(got, all[1:]) || is.RequestsTruncated {
			t.Fatalf("instance requests = %v (truncated %t), want %v", got, is.RequestsTruncated, all[1:])
		}
	})
}

// A request ID names its run from the right, so run IDs with dots work,
// and an ID that is not a request's is not found.
func TestFindRequestIDs(t *testing.T) {
	s := memstore.New()
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, store.Run{ID: "a.b.c", Instance: inst, AgentType: "counter", TriggerID: "t", TriggerKind: agent.TriggerOneShot, Trigger: json.RawMessage(askTrigger(1))}); err != nil {
		t.Fatal(err)
	}
	if _, err := activate(ctx, agent.NewController(s, registry(t, askerType(nil))), claim(t, s), "a.b.c", 0); err != nil {
		t.Fatal(err)
	}
	rr, err := agent.RunRequests(ctx, s, "a.b.c")
	if err != nil || len(rr) != 1 || !strings.HasPrefix(rr[0].ID, "a.b.c.") {
		t.Fatalf("RunRequests = %+v, %v", rr, err)
	}
	if got, err := agent.FindRequest(ctx, s, rr[0].ID); err != nil || got.ID != rr[0].ID {
		t.Fatalf("FindRequest(%s) = %+v, %v", rr[0].ID, got, err)
	}
	for _, id := range []string{"", "a", "a.b", "a.b.c.1", "a.b.c.x.0", "a.b.c.01.0", "a.b.c.1.00", ".1.0", "a.b.c.1.9", "nope.1.0"} {
		if _, err := agent.FindRequest(ctx, s, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("FindRequest(%q) = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := agent.RunRequests(ctx, s, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("RunRequests of an unknown run = %v", err)
	}
}

// Every request ADR 0030 refuses fails the run with state_error, and the
// steps before it keep theirs.
func TestRequestRefusedFromCodeState(t *testing.T) {
	one := func(f func(r *agent.Request)) func(*agent.Env, int) ([]agent.Request, []agent.Publication, error) {
		return func(_ *agent.Env, n int) ([]agent.Request, []agent.Publication, error) {
			if n == 0 {
				return []agent.Request{review(0)}, nil, nil
			}
			r := review(1)
			f(&r)
			return []agent.Request{r}, nil, nil
		}
	}
	perRow := func(schema string) func(r *agent.Request) {
		return func(r *agent.Request) {
			r.Body = []blocks.Block{{Type: blocks.TypeTable, ID: "t", AnswerPerRow: true,
				Columns: []blocks.Column{{ID: "c", Label: "C"}},
				Rows:    []blocks.Row{{ID: "r1", Cells: map[string]string{"c": "1"}}, {ID: "r2"}}}}
			r.ResponseSchema = json.RawMessage(schema)
		}
	}
	cases := map[string]struct {
		build func(*agent.Env, int) ([]agent.Request, []agent.Publication, error)
		want  string
	}{
		"undeclared kind":    {build: one(func(r *agent.Request) { r.Kind = agent.RequestChoice }), want: `kind "choice"`},
		"unknown kind":       {build: one(func(r *agent.Request) { r.Kind = "poll" }), want: `kind "poll"`},
		"another handler":    {build: one(func(r *agent.Request) { r.Handler = "other" }), want: `handler "other"`},
		"empty title":        {build: one(func(r *agent.Request) { r.Title = "" }), want: "empty title"},
		"title with newline": {build: one(func(r *agent.Request) { r.Title = "a\nb" }), want: "control character"},
		"long title":         {build: one(func(r *agent.Request) { r.Title = strings.Repeat("t", agent.MaxRequestTitle+1) }), want: "title of"},
		"long prompt":        {build: one(func(r *agent.Request) { r.Prompt = strings.Repeat("p", agent.MaxRequestPrompt+1) }), want: "prompt of"},
		"prompt control":     {build: one(func(r *agent.Request) { r.Prompt = "a\x00b" }), want: "control character"},
		"invalid UTF-8":      {build: one(func(r *agent.Request) { r.Title = "\xff" }), want: "not valid UTF-8"},
		"no schema":          {build: one(func(r *agent.Request) { r.ResponseSchema = nil }), want: "no response schema"},
		"schema keyword":     {build: one(func(r *agent.Request) { r.ResponseSchema = json.RawMessage(`{"oneOf":[]}`) }), want: "response schema"},
		"invalid block":      {build: one(func(r *agent.Request) { r.Body = []blocks.Block{{Type: "image"}} }), want: "not in version 1"},
		"unpublished artifact": {build: one(func(r *agent.Request) {
			r.Body = []blocks.Block{blocks.Citation("c", &blocks.Source{Artifact: digest([]byte("other"))})}
		}), want: "has not published"},
		"per row: no property":             {build: one(perRow(`{"type":"object"}`)), want: `no property "t"`},
		"per row: not an object":           {build: one(perRow(`{"type":"object","properties":{"t":{"type":"string"}}}`)), want: "not an object schema"},
		"per row: missing row":             {build: one(perRow(`{"properties":{"t":{"properties":{"r1":{},"r3":{}}}}}`)), want: `no property for row "r2"`},
		"per row: extra property":          {build: one(perRow(`{"properties":{"t":{"properties":{"r1":{},"r2":{},"r3":{}}}}}`)), want: "3 row properties"},
		"per row: table property a string": {build: one(perRow(`{"properties":{"t":{"type":"string","properties":{"r1":{},"r2":{}}}}}`)), want: "not an object schema"},
		"per row: top level an array":      {build: one(perRow(`{"type":"array","properties":{"t":{"properties":{"r1":{},"r2":{}}}}}`)), want: "admits an object"},
		"per row: top level enum":          {build: one(perRow(`{"enum":[1],"properties":{"t":{"properties":{"r1":{},"r2":{}}}}}`)), want: "admits an object"},
		"per row: table property const":    {build: one(perRow(`{"properties":{"t":{"const":1,"properties":{"r1":{},"r2":{}}}}}`)), want: "not an object schema"},
		"per row: required not a row":      {build: one(perRow(`{"properties":{"t":{"properties":{"r1":{},"r2":{}},"required":["r1","x"]}}}`)), want: `requires "x"`},
		"schema repeated key":              {build: one(func(r *agent.Request) { r.ResponseSchema = json.RawMessage(`{"type":"string","type":"object"}`) }), want: "repeated"},
		"too many": {build: func(_ *agent.Env, n int) ([]agent.Request, []agent.Publication, error) {
			if n == 0 {
				return []agent.Request{review(0)}, nil, nil
			}
			return slices.Repeat([]agent.Request{review(1)}, agent.MaxRequests), nil, nil
		}, want: "limit of 100"},
		"too big": {build: one(func(r *agent.Request) {
			r.Body = slices.Repeat([]blocks.Block{blocks.Text(strings.Repeat("x", 8<<10))}, 200)
		}), want: "over the limit of 1048576"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createRun(t, s, "r1", askTrigger(0, 1))
			out, err := activate(context.Background(), agent.NewController(s, registry(t, askerType(tc.build))), claim(t, s), "r1", 0)
			if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, tc.want) {
				t.Fatalf("outcome = %+v, %v; want state_error naming %q", out, err, tc.want)
			}
			if got := recordedRequests(t, s, "r1"); len(got) > 1 {
				t.Fatalf("recorded = %v; the refused step opened some", got)
			}
		})
	}
}

// A step's requests may cite artifacts published in the same step or
// before, and a table answered row by row with a matching schema opens.
func TestRequestCitesPublications(t *testing.T) {
	early, _ := agent.PublishBytes("early.pdf", "application/pdf", []byte("early"))
	same, _ := agent.PublishBytes("same.diff", "text/x-diff", []byte("diff"))
	build := func(_ *agent.Env, n int) ([]agent.Request, []agent.Publication, error) {
		if n == 0 {
			return nil, []agent.Publication{early}, nil
		}
		r := review(0)
		r.Body = []blocks.Block{
			blocks.Citation("c1", &blocks.Source{Artifact: early.Digest(), Page: 1, Boxes: [][4]float64{{1, 2, 3, 4}}}),
			blocks.CodeArtifact("diff", same.Digest()),
			{Type: blocks.TypeTable, ID: "accounts", AnswerPerRow: true, Columns: []blocks.Column{{ID: "n", Label: "N"}},
				Rows: []blocks.Row{{ID: "a1", Citations: []string{"c1"}}, {ID: "a2"}}},
		}
		r.ResponseSchema = json.RawMessage(`{"type":"object","properties":{"accounts":{"type":"object","properties":{"a1":{"type":"string"},"a2":{"type":"string"}}}}}`)
		return []agent.Request{r}, []agent.Publication{same}, nil
	}
	s := memstore.New()
	createRun(t, s, "r1", askTrigger(0, 1))
	out, err := activate(context.Background(), agent.NewController(s, registry(t, askerType(build))), claim(t, s), "r1", 0)
	if err != nil || out.Status != store.StatusSucceeded {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	ks := kinds(entries(t, s, "r1"))
	i := slices.Index(ks, agent.EntryRequestOpened)
	if i < 2 || ks[i-1] != agent.EntryArtifactPublished || ks[i-2] != agent.EntryTransition {
		t.Fatalf("entry kinds = %v; want transition, artifact_published, request_opened", ks)
	}
	// The row-shaped answer a renderer builds is one the schema accepts.
	rr, err := agent.RunRequests(context.Background(), s, "r1")
	if err != nil || len(rr) != 1 {
		t.Fatal(rr, err)
	}
	if err := agent.CheckResponse(&rr[0], json.RawMessage(`{"accounts":{"a1":"cash","a2":"fees"}}`)); err != nil {
		t.Fatalf("row-shaped answer: %v", err)
	}
}

// A request's ID is checked with the store's encoded-length rule: a run
// ID short in bytes but long once encoded makes a request no store could
// answer, so it is refused at open.
func TestRequestIDTooLongEncoded(t *testing.T) {
	s := memstore.New()
	run := strings.Repeat(".", 78) + "ab" // 236 bytes encoded
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, store.Run{ID: run, Instance: inst, AgentType: "counter", TriggerID: "t", TriggerKind: agent.TriggerOneShot, Trigger: json.RawMessage(askTrigger(1))}); err != nil {
		t.Fatal(err)
	}
	out, err := activate(ctx, agent.NewController(s, registry(t, askerType(nil))), claim(t, s), run, 0)
	if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, "request ID") {
		t.Fatalf("outcome = %+v, %v; want state_error for the request ID", out, err)
	}
}

// requestTools are the ledger agent's tools with record opening a review
// request per item, as an atomic local transaction.
func requestTools(execs *execLog) []agent.Tool[ledgerData] {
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
		r := review(0)
		r.Title = "item " + args.Item
		res.Requests = []agent.Request{r}
		return res, nil
	}
	return tools
}

func requestLedger(execs *execLog, tools []agent.Tool[ledgerData]) *agent.Type[ledgerData] {
	lt := ledgerType(execs, tools...)
	lt.Requests = []agent.RequestKind{{Kind: agent.RequestReview, Handler: handler}}
	return lt
}

// An atomic local transaction's requests commit with its result, numbered
// within the turn's step across its results, and survive a crash at every
// commit: the status always lists what the whole record holds, and the
// continued run opens each item's request once, with the IDs a run without
// a crash gives them.
func TestRequestFromToolAcrossCrashes(t *testing.T) {
	var want []string
	total := func() int {
		s := &countingStore{Store: memstore.New()}
		createLedgerRun(t, s)
		execs := &execLog{}
		out, err := activateWith(context.Background(), agent.NewController(s, registry(t, requestLedger(execs, requestTools(execs)))), claim(t, s), scripted(ledgerScript), 0)
		if err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
		want = recordedRequests(t, s, "r1")
		if len(want) != 3 || !strings.HasSuffix(want[1], ".0") || !strings.HasSuffix(want[2], ".1") {
			t.Fatalf("recorded = %v; want items b and c numbered 0 and 1 in their turn's step", want)
		}
		if got := statusIDs(status(t, s, "r1").Requests); !slices.Equal(got, want) {
			t.Fatalf("requests = %v, want %v", got, want)
		}
		return s.n
	}()
	sawTail := false
	for _, landing := range []bool{false, true} {
		for at := 2; at <= total; at++ {
			t.Run(fmt.Sprintf("commit-%d-landing-%t", at, landing), func(t *testing.T) {
				s := newBackend(t, "memstore").open()
				createLedgerRun(t, s)
				execs := &execLog{}
				reg := registry(t, requestLedger(execs, requestTools(execs)))
				cs := &crashStore{Store: s, at: at, landing: landing}
				if _, err := activateWith(context.Background(), agent.NewController(cs, reg), claim(t, s), scripted(ledgerScript), 0); !errors.Is(err, agent.ErrStoreFailure) {
					t.Fatalf("crashed activation = %v", err)
				}
				if got, rec := statusIDs(status(t, s, "r1").Requests), recordedRequests(t, s, "r1"); !slices.Equal(got, rec) {
					t.Fatalf("status requests = %v, record holds %v", got, rec)
				}
				cp, _, err := s.LatestCheckpoint(context.Background(), inst)
				if err != nil {
					t.Fatal(err)
				}
				es := entries(t, s, "r1")
				if runRecord(t, s, "r1").Status.Terminal() {
					return
				}
				if countKind(es[cp.RecordSeq:], agent.EntryRequestOpened) > 0 {
					sawTail = true
				}
				if rerr := s.Release(context.Background(), ownershipFence(t, s)); rerr != nil {
					t.Fatal(rerr)
				}
				out, err := activateWith(context.Background(), agent.NewController(s, reg), claim(t, s), scripted(ledgerScript), 0)
				if err != nil || out.Status != store.StatusSucceeded {
					t.Fatalf("continued activation = %+v, %v", out, err)
				}
				if got := recordedRequests(t, s, "r1"); !slices.Equal(got, want) {
					t.Fatalf("recorded = %v, want %v", got, want)
				}
				if got := statusIDs(status(t, s, "r1").Requests); !slices.Equal(got, want) {
					t.Fatalf("requests = %v, want %v", got, want)
				}
			})
		}
	}
	if !sawTail {
		t.Fatal("no crash point left a request past the checkpoint")
	}
}

// A request from a tool that is not an atomic local transaction fails the
// run with tool_error.
func TestRequestRefusedFromTool(t *testing.T) {
	s := memstore.New()
	createLedgerRun(t, s)
	execs := &execLog{}
	tools := requestTools(execs)
	tools[1].Contract, tools[1].Effect = "", agent.EffectRead
	out, err := activateWith(context.Background(), agent.NewController(s, registry(t, requestLedger(execs, tools))), claim(t, s), scripted(ledgerScript), 0)
	if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonToolError || !strings.Contains(out.Detail, "only an atomic local transaction may") {
		t.Fatalf("outcome = %+v, %v; want tool_error", out, err)
	}
}

// A request_opened event carries the request's ID, kind and handler, and
// its title only through the redactor.
func TestRequestTelemetry(t *testing.T) {
	for _, keep := range []bool{false, true} {
		s := memstore.New()
		createRun(t, s, "r1", askTrigger(1))
		sink := &recSink{}
		opts := []agent.Option{agent.WithTelemetry(sink)}
		if keep {
			opts = append(opts, agent.WithRedactor(func(*agent.Event) {}))
		}
		if _, err := activate(context.Background(), agent.NewController(s, registry(t, askerType(nil)), opts...), claim(t, s), "r1", 0); err != nil {
			t.Fatal(err)
		}
		var got []agent.Event
		for _, ev := range sink.events() {
			if ev.Kind == agent.EntryRequestOpened {
				got = append(got, ev)
			}
		}
		wantDetail := ""
		if keep {
			wantDetail = "q0"
		}
		if len(got) != 1 || !strings.HasPrefix(got[0].Request, "r1.") || got[0].RequestKind != agent.RequestReview || got[0].Handler != handler || got[0].Detail != wantDetail {
			t.Fatalf("events (redactor keeps: %t) = %+v", keep, got)
		}
	}
}

// A response is checked against its request's schema, and a handler
// decodes the response it was submitted with.
func TestCheckAndDecodeResponse(t *testing.T) {
	req := review(0)
	req.ID = "r1.1.0"
	if err := agent.CheckResponse(&req, json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{`{}`, `{"ok":"yes"}`, `[]`, `not json`, `{"ok":false,"ok":true}`, `{"ok":true,"x":{"a":1,"a":2}}`} {
		if err := agent.CheckResponse(&req, json.RawMessage(v)); !errors.Is(err, agent.ErrInvalidResponse) {
			t.Errorf("CheckResponse(%s) = %v, want ErrInvalidResponse", v, err)
		}
	}
	bad := req
	bad.ResponseSchema = json.RawMessage(`{"oneOf":[]}`)
	if err := agent.CheckResponse(&bad, json.RawMessage(`{}`)); !errors.Is(err, agent.ErrInvalidRequest) {
		t.Errorf("CheckResponse with a bad schema = %v", err)
	}

	resp := agent.Response{Request: req, Value: json.RawMessage(`{"ok":true}`), By: "user:erik", At: time.Unix(0, 0).UTC(), Operator: "Erik"}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var got agent.Response
	handlerType := &agent.Type[struct{}]{
		Name: handler, Version: "1", Triggers: []string{"submitted"}, Initial: "read",
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(_ context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				var err error
				got, err = agent.DecodeResponse(env)
				return agent.Goto("done", d), err
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
	s := memstore.New()
	ctx := context.Background()
	if _, _, err := s.CreateRun(ctx, store.Run{ID: "h1", Instance: inst, AgentType: handler, TriggerID: req.ID, TriggerKind: "submitted", Trigger: raw}); err != nil {
		t.Fatal(err)
	}
	if out, err := activate(ctx, agent.NewController(s, registry(t, handlerType)), claim(t, s), "h1", 0); err != nil || out.Status != store.StatusSucceeded {
		t.Fatalf("handler = %+v, %v", out, err)
	}
	if got.Request.ID != req.ID || got.By != "user:erik" || got.Operator != "Erik" || string(got.Value) != `{"ok":true}` {
		t.Fatalf("decoded = %+v", got)
	}
}

// OpenRequests walks an instance's history a page at a time, carrying the
// cursor across a page with no open requests, and skips answered ones; the
// instance's status reads only its newest page and says when it is
// truncated.
func TestOpenRequestsPaging(t *testing.T) {
	s := memstore.New()
	ctx := context.Background()
	c := agent.NewController(s, registry(t, askerType(nil)))
	// r0 and r3 open a request each; r1 and r2 open none; r3's is answered.
	for i, n := range []int{1, 0, 0, 1} {
		id := fmt.Sprintf("r%d", i)
		createRun(t, s, id, askTrigger(n))
		if out, err := activate(ctx, c, claim(t, s), id, 0); err != nil || out.Status != store.StatusSucceeded {
			t.Fatalf("%s = %+v, %v", id, out, err)
		}
	}
	r3, err := agent.RunRequests(ctx, s, "r3")
	if err != nil || len(r3) != 1 {
		t.Fatal(r3, err)
	}
	answer(t, s, r3[0].ID)
	var got []string
	q := store.RunQuery{Newest: true, Limit: 1}
	pages := 0
	for {
		page, err := agent.OpenRequests(ctx, s, inst, q)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if page.More && page.Next == "" {
			t.Fatalf("page %d has more but no cursor", pages)
		}
		got = append(got, fullIDs(page.Requests)...)
		if !page.More {
			break
		}
		q.After = page.Next
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], "r0.") {
		t.Fatalf("open requests = %v, want r0's alone", got)
	}
	if pages != 5 {
		t.Fatalf("pages = %d, want 5 (four asker runs and an answer run)", pages)
	}
	if is := instanceStatus(t, s); len(is.Requests) != 1 || is.RequestsTruncated {
		t.Fatalf("instance status requests = %v, truncated %t", is.Requests, is.RequestsTruncated)
	}
}

// The instance's status reads the store's default page of runs, newest
// first, and reports truncation when older runs exist.
func TestInstanceRequestsTruncated(t *testing.T) {
	s := memstore.New()
	ctx := context.Background()
	c := agent.NewController(s, registry(t, askerType(nil)))
	createRun(t, s, "old", askTrigger(1))
	if _, err := activate(ctx, c, claim(t, s), "old", 0); err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		id := fmt.Sprintf("n%03d", i)
		createRun(t, s, id, askTrigger(0))
		finishRun(t, s, id)
	}
	is := instanceStatus(t, s)
	if !is.RequestsTruncated || len(is.Requests) != 0 {
		t.Fatalf("instance status = requests %v, truncated %t; want none read and truncated", is.Requests, is.RequestsTruncated)
	}
	page, err := agent.OpenRequests(ctx, s, inst, store.RunQuery{})
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("OpenRequests oldest first = %+v, %v; want old's request", page, err)
	}
}

// Request kinds are checked at registration, and the manifest lists them.
func TestRequestKindsInManifest(t *testing.T) {
	for name, kinds := range map[string][]agent.RequestKind{
		"unknown kind":  {{Kind: "poll", Handler: handler}},
		"repeated kind": {{Kind: agent.RequestReview, Handler: handler}, {Kind: agent.RequestReview, Handler: "other"}},
		"no handler":    {{Kind: agent.RequestInput}},
	} {
		at := askerType(nil)
		at.Requests = kinds
		if err := agent.NewRegistry().Register(at); !errors.Is(err, agent.ErrInvalidType) {
			t.Errorf("%s: Register = %v, want ErrInvalidType", name, err)
		}
	}
	reg := registry(t, askerType(nil))
	m, ok := reg.Manifest("counter")
	if !ok || !slices.Equal(m.Requests, []agent.RequestKind{{Kind: agent.RequestReview, Handler: handler}, {Kind: agent.RequestApproval, Handler: handler}}) {
		t.Fatalf("manifest requests = %+v", m.Requests)
	}
	// A type with no requests keeps its manifest's encoding.
	raw, _ := json.Marshal(registryManifest(t, counterType()))
	if strings.Contains(string(raw), "requests") {
		t.Fatalf("manifest without requests = %s", raw)
	}
}

func registryManifest(t testing.TB, d agent.Definition) agent.Manifest {
	t.Helper()
	m, ok := registry(t, d).Manifest("counter")
	if !ok {
		t.Fatal("no manifest")
	}
	return m
}

// A response wrong in every row is refused without every mistake being
// written out.
func TestCheckResponseBoundsItsMistakes(t *testing.T) {
	req := agent.Request{ID: "r.1.1", ResponseSchema: json.RawMessage(
		`{"type":"array","items":{"enum":[` + strings.Repeat(`"abcdefgh",`, 4000) + `"z"]}}`)}
	err := agent.CheckResponse(&req, json.RawMessage("["+strings.Repeat("1,", 16000)+"1]"))
	if !errors.Is(err, agent.ErrInvalidResponse) {
		t.Fatalf("CheckResponse = %v, want ErrInvalidResponse", err)
	}
	if n := len(err.Error()); n > 128<<10 {
		t.Errorf("the error is %d bytes", n)
	}
}
