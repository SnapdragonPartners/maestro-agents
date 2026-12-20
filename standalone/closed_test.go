package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

var closeOpts = agent.EndOptions{Owner: "control-plane"} //nolint:gochecknoglobals // a fixed value, never written

// expire closes a request with an expiry, ended.
func expire(t *testing.T, s store.Store, id string) store.Run {
	t.Helper()
	ctx := context.Background()
	req, err := agent.FindRequest(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := agent.ExpireRequest(ctx, s, req.Ref(), closeOpts)
	if err != nil || c.Pending || c.Run.Status != store.StatusCancelled {
		t.Fatalf("ExpireRequest = %+v, %v", c, err)
	}
	return c.Run
}

// closeUnended makes a request's closure without ending it: a closure
// pending, as a host that crashed between the two leaves one.
func closeUnended(t *testing.T, s store.Store, id string) store.Run {
	t.Helper()
	ctx := context.Background()
	req, err := agent.FindRequest(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	run, err := agent.NewClosureRun(req.Ref(), store.CancelOperator, time.Now(), "closure-"+req.Instance)
	if err != nil {
		t.Fatal(err)
	}
	if run, _, err = s.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	return run
}

// raceStore calls fire just before the nth call of one of its methods.
// With blind set, every later lookup by trigger fails: a host must report
// a closure it met from what it met.
type raceStore struct {
	store.Store
	fire   func()
	calls  map[string]int
	method string
	n      int
	fired  bool
	blind  bool
	// unremovable fails every RemoveTrigger once fire has run.
	unremovable bool
}

func (s *raceStore) RemoveTrigger(ctx context.Context, instance, id string) error {
	if s.fired && s.unremovable {
		return store.ErrUnusable
	}
	return s.Store.RemoveTrigger(ctx, instance, id) //nolint:wrapcheck // the fake's
}

func (s *raceStore) at(method string) {
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[method]++
	if method == s.method && s.calls[method] == s.n {
		s.fire()
		s.fired = true
	}
}

func (s *raceStore) RunByTrigger(ctx context.Context, instance, id string) (store.Run, bool, error) {
	after := s.fired
	s.at("RunByTrigger")
	if after && s.blind {
		return store.Run{}, false, store.ErrUnusable
	}
	return s.Store.RunByTrigger(ctx, instance, id) //nolint:wrapcheck // the fake's
}

func (s *raceStore) EnqueueTrigger(ctx context.Context, t store.Trigger) (store.Trigger, error) { //nolint:gocritic // hugeParam: the interface's signature
	s.at("EnqueueTrigger")
	return s.Store.EnqueueTrigger(ctx, t) //nolint:wrapcheck // the fake's
}

func (s *raceStore) ActiveRun(ctx context.Context, instance string) (store.Run, bool, error) {
	s.at("ActiveRun")
	return s.Store.ActiveRun(ctx, instance) //nolint:wrapcheck // the fake's
}

func (s *raceStore) CreateRun(ctx context.Context, r store.Run) (store.Run, bool, error) { //nolint:gocritic // hugeParam: the interface's signature
	s.at("CreateRun")
	return s.Store.CreateRun(ctx, r) //nolint:wrapcheck // the fake's
}

// askedRequest is an ADR 0017 host with one open request.
func askedRequest(t *testing.T) (*Host, *asker, string) {
	t.Helper()
	a := &asker{}
	h := openAskHost(t, a)
	if _, err := h.Submit(context.Background(), Submission{AgentType: "ask", Instance: "asked", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	return h, a, openRequests(t, h, "asked")[0].ID
}

// A closed request is ErrRequestClosed with its closure's report, never
// answered, even once its handler is gone (ADR 0034, item 14).
func TestRespondClosed(t *testing.T) {
	ctx := context.Background()
	h, a, id := askedRequest(t)
	closure := expire(t, h.h.st, id)
	for _, removed := range []bool{false, true} {
		if removed {
			delete(h.h.submitted, "answer")
		}
		rep, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)})
		if !errors.Is(err, ErrRequestClosed) || rep.Run != closure.ID || rep.Activated ||
			rep.Status != store.StatusCancelled || rep.Reason.Code != agent.ReasonExpired || rep.Detail == "" {
			t.Fatalf("Respond (handler removed %v) = %+v, %v; want the closure's report and ErrRequestClosed", removed, rep, err)
		}
	}
	if len(a.responses) != 0 {
		t.Fatalf("the handler ran: %+v", a.responses)
	}
}

// A closure made after Respond's first look, wherever it lands, is
// ErrRequestClosed: nothing runs, the closure is not activated, and no
// responder is told to retry, also when no later lookup works (ADR 0034,
// item 14).
func TestRespondClosureWins(t *testing.T) {
	for _, c := range []struct {
		method string
		n      int
		blind  bool
	}{
		{"RunByTrigger", 2, false},   // before the answered look: a type mismatch
		{"ActiveRun", 1, false},      // before the drain: ErrBusy
		{"EnqueueTrigger", 1, false}, // before the create: the closure has the ID
		{"RunByTrigger", 2, true},
		{"ActiveRun", 1, true},
		{"EnqueueTrigger", 1, true},
	} {
		t.Run(fmt.Sprintf("%s/blind=%v", c.method, c.blind), func(t *testing.T) {
			ctx := context.Background()
			h, a, id := askedRequest(t)
			var closure store.Run
			// Blind, the trigger's cleanup fails too: what CreateRun
			// returned still decides.
			rs := &raceStore{Store: h.h.st, method: c.method, n: c.n, blind: c.blind, unremovable: c.blind}
			rs.fire = func() { closure = closeUnended(t, rs.Store, id) }
			h.h.st = rs
			rep, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)})
			if closure.ID == "" {
				t.Fatalf("the closure was never made: calls %v", rs.calls)
			}
			if !errors.Is(err, ErrRequestClosed) || rep.Run != closure.ID || rep.Activated || rep.Status != store.StatusRunnable {
				t.Fatalf("Respond = %+v, %v; want the pending closure and ErrRequestClosed", rep, err)
			}
			if run, rerr := rs.Store.Run(ctx, closure.ID); rerr != nil || run.Status != store.StatusRunnable {
				t.Fatalf("closure = %+v, %v; want it untouched", run, rerr)
			}
			if len(a.responses) != 0 {
				t.Fatalf("the handler ran: %+v", a.responses)
			}
			if q, qerr := rs.Store.Triggers(ctx, "asked"); qerr != nil || len(q) != 0 && !c.blind {
				t.Fatalf("triggers left queued: %v %v", q, qerr)
			}
		})
	}
}

