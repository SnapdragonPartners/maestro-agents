package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

var endOpts = agent.EndOptions{Owner: "control-plane"} //nolint:gochecknoglobals // a fixed value, never written

// askRun makes a terminal run on inst that opened one request, <id>.1.1,
// and returns it.
func askRun(t testing.TB, s store.Store, id string) agent.RequestRef {
	t.Helper()
	ctx := context.Background()
	run, _, err := s.CreateRun(ctx, store.Run{
		ID: id, Instance: inst, AgentType: "asker", TriggerID: "trig-" + id, TriggerKind: agent.TriggerOneShot, Trigger: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	ref := agent.RequestRef{Instance: inst, ID: id + ".1.1"}
	raw, err := json.Marshal(agent.RequestOpened{Request: agent.Request{
		ID: ref.ID, Run: id, Instance: inst, Kind: "approval", Title: "Approve?", Handler: "handler",
		ResponseSchema: json.RawMessage(`{"type":"boolean"}`), BlocksVersion: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx, claim(t, s), []store.Op{
		store.AppendEntryOp(store.Entry{Run: id, Seq: 1, Step: 1, Kind: agent.EntryRequestOpened, Payload: raw}),
		store.UpdateRunOp(store.RunUpdate{Run: id, ExpectVersion: run.Version, Status: store.StatusSucceeded}),
		store.ReleaseOp(),
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return ref
}

func createClosure(t testing.TB, s store.Store, ref agent.RequestRef, cause store.CancelCause, id string) store.Run {
	t.Helper()
	want, err := agent.NewClosureRun(ref, cause, time.Now(), id)
	if err != nil {
		t.Fatalf("NewClosureRun: %v", err)
	}
	run, _, err := s.CreateRun(context.Background(), want)
	if err != nil {
		t.Fatalf("CreateRun(closure): %v", err)
	}
	return run
}

// No worker runs a closure: its type is reserved, so no registry has it,
// and the activation is refused with nothing written (ADR 0034, item 9).
func TestWorkerRefusesClosure(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ref := askRun(t, s, "ask")
		run := createClosure(t, s, ref, store.CancelExpired, "closure-1")
		_, err := activate(context.Background(), agent.NewController(s, registry(t, counterType())), claim(t, s), run.ID, 0)
		if !errors.Is(err, agent.ErrNotActivatable) {
			t.Fatalf("Activate(closure) = %v, want ErrNotActivatable", err)
		}
		if es := entries(t, s, run.ID); len(es) != 0 {
			t.Fatalf("a refused closure has entries %v", kinds(es))
		}
	})
}

// NewClosureRun checks the cause and the reference, and IsClosure is its
// inverse; a run that names the type but fails the test is not a closure
// (ADR 0034, items 8 and 10).
func TestNewClosureRun(t *testing.T) {
	ref := agent.RequestRef{Instance: inst, ID: "ask.1.1"}
	for name, tc := range map[string]struct {
		ref   agent.RequestRef
		cause store.CancelCause
		id    string
	}{
		"invalid cause": {ref, "bored", "c"},
		"no instance":   {agent.RequestRef{ID: ref.ID}, store.CancelExpired, "c"},
		"no run ID":     {ref, store.CancelExpired, ""},
		"not a request": {agent.RequestRef{Instance: inst, ID: "ask"}, store.CancelExpired, "c"},
	} {
		if _, err := agent.NewClosureRun(tc.ref, tc.cause, time.Now(), tc.id); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: NewClosureRun = %v, want ErrInvalid", name, err)
		}
	}
	run, err := agent.NewClosureRun(ref, store.CancelExpired, time.Now(), "c")
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := agent.IsClosure(&run); !ok || c.Cause != store.CancelExpired || c.Request != ref.ID {
		t.Fatalf("IsClosure(new) = %+v, %v", c, ok)
	}
	for name, mutate := range map[string]func(r *store.Run){
		"other type":       func(r *store.Run) { r.AgentType = "handler" },
		"other kind":       func(r *store.Run) { r.TriggerKind = "response" },
		"other trigger ID": func(r *store.Run) { r.TriggerID = "ask.1.2" },
		"unknown field": func(r *store.Run) {
			r.Trigger = json.RawMessage(`{"request":"ask.1.1","cause":"expired","at":"2026-01-01T00:00:00Z","x":1}`)
		},
		"invalid cause": func(r *store.Run) {
			r.Trigger = json.RawMessage(`{"request":"ask.1.1","cause":"bored","at":"2026-01-01T00:00:00Z"}`)
		},
		"not an object": func(r *store.Run) { r.Trigger = json.RawMessage(`[]`) },
		"no payload":    func(r *store.Run) { r.Trigger = nil },
		"repeated key": func(r *store.Run) {
			r.Trigger = json.RawMessage(`{"request":"ask.1.1","request":"ask.1.1","cause":"expired","at":"2026-01-01T00:00:00Z"}`)
		},
		"payload of another": func(r *store.Run) {
			r.Trigger = json.RawMessage(`{"request":"ask.1.9","cause":"expired","at":"2026-01-01T00:00:00Z"}`)
		},
	} {
		r := run
		mutate(&r)
		if _, ok := agent.IsClosure(&r); ok {
			t.Errorf("%s: IsClosure = true", name)
		}
	}
}

// A run that names the reserved type but is not a closure (a legacy run,
// say) is taken, not closed; EndCancelled refuses it without a cancel
// request, and ends it with the cause of one recorded later, never
// inferring one from its payload (ADR 0034, items 10 and 14).
func TestMalformedClosure(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		ref := askRun(t, s, "ask")
		bad, err := agent.NewClosureRun(ref, store.CancelExpired, time.Now(), "legacy")
		if err != nil {
			t.Fatal(err)
		}
		bad.Trigger = json.RawMessage(`{"cause":"expired"}`)
		if _, _, serr := s.CreateRun(ctx, bad); serr != nil {
			t.Fatal(serr)
		}
		for _, handler := range []string{"handler", agent.ClosureType} {
			req := agent.Request{ID: ref.ID, Instance: inst, Handler: handler}
			if st, serr := agent.RequestState(ctx, s, &req); serr != nil || st.Disposition != agent.RequestTaken {
				t.Fatalf("RequestState with handler %q = %+v, %v; want taken", handler, st, serr)
			}
		}
		if _, serr := agent.EndCancelled(ctx, s, "legacy", endOpts); !errors.Is(serr, agent.ErrNoCancelRequest) {
			t.Fatalf("EndCancelled = %v, want ErrNoCancelRequest", serr)
		}
		if _, ok, _ := s.CancelRequest(ctx, "legacy"); ok {
			t.Fatal("EndCancelled recorded a cancel request for a malformed closure")
		}
		if c, serr := agent.CloseRequest(ctx, s, ref, store.CancelExpired, endOpts); serr != nil || c.Closure || c.Run.ID != "legacy" {
			t.Fatalf("CloseRequest = %+v, %v; want the legacy run, not a closure", c, serr)
		}
		if _, _, serr := s.RequestCancel(ctx, "legacy", store.CancelOperator); serr != nil {
			t.Fatal(serr)
		}
		ended, err := agent.EndCancelled(ctx, s, "legacy", endOpts)
		if err != nil || ended.Run.Status != store.StatusCancelled || ended.Run.Reason.Code != agent.ReasonOperator {
			t.Fatalf("EndCancelled = %+v, %v; want cancelled/operator", ended, err)
		}
	})
}

// EndCancelled keeps a started run's consumption: the checkpoint's, and an
// attempt the tail leaves open charged its reservation, as recovery does
// (ADR 0034, item 10).
func TestEndCancelledKeepsConsumption(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		createRun(t, s, "r1", `{"target":3}`)
		out, err := activate(ctx, agent.NewController(s, registry(t, counterType())), claim(t, s), "r1", 1)
		if err != nil || out.Status != store.StatusRunnable {
			t.Fatalf("first activation = %+v, %v", out, err)
		}
		// An attempt left open past the checkpoint, as a crash leaves it.
		n := uint64(len(entries(t, s, "r1")))
		raw, err := json.Marshal(agent.ModelAttemptEntry{
			Model: agent.ModelRef{Provider: "p", Name: "m"}, State: "count", Attempt: 1,
			Reservation: &agent.Reservation{Tokens: 700, Bound: true}, Clock: agent.Clock{Active: 5 * time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}
		f := claim(t, s)
		if serr := s.Commit(ctx, f, []store.Op{store.AppendEntryOp(store.Entry{Run: "r1", Seq: n + 1, Step: 2, Kind: agent.EntryModelAttempt, Payload: raw})}); serr != nil {
			t.Fatal(serr)
		}
		if serr := s.Release(ctx, f); serr != nil {
			t.Fatal(serr)
		}
		if _, _, serr := s.RequestCancel(ctx, "r1", store.CancelOperator); serr != nil {
			t.Fatal(serr)
		}
		ended, err := agent.EndCancelled(ctx, s, "r1", endOpts)
		if err != nil || ended.Run.Status != store.StatusCancelled {
			t.Fatalf("EndCancelled = %+v, %v", ended, err)
		}
		var used agent.Consumption
		if serr := json.Unmarshal(ended.Run.Consumed, &used); serr != nil {
			t.Fatal(serr)
		}
		if used.Tokens != 700 || used.Turns != 1 || used.ActiveTime != 5*time.Second || len(used.Models) != 1 || used.Models[0].Unknown != 1 {
			t.Fatalf("consumption = %+v; want the open attempt's 700 tokens, one turn, 5s", used)
		}
		es := entries(t, s, "r1")
		if got := kinds(es[n+1:]); !slices.Equal(got, []string{agent.EntryActivationStarted, agent.EntryOutcome}) {
			t.Fatalf("EndCancelled's entries = %v", got)
		}
		var started agent.ActivationStarted
		if serr := json.Unmarshal(es[n+1].Payload, &started); serr != nil || started.RecordSeq != n+1 || started.CheckpointSeq == 0 || started.Owner != endOpts.Owner {
			t.Fatalf("activation_started = %+v, %v", started, serr)
		}
		st, err := agent.Status(ctx, s, "r1")
		if err != nil || st.Phase != agent.PhaseCancelled || st.Budgets == nil {
			t.Fatalf("Status = %+v, %v", st, err)
		}
	})
}

// sinkFunc adapts a function to a Sink.
type sinkFunc func([]agent.Event)

func (f sinkFunc) Emit(_ context.Context, evs []agent.Event) error {
	f(evs)
	return nil
}

// EndCancelled's entries reach the caller's sink, through its redactor,
// Detail cleared without one; with no sink nothing is emitted (ADR 0034,
// item 11).
func TestEndCancelledTelemetry(t *testing.T) {
	s := newBackend(t, "memstore").open()
	ctx := context.Background()
	var mu sync.Mutex
	var got []agent.Event
	sink := sinkFunc(func(evs []agent.Event) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, evs...)
	})
	for i, redact := range []agent.Redactor{nil, func(*agent.Event) {}} {
		got = nil
		ref := askRun(t, s, []string{"ask-a", "ask-b"}[i])
		c, err := agent.ExpireRequest(ctx, s, ref, agent.EndOptions{Owner: "cp", Sink: sink, Redactor: redact})
		if err != nil || c.Pending {
			t.Fatalf("ExpireRequest = %+v, %v", c, err)
		}
		if len(got) != 2 || got[0].Kind != agent.EntryActivationStarted || got[0].Owner != "cp" || got[1].Kind != agent.EntryOutcome ||
			got[1].Status != store.StatusCancelled || got[1].Reason.Code != agent.ReasonExpired || got[1].AgentType != agent.ClosureType {
			t.Fatalf("events = %+v", got)
		}
		if want := map[bool]string{false: "", true: "ended without an activation"}[redact != nil]; got[1].Detail != want {
			t.Fatalf("outcome Detail = %q, want %q", got[1].Detail, want)
		}
	}
	got = nil
	ref := askRun(t, s, "ask-c")
	if _, err := agent.ExpireRequest(ctx, s, ref, endOpts); err != nil || len(got) != 0 {
		t.Fatalf("ExpireRequest without a sink = %v, emitted %v", err, got)
	}
}

