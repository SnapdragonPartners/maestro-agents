package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// closureCases are ADR 0034's closures and EndCancelled (#63), run against
// the store under test: the runtime's control-plane calls on a store that
// has no registry, every one of them through the store's own methods.
func closureCases() []testCase {
	return []testCase{
		{name: "EndCancelled", fn: testEndCancelled},
		{name: "EndCancelledRefuses", fn: testEndCancelledRefuses},
		{name: "CloseRequest", fn: testCloseRequest},
		{name: "CloseRequestRefuses", fn: testCloseRequestRefuses},
		{name: "CloseRequestAnswered", fn: testCloseRequestAnswered},
		{name: "CloseRequestBusy", fn: testCloseRequestBusy},
		{name: "CloseRequestResumes", fn: testCloseRequestResumes},
		{name: "CloseRequestPending", fn: testCloseRequestPending},
	}
}

var endOpts = agent.EndOptions{Owner: "control-plane"} //nolint:gochecknoglobals // a fixed value, never written

// askingRun makes a terminal run on inst that opened one request, ID
// <id>.1.1, as an activation records it (ADR 0030), and returns it.
func askingRun(t testing.TB, s store.Store, inst, id string) agent.RequestRef {
	t.Helper()
	run := createRun(t, s, inst, id, "trigger-"+id)
	own := claim(t, s, inst, "asker")
	ref := agent.RequestRef{Instance: inst, ID: id + ".1.1"}
	raw, err := json.Marshal(agent.RequestOpened{Request: agent.Request{
		ID: ref.ID, Run: id, Instance: inst, Kind: "approval", Title: "Approve?", Handler: "handler",
		ResponseSchema: json.RawMessage(`{"type":"boolean"}`), BlocksVersion: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	commit(t, s, own.Fence(),
		store.AppendEntryOp(store.Entry{Run: id, Seq: 1, Step: 1, Kind: agent.EntryRequestOpened, Payload: raw}),
		store.UpdateRunOp(store.RunUpdate{Run: id, ExpectVersion: run.Version, Status: store.StatusSucceeded}),
		store.ReleaseOp(),
	)
	return ref
}

func wantNoRunFor(t testing.TB, s store.Store, ref agent.RequestRef) {
	t.Helper()
	if run, ok, err := s.RunByTrigger(context.Background(), ref.Instance, ref.ID); err != nil || ok {
		t.Fatalf("RunByTrigger(%s) = %+v, %v, %v; want none", ref.ID, run, ok, err)
	}
}

func wantEnded(t testing.TB, s store.Store, id, reason string) store.Run {
	t.Helper()
	run := getRun(t, s, id)
	if run.Status != store.StatusCancelled || run.Reason.Code != reason {
		t.Fatalf("run %s = %s/%+v, want cancelled/%s", id, run.Status, run.Reason, reason)
	}
	got := []string{}
	for _, e := range entries(t, s, id, 0) {
		got = append(got, e.Kind)
	}
	if want := []string{agent.EntryActivationStarted, agent.EntryOutcome}; !slices.Equal(got, want) {
		t.Fatalf("run %s entries = %v, want %v", id, got, want)
	}
	if len(run.Consumed) == 0 {
		t.Fatalf("run %s has no consumption", id)
	}
	return run
}

func wantUnowned(t testing.TB, s store.Store, inst string) {
	t.Helper()
	own, err := s.Ownership(context.Background(), inst)
	if err != nil || own.Owner != "" {
		t.Fatalf("Ownership(%s) = %+v, %v; want no owner", inst, own, err)
	}
}

// A run with a cancel request ends without an activation, its type unknown
// to anyone (ADR 0034, item 10): activation_started and an outcome, no
// run_started, the claim released; again, nothing changes; its status
// reads with no state (item 12).
func testEndCancelled(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	createRun(t, s, instance, runID, "trigger-1")
	if _, _, err := s.RequestCancel(ctx, runID, store.CancelOperator); err != nil {
		t.Fatalf("RequestCancel: %v", err)
	}
	ended, err := agent.EndCancelled(ctx, s, runID, endOpts)
	if err != nil || ended.Pending || ended.Run.Status != store.StatusCancelled {
		t.Fatalf("EndCancelled = %+v, %v; want cancelled", ended, err)
	}
	wantEnded(t, s, runID, agent.ReasonOperator)
	wantUnowned(t, s, instance)
	again, err := agent.EndCancelled(ctx, s, runID, endOpts)
	if err != nil || again.Run.Version != ended.Run.Version {
		t.Fatalf("EndCancelled again = %+v, %v; want the run unchanged", again, err)
	}
	wantEnded(t, s, runID, agent.ReasonOperator)
	st, err := agent.Status(ctx, s, runID)
	if err != nil || st.Phase != agent.PhaseCancelled || st.Reason.Code != agent.ReasonOperator || st.State != nil || st.Budgets != nil || st.Step != 0 {
		t.Fatalf("Status = %+v, %v; want cancelled/operator with no state or budgets", st, err)
	}
	if reqs, err := agent.RunRequests(ctx, s, runID); err != nil || len(reqs) != 0 {
		t.Fatalf("RunRequests = %v, %v; want none", reqs, err)
	}
	if _, err := agent.InstanceStatus(ctx, s, instance); err != nil {
		t.Fatalf("InstanceStatus: %v", err)
	}
}

// EndCancelled refuses a run with no cancel request that is not a closure,
// and a live lease, writing nothing (ADR 0034, item 10).
func testEndCancelledRefuses(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	createRun(t, s, instance, runID, "trigger-1")
	if _, err := agent.EndCancelled(ctx, s, runID, endOpts); !errors.Is(err, agent.ErrNoCancelRequest) {
		t.Fatalf("EndCancelled without a request = %v, want ErrNoCancelRequest", err)
	}
	if _, ok, err := s.CancelRequest(ctx, runID); err != nil || ok {
		t.Fatalf("CancelRequest = %v, %v; want none recorded", ok, err)
	}
	if own, err := s.Ownership(ctx, instance); err != nil || own.Epoch != 0 {
		t.Fatalf("Ownership = %+v, %v; want never claimed", own, err)
	}
	if _, err := agent.EndCancelled(ctx, s, runID, agent.EndOptions{}); !errors.Is(err, agent.ErrNotActivatable) {
		t.Fatalf("EndCancelled with no owner = %v, want ErrNotActivatable", err)
	}
	if _, _, err := s.RequestCancel(ctx, runID, store.CancelOperator); err != nil {
		t.Fatalf("RequestCancel: %v", err)
	}
	claim(t, s, instance, "worker")
	ended, err := agent.EndCancelled(ctx, s, runID, endOpts)
	if !errors.Is(err, store.ErrNotClaimable) || ended.Pending {
		t.Fatalf("EndCancelled under a live lease = %+v, %v; want ErrNotClaimable", ended, err)
	}
	if es := entries(t, s, runID, 0); len(es) != 0 || getRun(t, s, runID).Status != store.StatusRunnable {
		t.Fatalf("a refused EndCancelled wrote %d entries", len(es))
	}
}

// Expiring an open request makes its closure and ends it with expired
// (ADR 0034, item 8); a second call finds it; the request reads closed.
func testCloseRequest(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	c, err := agent.ExpireRequest(ctx, s, ref, endOpts)
	if err != nil || !c.Closure || !c.Made || c.Pending || c.Run.Status != store.StatusCancelled || c.Run.Reason.Code != agent.ReasonExpired {
		t.Fatalf("ExpireRequest = %+v, %v; want a closure made and ended expired", c, err)
	}
	if c.Run.AgentType != agent.ClosureType || c.Run.TriggerKind != agent.ClosureType || c.Run.TriggerID != ref.ID {
		t.Fatalf("closure run = %+v", c.Run)
	}
	wantEnded(t, s, c.Run.ID, agent.ReasonExpired)
	wantUnowned(t, s, instance)
	again, err := agent.CloseRequest(ctx, s, ref, store.CancelOperator, endOpts)
	if err != nil || !again.Closure || again.Made || again.Run.ID != c.Run.ID || again.Run.Reason.Code != agent.ReasonExpired {
		t.Fatalf("CloseRequest again = %+v, %v; want the first closure, expired", again, err)
	}
	req := agent.Request{ID: ref.ID, Instance: ref.Instance, Handler: "handler"}
	state, err := agent.RequestState(ctx, s, &req)
	if err != nil || state.Disposition != agent.RequestClosed || state.Run.ID != c.Run.ID || state.Closure == nil || state.Closure.Cause != store.CancelExpired {
		t.Fatalf("RequestState = %+v, %v; want closed by %s", state, err, c.Run.ID)
	}
	st, err := agent.Status(ctx, s, "ask")
	if err != nil || len(st.Requests) != 0 {
		t.Fatalf("asking run's status = %+v, %v; want no open request", st, err)
	}
	if left, err := agent.UnfinishedClosures(ctx, s, instance); err != nil || len(left) != 0 {
		t.Fatalf("UnfinishedClosures = %v, %v; want none", left, err)
	}
}

// A bad call writes nothing and leaves the request open (ADR 0034, item 8).
func testCloseRequestRefuses(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	for _, tc := range []struct {
		ref   agent.RequestRef
		name  string
		cause store.CancelCause
	}{
		{name: "invalid cause", ref: ref, cause: "bored"},
		{name: "not a request ID", ref: agent.RequestRef{Instance: instance, ID: "ask"}, cause: store.CancelExpired},
		{name: "wrong ordinal", ref: agent.RequestRef{Instance: instance, ID: "ask.1.2"}, cause: store.CancelExpired},
		{name: "no such run", ref: agent.RequestRef{Instance: instance, ID: "nobody.1.1"}, cause: store.CancelExpired},
		{name: "another instance", ref: agent.RequestRef{Instance: "inst-2", ID: ref.ID}, cause: store.CancelExpired},
		{name: "no instance", ref: agent.RequestRef{ID: ref.ID}, cause: store.CancelExpired},
	} {
		if c, err := agent.CloseRequest(ctx, s, tc.ref, tc.cause, endOpts); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("%s: CloseRequest = %+v, %v; want ErrInvalid", tc.name, c, err)
		}
		if tc.ref.Instance != "" {
			wantNoRunFor(t, s, tc.ref)
		}
	}
	// An owner no store's Claim accepts: EndCancelled would refuse it, so
	// nothing is made first.
	for _, owner := range []string{"", "\xff", "a\x00b", strings.Repeat("o", agent.MaxOwnerBytes+1)} {
		if c, err := agent.ExpireRequest(ctx, s, ref, agent.EndOptions{Owner: owner}); !errors.Is(err, agent.ErrNotActivatable) {
			t.Fatalf("ExpireRequest with owner %q = %+v, %v; want ErrNotActivatable", owner, c, err)
		}
		wantNoRunFor(t, s, ref)
	}
	wantNoRunFor(t, s, ref)
	if runs, _, err := s.Runs(ctx, "inst-2", store.RunQuery{}); err != nil || len(runs) != 0 {
		t.Fatalf("inst-2 runs = %v, %v; want none", runs, err)
	}
}

// An answer's run that came first is returned unchanged (ADR 0034, item 8).
func testCloseRequestAnswered(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	answer, _, err := s.CreateRun(ctx, store.Run{
		ID: "answer", Instance: instance, AgentType: "handler", TriggerID: ref.ID, TriggerKind: "response", Trigger: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("CreateRun(answer): %v", err)
	}
	c, err := agent.ExpireRequest(ctx, s, ref, endOpts)
	if err != nil || c.Closure || c.Made || c.Run.ID != answer.ID || c.Run.Status != store.StatusRunnable {
		t.Fatalf("ExpireRequest after an answer = %+v, %v; want the answer's run, unchanged", c, err)
	}
	if _, ok, err := s.CancelRequest(ctx, answer.ID); err != nil || ok {
		t.Fatalf("answer's cancel request = %v, %v; want none", ok, err)
	}
	req := agent.Request{ID: ref.ID, Instance: ref.Instance, Handler: "handler"}
	if state, err := agent.RequestState(ctx, s, &req); err != nil || state.Disposition != agent.RequestAnswered {
		t.Fatalf("RequestState = %+v, %v; want answered", state, err)
	}
	req.Handler = "someone-else"
	if state, err := agent.RequestState(ctx, s, &req); err != nil || state.Disposition != agent.RequestTaken {
		t.Fatalf("RequestState with another handler = %+v, %v; want taken", state, err)
	}
}

// Another unfinished run on the instance leaves the request open, to try
// again (ADR 0034, item 8).
func testCloseRequestBusy(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	createRun(t, s, instance, "busy", "trigger-busy")
	if c, err := agent.ExpireRequest(ctx, s, ref, endOpts); !errors.Is(err, store.ErrInstanceBusy) {
		t.Fatalf("ExpireRequest on a busy instance = %+v, %v; want ErrInstanceBusy", c, err)
	}
	wantNoRunFor(t, s, ref)
	req := agent.Request{ID: ref.ID, Instance: ref.Instance, Handler: "handler"}
	if state, err := agent.RequestState(ctx, s, &req); err != nil || state.Disposition != agent.RequestPending {
		t.Fatalf("RequestState = %+v, %v; want open", state, err)
	}
}

// A closure an earlier call left after step 1 ends with its payload's
// cause, and one left after step 2 with its standing request's (ADR 0034,
// item 8).
func testCloseRequestResumes(t testing.TB, h Harness) {
	s, _ := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	left, err := agent.NewClosureRun(ref, store.CancelOperator, time.Now(), "closure-1")
	if err != nil {
		t.Fatalf("NewClosureRun: %v", err)
	}
	if _, _, serr := s.CreateRun(ctx, left); serr != nil {
		t.Fatalf("CreateRun(closure): %v", serr)
	}
	if left, serr := agent.UnfinishedClosures(ctx, s, instance); serr != nil || len(left) != 1 || left[0].ID != "closure-1" {
		t.Fatalf("UnfinishedClosures = %v, %v; want closure-1", left, serr)
	}
	c, err := agent.ExpireRequest(ctx, s, ref, endOpts)
	if err != nil || !c.Closure || c.Made || c.Run.ID != "closure-1" || c.Run.Reason.Code != agent.ReasonOperator {
		t.Fatalf("ExpireRequest = %+v, %v; want closure-1 ended with its payload's operator", c, err)
	}
	wantEnded(t, s, "closure-1", agent.ReasonOperator)

	ref2 := askingRun(t, s, "inst-2", "ask-2")
	left2, err := agent.NewClosureRun(ref2, store.CancelExpired, time.Now(), "closure-2")
	if err != nil {
		t.Fatalf("NewClosureRun: %v", err)
	}
	if _, _, serr := s.CreateRun(ctx, left2); serr != nil {
		t.Fatalf("CreateRun(closure): %v", serr)
	}
	if _, _, serr := s.RequestCancel(ctx, "closure-2", store.CancelSuperseded); serr != nil {
		t.Fatalf("RequestCancel: %v", serr)
	}
	c, err = agent.CloseRequest(ctx, s, ref2, store.CancelExpired, endOpts)
	if err != nil || c.Run.ID != "closure-2" || c.Run.Reason.Code != agent.ReasonSuperseded {
		t.Fatalf("CloseRequest = %+v, %v; want closure-2 ended with the standing superseded", c, err)
	}
	wantEnded(t, s, "closure-2", agent.ReasonSuperseded)
}

// A live lease on the instance leaves the closure made but not ended: the
// request is closed, the result Pending with no error, the cancel request
// recorded; the sweep finds it and ends it once the lease is gone (ADR
// 0034, item 8).
func testCloseRequestPending(t testing.TB, h Harness) {
	s, clk := open(t, h, nil)
	ctx := context.Background()
	ref := askingRun(t, s, instance, "ask")
	claim(t, s, instance, "worker")
	c, err := agent.ExpireRequest(ctx, s, ref, endOpts)
	if err != nil || !c.Closure || !c.Made || !c.Pending || !errors.Is(c.Progress, store.ErrNotClaimable) || c.Run.Status != store.StatusRunnable {
		t.Fatalf("ExpireRequest under a live lease = %+v, %v; want a pending closure", c, err)
	}
	if req, ok, serr := s.CancelRequest(ctx, c.Run.ID); serr != nil || !ok || req.Cause != store.CancelExpired {
		t.Fatalf("closure's cancel request = %+v, %v, %v; want expired", req, ok, serr)
	}
	if again, serr := agent.CloseRequest(ctx, s, ref, store.CancelExpired, endOpts); serr != nil || !again.Pending || again.Made || again.Run.ID != c.Run.ID {
		t.Fatalf("CloseRequest again = %+v, %v; want the same closure, still pending", again, serr)
	}
	if left, serr := agent.UnfinishedClosures(ctx, s, instance); serr != nil || len(left) != 1 || left[0].ID != c.Run.ID {
		t.Fatalf("UnfinishedClosures = %v, %v; want %s", left, serr, c.Run.ID)
	}
	clk.Advance(lease + time.Second)
	all, err := agent.UnfinishedClosuresAll(ctx, s)
	if err != nil || len(all) != 1 || all[0].ID != c.Run.ID {
		t.Fatalf("UnfinishedClosuresAll = %v, %v; want %s", all, err, c.Run.ID)
	}
	ended, err := agent.EndCancelled(ctx, s, all[0].ID, endOpts)
	if err != nil || ended.Pending || ended.Run.Reason.Code != agent.ReasonExpired {
		t.Fatalf("EndCancelled = %+v, %v; want ended expired", ended, err)
	}
	wantEnded(t, s, c.Run.ID, agent.ReasonExpired)
	if left, err := agent.UnfinishedClosuresAll(ctx, s); err != nil || len(left) != 0 {
		t.Fatalf("UnfinishedClosuresAll after = %v, %v; want none", left, err)
	}
}