// Accept refuses a closed request, Request reads it as closed, and the
// open requests drop it (ADR 0034, item 14).
func TestAcceptClosed(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt", "a/Inbox/2.txt")
	ws := openWS(t, p, dir)
	pending := closeUnended(t, ws.h.st, ids[1])
	req, err := ws.Request(ctx, ids[1])
	if err != nil || req.ClosedBy != pending.ID || req.ClosedReason != "" || req.AnsweredBy != "" || req.Answerable {
		t.Fatalf("Request, closure pending = %+v, %v", req, err)
	}
	closure := expire(t, ws.h.st, ids[0])
	req, err = ws.Request(ctx, ids[0])
	if err != nil || req.ClosedBy != closure.ID || req.ClosedReason != agent.ReasonExpired || req.AnsweredBy != "" || req.Answerable {
		t.Fatalf("Request, expired = %+v, %v", req, err)
	}
	for _, removed := range []bool{false, true} {
		if removed {
			ws.h.submitted = map[string]bool{}
		}
		for _, id := range ids {
			if acc, aerr := ws.Accept(ctx, Answer{Request: id, Value: yes}); !errors.Is(aerr, ErrRequestClosed) {
				t.Fatalf("Accept %s (handler removed %v) = %+v, %v; want ErrRequestClosed", id, removed, acc, aerr)
			}
		}
	}
	defer runWS(t, ws)()
	eventually(t, "the requests indexed", func() bool {
		page, perr := ws.OpenRequests(ctx, "", 0)
		return perr == nil && page.Complete && page.Total == 0 && len(page.Requests) == 0
	})
}