// claimHook runs a function before its first Claim.
type claimHook struct {
	store.Store
	before func()
	once   sync.Once
}

func (c *claimHook) Claim(ctx context.Context, instance, owner string, lease time.Duration) (store.Ownership, error) {
	c.once.Do(c.before)
	return c.Store.Claim(ctx, instance, owner, lease) //nolint:wrapcheck // a pass-through
}

// A run an activation ends between EndCancelled's first read and its claim
// is returned as it is, the claim released, nothing written (ADR 0034,
// item 10).
func TestEndCancelledRunEndsMeanwhile(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		createRun(t, s, "r1", `{"target":3}`)
		if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
			t.Fatal(err)
		}
		ctrl := agent.NewController(s, registry(t, counterType()))
		hook := &claimHook{Store: s, before: func() {
			if out, err := activate(ctx, ctrl, claim(t, s), "r1", 0); err != nil || out.Status != store.StatusCancelled { //nolint:contextcheck // the test helper claims with its own context
				t.Errorf("activation = %+v, %v", out, err)
			}
		}}
		ended, err := agent.EndCancelled(ctx, hook, "r1", endOpts)
		if err != nil || ended.Run.Status != store.StatusCancelled || ended.Pending {
			t.Fatalf("EndCancelled = %+v, %v", ended, err)
		}
		if got := kinds(entries(t, s, "r1")); !slices.Equal(got, []string{"activation_started", "run_started", "outcome"}) {
			t.Fatalf("entries = %v; want the activation's alone", got)
		}
		wantReleased(t, s)
	})
}

// A commit whose result is unknown is followed by a read: a run it ended is
// returned; one it did not is the error (Pending once the call recorded the
// request), the claim released, and the next call ends it (ADR 0034, item
// 10).
func TestEndCancelledUnknownCommit(t *testing.T) {
	for _, landing := range []bool{true, false} {
		forEachBackend(t, func(t *testing.T, b backend) {
			s := b.open()
			defer s.Close()
			ctx := context.Background()
			createRun(t, s, "r1", `{"target":3}`)
			if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
				t.Fatal(err)
			}
			cs := &crashStore{Store: s, at: 1, landing: landing}
			ended, err := agent.EndCancelled(ctx, cs, "r1", endOpts)
			switch {
			case landing && (err != nil || ended.Run.Status != store.StatusCancelled):
				t.Fatalf("landed: EndCancelled = %+v, %v; want the ended run", ended, err)
			case !landing && (!errors.Is(err, agent.ErrStoreFailure) || ended.Pending):
				t.Fatalf("lost: EndCancelled = %+v, %v; want ErrStoreFailure", ended, err)
			}
			wantReleased(t, s)
			if ended, err = agent.EndCancelled(ctx, s, "r1", endOpts); err != nil || ended.Run.Status != store.StatusCancelled {
				t.Fatalf("EndCancelled again = %+v, %v", ended, err)
			}
			if got := kinds(entries(t, s, "r1")); !slices.Equal(got, []string{"activation_started", "outcome"}) {
				t.Fatalf("entries = %v", got)
			}

			// A closure whose cancel request this call recorded: Pending.
			ref := askRun(t, s, "ask")
			createClosure(t, s, ref, store.CancelExpired, "closure-1")
			cs = &crashStore{Store: s, at: 1, landing: landing}
			ended, err = agent.EndCancelled(ctx, cs, "closure-1", endOpts)
			switch {
			case landing && (err != nil || ended.Pending || ended.Run.Status != store.StatusCancelled):
				t.Fatalf("landed closure: EndCancelled = %+v, %v", ended, err)
			case !landing && (err != nil || !ended.Pending || !errors.Is(ended.Progress, agent.ErrStoreFailure)):
				t.Fatalf("lost closure: EndCancelled = %+v, %v; want Pending", ended, err)
			}
		})
	}
}