// A closed request's reason is its closure's cause's, whichever it was.
func TestClosedReasonIsTheCause(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	req, err := agent.FindRequest(ctx, ws.h.st, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if c, cerr := agent.CloseRequest(ctx, ws.h.st, req.Ref(), store.CancelSuperseded, closeOpts); cerr != nil || c.Pending {
		t.Fatalf("CloseRequest = %+v, %v", c, cerr)
	}
	if st, serr := ws.Request(ctx, ids[0]); serr != nil || st.ClosedReason != agent.ReasonSuperseded {
		t.Fatalf("Request = %+v, %v; want closed_reason superseded", st, serr)
	}
}

// A closure made after Accept's first look is ErrRequestClosed, never an
// Accepted answer or ErrBusy, also when no later lookup works (ADR 0034,
// item 14).
func TestAcceptClosureWins(t *testing.T) {
	for _, c := range []struct {
		method string
		n      int
		blind  bool
	}{
		{"RunByTrigger", 2, false}, // before the look under the lock
		{"ActiveRun", 1, false},    // before the busy check: ErrBusy
		{"CreateRun", 1, false},    // before the create: the closure has the ID
		{"RunByTrigger", 2, true},
		{"ActiveRun", 1, true},
		{"CreateRun", 1, true},
	} {
		t.Run(fmt.Sprintf("%s/blind=%v", c.method, c.blind), func(t *testing.T) {
			ctx := context.Background()
			p := wsProgram(newWSAgent())
			dir, ids := askedWS(t, p, "a/Inbox/1.txt") //nolint:contextcheck // a test's fixture
			ws := openWS(t, p, dir)                    //nolint:contextcheck // a test's fixture
			var closure store.Run
			rs := &raceStore{Store: ws.h.st, method: c.method, n: c.n, blind: c.blind}
			rs.fire = func() { closure = closeUnended(t, rs.Store, ids[0]) }
			ws.h.st = rs
			acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
			if closure.ID == "" {
				t.Fatalf("the closure was never made: calls %v", rs.calls)
			}
			if !errors.Is(err, ErrRequestClosed) || acc.Run != "" {
				t.Fatalf("Accept = %+v, %v; want ErrRequestClosed", acc, err)
			}
			if run, ok, rerr := rs.Store.RunByTrigger(ctx, closure.Instance, ids[0]); rerr != nil || !ok || run.ID != closure.ID {
				t.Fatalf("the request's run = %+v, %v, %v; want the closure", run, ok, rerr)
			}
		})
	}
}

// A page reads on past requests a run has taken, up to four times its
// size, so it may come back empty with more to follow; its cursor is the
// last request checked, and what it found closed leaves the index (ADR
// 0034, item 14).
func TestOpenRequestsRefill(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, _ := askedWS(t, p)
	ws := openWS(t, p, dir)
	x := ws.h.requests
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	x.mu.Lock()
	for i := range 6 {
		run := fmt.Sprintf("a.r%d", i)
		x.open[run] = map[string]OpenRequest{run + ".1.0": {ID: run + ".1.0", Run: run, Instance: fmt.Sprintf("a.i%d", i), OpenedAt: base.Add(time.Duration(i) * time.Second)}}
	}
	x.walked = true
	x.mu.Unlock()
	// Runs have the first four's IDs, as a closure or an answer would.
	for i := range 4 {
		if _, _, err := ws.h.st.CreateRun(ctx, store.Run{
			ID: fmt.Sprintf("a.i%d.z", i), Instance: fmt.Sprintf("a.i%d", i), AgentType: "handle",
			TriggerID: fmt.Sprintf("a.r%d.1.0", i), TriggerKind: SubmittedKind,
		}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := ws.OpenRequests(ctx, "", 1)
	if err != nil || len(page.Requests) != 0 || !page.More || page.Next != "a.r3.1.0" || page.Total != 6 {
		t.Fatalf("first page = %+v, %v; want empty, more, next a.r3.1.0, total 6", page, err)
	}
	page, err = ws.OpenRequests(ctx, "", 1)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].ID != "a.r4.1.0" || !page.More || page.Next != "a.r4.1.0" || page.Total != 2 {
		t.Fatalf("again = %+v, %v; want a.r4.1.0 of 2 known", page, err)
	}
	page, err = ws.OpenRequests(ctx, "", 0)
	if err != nil || len(page.Requests) != 2 || page.More || page.Next != "a.r5.1.0" {
		t.Fatalf("unbounded = %+v, %v", page, err)
	}
	// A limit whose bound would overflow checks them all.
	for _, limit := range []int{math.MaxInt, math.MaxInt/maxChecked + 1, 1 << (strconv.IntSize - 2)} {
		page, err = ws.OpenRequests(ctx, "", limit)
		if err != nil || len(page.Requests) != 2 || page.More || page.Next != "a.r5.1.0" {
			t.Fatalf("limit %d = %+v, %v", limit, page, err)
		}
	}
}

// A closure an error carries classes only the answer to its own request:
// another request's, passed along as a context's cancellation cause, is
// neither reported nor kept as ErrRequestClosed (ADR 0034, item 14).
func TestForeignClosureIsNotThisRequests(t *testing.T) {
	h, _, id := askedRequest(t)
	req, err := agent.FindRequest(context.Background(), h.h.st, id)
	if err != nil {
		t.Fatal(err)
	}
	other := store.Run{ID: "closure-x", Instance: req.Instance, TriggerID: "elsewhere.1.0"}
	carried := fmt.Errorf("waiting for instance: %w", h.h.closedRun(&other))
	rep, ok, rerr := h.h.reportClosed(context.Background(), &req, carried)
	if ok || rep.Run != "" || errors.Is(rerr, ErrRequestClosed) || rerr == nil {
		t.Fatalf("reportClosed = %+v, %v, %v; want no closure and an unclassed error", rep, ok, rerr)
	}
	if cerr := h.h.closedInstead(context.Background(), &req, carried); errors.Is(cerr, ErrRequestClosed) {
		t.Fatalf("closedInstead = %v; want no closure", cerr)
	}
	// Another host's closure of the same request and instance, as another
	// workspace over identical files would name it, is no evidence here.
	h2, _, _ := askedRequest(t)
	twin := h2.h.closedRun(&store.Run{ID: "closure-z", Instance: req.Instance, TriggerID: req.ID})
	if _, ok, rerr = h.h.reportClosed(context.Background(), &req, twin); ok || errors.Is(rerr, ErrRequestClosed) {
		t.Fatalf("another host's closure = %v, %v; want none", ok, rerr)
	}
	if cerr := h.h.closedInstead(context.Background(), &req, twin); errors.Is(cerr, ErrRequestClosed) {
		t.Fatalf("closedInstead with another host's closure = %v; want the request still open", cerr)
	}
	own := h.h.closedRun(&store.Run{ID: "closure-y", Instance: req.Instance, TriggerID: req.ID})
	if _, ok, rerr = h.h.reportClosed(context.Background(), &req, own); !ok || !errors.Is(rerr, ErrRequestClosed) {
		t.Fatalf("its own closure = %v, %v", ok, rerr)
	}
}

// A repeated answer is decided by the first look at the request's run: no
// later read that fails can lose a confirmed answer (ADR 0032 item 19,
// ADR 0034 item 14).
func TestRepeatAnswerUsesTheFirstLook(t *testing.T) {
	ctx := context.Background()
	h, _, id := askedRequest(t)
	first, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)})
	if err != nil || first.Status != store.StatusSucceeded {
		t.Fatalf("Respond = %+v, %v", first, err)
	}
	// Every lookup by trigger after the first fails.
	h.h.st = &raceStore{Store: h.h.st, method: "RunByTrigger", n: 1, fire: func() {}, blind: true}
	again, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)})
	if err != nil || again.Run != first.Run || again.Activated || again.Status != store.StatusSucceeded {
		t.Fatalf("a repeat = %+v, %v; want the first answer's run", again, err)
	}

	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
	if err != nil || !acc.Created {
		t.Fatalf("Accept = %+v, %v", acc, err)
	}
	ws.h.st = &raceStore{Store: ws.h.st, method: "RunByTrigger", n: 1, fire: func() {}, blind: true}
	if rep, rerr := ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); rerr != nil || rep.Run != acc.Run || rep.Created {
		t.Fatalf("a repeat = %+v, %v; want the first answer's run", rep, rerr)
	}
}