// answerHook creates the answer's run right after the first RunByTrigger
// returns, as an answer landing between CloseRequest's first look and its
// status check would.
type answerHook struct {
	store.Store
	t    testing.TB
	ref  agent.RequestRef
	once sync.Once
}

func (a *answerHook) RunByTrigger(ctx context.Context, instance, trigger string) (store.Run, bool, error) {
	run, ok, err := a.Store.RunByTrigger(ctx, instance, trigger)
	a.once.Do(func() {
		if _, _, serr := a.Store.CreateRun(ctx, store.Run{
			ID: "answer", Instance: a.ref.Instance, AgentType: "handler", TriggerID: a.ref.ID, TriggerKind: "response", Trigger: json.RawMessage(`{}`),
		}); serr != nil {
			a.t.Errorf("CreateRun(answer): %v", serr)
		}
	})
	return run, ok, err //nolint:wrapcheck // a pass-through
}

// An answer that lands after CloseRequest's first look wins: the status no
// longer lists the request, the trigger is read again, and the answer's run
// is returned with nothing written (ADR 0034, item 8).
func TestCloseRequestAnswerWinsRace(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ref := askRun(t, s, "ask")
		c, err := agent.ExpireRequest(context.Background(), &answerHook{Store: s, t: t, ref: ref}, ref, endOpts)
		if err != nil || c.Closure || c.Made || c.Run.ID != "answer" {
			t.Fatalf("ExpireRequest = %+v, %v; want the answer's run", c, err)
		}
	})
}

// statusStore is a store that computes status itself and counts what it
// is asked.
type statusStore struct {
	store.Store
	statuses int
	entries  int
}

func (s *statusStore) Status(ctx context.Context, run string) (agent.RunStatus, error) {
	s.statuses++
	return agent.Status(ctx, s.Store, run)
}

func (s *statusStore) Entries(ctx context.Context, run string, after uint64) ([]store.Entry, error) {
	s.entries++
	return s.Store.Entries(ctx, run, after) //nolint:wrapcheck // a pass-through
}

// CloseRequest checks the request through the store's own Status when it
// has one (agent.StatusReader, as storehttp.Client is), never reading the
// asking run's record itself (ADR 0034, item 8).
func TestCloseRequestUsesStatusReader(t *testing.T) {
	s := &statusStore{Store: newBackend(t, "memstore").open()}
	ref := askRun(t, s, "ask")
	c, err := agent.ExpireRequest(context.Background(), s, ref, endOpts)
	if err != nil || !c.Made {
		t.Fatalf("ExpireRequest = %+v, %v", c, err)
	}
	if s.statuses != 1 {
		t.Fatalf("Status calls = %d, want 1", s.statuses)
	}
	// EndCancelled reads the closure's own (empty) tail; nothing reads the
	// asking run's.
	if s.entries != 1 {
		t.Fatalf("Entries calls = %d, want only the closure's tail", s.entries)
	}
}