// The closed class alone, a bare or wrapped sentinel passed along as a
// cancellation cause, is no evidence: the local reread decides (ADR 0034,
// item 14).
func TestClosedSentinelIsNoEvidence(t *testing.T) {
	h, _, id := askedRequest(t)
	req, err := agent.FindRequest(context.Background(), h.h.st, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, carried := range []error{ErrRequestClosed, fmt.Errorf("waiting for instance: %w", ErrRequestClosed)} {
		if _, ok, rerr := h.h.reportClosed(context.Background(), &req, carried); ok || errors.Is(rerr, ErrRequestClosed) {
			t.Fatalf("reportClosed(%v) = %v, %v; want no closure", carried, ok, rerr)
		}
		if cerr := h.h.closedInstead(context.Background(), &req, carried); errors.Is(cerr, ErrRequestClosed) {
			t.Fatalf("closedInstead(%v) = %v; want the request still open", carried, cerr)
		}
	}
}

// A closure made after the first look is the answer also when the handler
// has since gone, and a request another type's run took is refused from
// that look, whatever later reads meet (ADR 0034, item 14).
func TestFirstLookEdges(t *testing.T) {
	ctx := context.Background()
	h, a, id := askedRequest(t)
	delete(h.h.submitted, "answer")
	var closure store.Run
	rs := &raceStore{Store: h.h.st, method: "RunByTrigger", n: 2}
	rs.fire = func() { closure = closeUnended(t, rs.Store, id) }
	h.h.st = rs
	if rep, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)}); !errors.Is(err, ErrRequestClosed) || rep.Run != closure.ID {
		t.Fatalf("Respond, handler gone = %+v, %v; want the closure", rep, err)
	}
	if len(a.responses) != 0 {
		t.Fatalf("the handler ran: %+v", a.responses)
	}

	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt", "a/Inbox/2.txt")
	ws := openWS(t, p, dir)
	ws.h.submitted = map[string]bool{}
	rs = &raceStore{Store: ws.h.st, method: "RunByTrigger", n: 2}
	rs.fire = func() { closure = closeUnended(t, rs.Store, ids[0]) }
	ws.h.st = rs
	if acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); !errors.Is(err, ErrRequestClosed) {
		t.Fatalf("Accept, handler gone = %+v, %v; want ErrRequestClosed", acc, err)
	}

	// Taken, and every later lookup fails: still ErrInvalid.
	h2, _, id2 := askedRequest(t)
	req, err := agent.FindRequest(ctx, h2.h.st, id2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = h2.h.st.CreateRun(ctx, store.Run{ID: "asked.taken", Instance: req.Instance, AgentType: "ask", TriggerID: id2, TriggerKind: SubmittedKind}); err != nil {
		t.Fatal(err)
	}
	h2.h.st = &raceStore{Store: h2.h.st, method: "RunByTrigger", n: 1, fire: func() {}, blind: true}
	if rep, rerr := h2.Respond(ctx, Answer{Request: id2, Value: json.RawMessage(`{"ok":true}`)}); !errors.Is(rerr, ErrInvalid) || rep.Run != "" {
		t.Fatalf("Respond, taken = %+v, %v; want ErrInvalid", rep, rerr)
	}
}