// A record that ends without run_started reads everywhere (ADR 0034, item
// 12): its requests, its artifacts' references and its instance's status.
func TestRecordWithoutRunStarted(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		ref := askRun(t, s, "ask")
		c, err := agent.ExpireRequest(ctx, s, ref, endOpts)
		if err != nil || c.Pending {
			t.Fatalf("ExpireRequest = %+v, %v", c, err)
		}
		if reqs, serr := agent.RunRequests(ctx, s, c.Run.ID); serr != nil || len(reqs) != 0 {
			t.Fatalf("RunRequests = %v, %v", reqs, serr)
		}
		if serr := agent.ScanRequests(ctx, s, c.Run.ID, func(*agent.Request) error { return errors.New("a request") }); serr != nil {
			t.Fatalf("ScanRequests = %v", serr)
		}
		if _, serr := agent.ArtifactReferences(ctx, s, inst); serr != nil {
			t.Fatalf("ArtifactReferences = %v", serr)
		}
		rep, err := agent.InstanceStatus(ctx, s, inst)
		if err != nil || len(rep.Requests) != 0 {
			t.Fatalf("InstanceStatus = %+v, %v; want no open request", rep, err)
		}
		st, err := agent.Status(ctx, s, c.Run.ID)
		if err != nil || st.Phase != agent.PhaseCancelled || st.Reason.Code != agent.ReasonExpired || st.State != nil || st.Step != 0 {
			t.Fatalf("Status = %+v, %v", st, err)
		}
		page, err := agent.OpenRequests(ctx, s, inst, store.RunQuery{})
		if err != nil || len(page.Requests) != 0 {
			t.Fatalf("OpenRequests = %+v, %v", page, err)
		}
	})
}

// failingRun fails every Run read after the first n.
type failingRun struct {
	store.Store
	n int
}

func (f *failingRun) Run(ctx context.Context, id string) (store.Run, error) {
	if f.n == 0 {
		return store.Run{}, errors.New("read failed")
	}
	f.n--
	return f.Store.Run(ctx, id) //nolint:wrapcheck // a pass-through
}

// waitingRun reports every run as waiting.
type waitingRun struct{ store.Store }

func (w waitingRun) Run(ctx context.Context, id string) (store.Run, error) {
	run, err := w.Store.Run(ctx, id)
	run.Status = store.StatusWaiting
	return run, err //nolint:wrapcheck // a pass-through
}

// A waiting run is refused with ErrNoCancelRequest, even with a standing
// request, and nothing is written (ADR 0034, item 10).
func TestEndCancelledRefusesWaiting(t *testing.T) {
	s := newBackend(t, "memstore").open()
	ctx := context.Background()
	createRun(t, s, "r1", `{"target":3}`)
	if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
		t.Fatal(err)
	}
	before := runRecord(t, s, "r1")
	if _, err := agent.EndCancelled(ctx, waitingRun{s}, "r1", endOpts); !errors.Is(err, agent.ErrNoCancelRequest) {
		t.Fatalf("EndCancelled = %v, want ErrNoCancelRequest", err)
	}
	if after := runRecord(t, s, "r1"); after.Version != before.Version || after.Status != before.Status {
		t.Fatalf("run changed: %+v, was %+v", after, before)
	}
}

// waitsAfterClaim reports every run as waiting once an instance is claimed.
type waitsAfterClaim struct {
	store.Store
	claimed bool
}

func (w *waitsAfterClaim) Claim(ctx context.Context, instance, owner string, lease time.Duration) (store.Ownership, error) {
	w.claimed = true
	return w.Store.Claim(ctx, instance, owner, lease) //nolint:wrapcheck // a pass-through
}

func (w *waitsAfterClaim) Run(ctx context.Context, id string) (store.Run, error) {
	run, err := w.Store.Run(ctx, id)
	if w.claimed {
		run.Status = store.StatusWaiting
	}
	return run, err //nolint:wrapcheck // a pass-through
}

// A run found waiting under the claim is refused as at the first read,
// with ErrNoCancelRequest, the claim released and nothing written (ADR
// 0034, item 10).
func TestEndCancelledWaitsMeanwhile(t *testing.T) {
	s := newBackend(t, "memstore").open()
	ctx := context.Background()
	createRun(t, s, "r1", `{"target":3}`)
	if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
		t.Fatal(err)
	}
	before := runRecord(t, s, "r1")
	if _, err := agent.EndCancelled(ctx, &waitsAfterClaim{Store: s}, "r1", endOpts); !errors.Is(err, agent.ErrNoCancelRequest) {
		t.Fatalf("EndCancelled = %v, want ErrNoCancelRequest", err)
	}
	if after := runRecord(t, s, "r1"); after.Version != before.Version || after.Status != before.Status {
		t.Fatalf("run changed: %+v, was %+v", after, before)
	}
	// The claim was released: another owner claims at once.
	if err := s.Release(ctx, claim(t, s)); err != nil {
		t.Fatal(err)
	}
}

// A run whose final commit landed but cannot be read back is returned as
// the commit left it: outcome, consumption and version (ADR 0034, item
// 10).
func TestEndCancelledRereadFails(t *testing.T) {
	s := newBackend(t, "memstore").open()
	ctx := context.Background()
	createRun(t, s, "r1", `{"target":3}`)
	if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
		t.Fatal(err)
	}
	// Two reads succeed: the first look and the one under the claim.
	ended, err := agent.EndCancelled(ctx, &failingRun{Store: s, n: 2}, "r1", endOpts)
	if err != nil {
		t.Fatalf("EndCancelled = %v", err)
	}
	stored := runRecord(t, s, "r1")
	if !ended.Run.UpdatedAt.IsZero() {
		t.Fatalf("returned UpdatedAt %v, want zero: the update's time is not known", ended.Run.UpdatedAt)
	}
	if ended.Run.Status != stored.Status || ended.Run.Reason != stored.Reason || ended.Run.Version != stored.Version ||
		string(ended.Run.Consumed) != string(stored.Consumed) {
		t.Fatalf("returned %+v, stored %+v", ended.Run, stored)
	}
}

// EndCancelled refuses an owner no store's Claim accepts before it records
// a closure's cancel request (ADR 0034, item 8).
func TestEndCancelledRefusesOwner(t *testing.T) {
	s := newBackend(t, "memstore").open()
	ctx := context.Background()
	ref := askRun(t, s, "ask")
	run := createClosure(t, s, ref, store.CancelExpired, "closure-1")
	for _, owner := range []string{"", "\xff", "a\x00b", strings.Repeat("o", agent.MaxOwnerBytes+1)} {
		if _, err := agent.EndCancelled(ctx, s, run.ID, agent.EndOptions{Owner: owner}); !errors.Is(err, agent.ErrNotActivatable) {
			t.Fatalf("EndCancelled with owner %q = %v, want ErrNotActivatable", owner, err)
		}
	}
	if _, ok, err := s.CancelRequest(ctx, run.ID); err != nil || ok {
		t.Fatalf("cancel request = %v, %v; want none recorded", ok, err)
	}
}

// A run whose earlier activation crashed after activation_started, before
// its start landed, and that EndCancelled then ends, never started: its
// status has no step (ADR 0034, item 12).
func TestEndCancelledAfterCrashedStart(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b backend) {
		s := b.open()
		defer s.Close()
		ctx := context.Background()
		createRun(t, s, "r1", `{"target":3}`)
		raw, merr := json.Marshal(agent.ActivationStarted{Owner: "worker", Epoch: 1})
		if merr != nil {
			t.Fatal(merr)
		}
		f := claim(t, s)
		if err := s.Commit(ctx, f, []store.Op{store.AppendEntryOp(store.Entry{Run: "r1", Seq: 1, Step: 1, Kind: agent.EntryActivationStarted, Payload: raw})}); err != nil {
			t.Fatal(err)
		}
		if err := s.Release(ctx, f); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.RequestCancel(ctx, "r1", store.CancelOperator); err != nil {
			t.Fatal(err)
		}
		if _, err := agent.EndCancelled(ctx, s, "r1", endOpts); err != nil {
			t.Fatal(err)
		}
		if got := kinds(entries(t, s, "r1")); !slices.Equal(got, []string{"activation_started", "activation_started", "outcome"}) {
			t.Fatalf("entries = %v", got)
		}
		st, err := agent.Status(ctx, s, "r1")
		if err != nil || st.Phase != agent.PhaseCancelled || st.Step != 0 {
			t.Fatalf("Status = %+v, %v; want cancelled with no step", st, err)
		}
	})
}
