package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// asker is a submitted type that opens one review request, handled by
// answerer, which records each response it is submitted with.
type asker struct {
	mu        sync.Mutex
	responses []agent.Response
}

func (a *asker) types(handler string) (ask, answer *agent.Type[struct{}]) {
	ask = &agent.Type[struct{}]{
		Name: "ask", Version: "1", Triggers: []string{SubmittedKind}, Initial: "ask",
		Requests: []agent.RequestKind{{Kind: agent.RequestReview, Handler: handler}},
		States: []agent.State[struct{}]{
			{Name: "ask", Next: []string{"done"}, Code: func(_ context.Context, _ *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				t := agent.Goto("done", d)
				t.Requests = []agent.Request{{
					Kind: agent.RequestReview, Handler: handler, Title: "Approve the mapping",
					Body:           []blocks.Block{blocks.Text("Account 4410 maps to Cash.")},
					ResponseSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
				}}
				return t, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
	answer = &agent.Type[struct{}]{
		Name: "answer", Version: "1", Triggers: []string{SubmittedKind}, Initial: "read",
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(_ context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				r, err := agent.DecodeResponse(env)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				a.mu.Lock()
				a.responses = append(a.responses, r)
				a.mu.Unlock()
				return agent.Goto("done", d), nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
	return ask, answer
}

func openAskHost(t *testing.T, a *asker) *Host {
	t.Helper()
	p := probeProgram(t, newProbe())
	ask, answer := a.types("answer")
	for _, typ := range []agent.Definition{ask, answer} {
		if err := p.Registry.Register(typ); err != nil {
			t.Fatal(err)
		}
	}
	p.Submitted = []string{"ask", "answer"}
	dir := t.TempDir()
	cfg := oneShotConfig(dir)
	cfg["store"] = map[string]any{"kind": "memory"}
	cfg["principal"] = "ops"
	h, err := Open(context.Background(), p, writeConfig(t, dir, cfg), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func openRequests(t *testing.T, h *Host, instance string) []agent.RequestStatus {
	t.Helper()
	is, err := agent.InstanceStatus(context.Background(), h.Store(), instance)
	if err != nil {
		t.Fatal(err)
	}
	return is.Requests
}

// TestRespond: a response is checked against the request's schema and
// submits the handler's run, trigger ID the request's ID, payload the
// response by the configured principal with the operator's name as
// attribution; a second response finds that run and changes nothing
// (ADR 0024 item 11, ADR 0030).
func TestRespond(t *testing.T) {
	a := &asker{}
	h := openAskHost(t, a)
	ctx := context.Background()
	if rep, err := h.Submit(ctx, Submission{AgentType: "ask", Instance: "inst", Payload: json.RawMessage(`{}`)}); err != nil || rep.Status != store.StatusSucceeded {
		t.Fatalf("ask = %+v, %v", rep, err)
	}
	open := openRequests(t, h, "inst")
	if len(open) != 1 || open[0].Handler != "answer" {
		t.Fatalf("open requests = %+v", open)
	}
	id := open[0].ID
	if _, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":"yes"}`)}); !errors.Is(err, ErrInvalid) || !errors.Is(err, agent.ErrInvalidResponse) {
		t.Fatalf("invalid value: %v", err)
	}
	if _, err := h.Respond(ctx, Answer{Request: "nope.1.0", Value: json.RawMessage(`{"ok":true}`)}); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("unknown request: %v", err)
	}
	rep, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`), Operator: "Erik"})
	if err != nil || !rep.Activated || rep.Status != store.StatusSucceeded {
		t.Fatalf("respond = %+v, %v", rep, err)
	}
	run, err := h.Store().Run(ctx, rep.Run)
	if err != nil || run.TriggerID != id || run.AgentType != "answer" || run.Instance != "inst" {
		t.Fatalf("handler run = %+v, %v", run, err)
	}
	if len(a.responses) != 1 {
		t.Fatalf("responses = %+v", a.responses)
	}
	got := a.responses[0]
	if got.Request.ID != id || got.Request.Title != "Approve the mapping" || got.By != "ops" || got.Operator != "Erik" ||
		string(got.Value) != `{"ok":true}` || got.At.IsZero() {
		t.Fatalf("response = %+v", got)
	}
	if open := openRequests(t, h, "inst"); len(open) != 0 {
		t.Fatalf("open requests after the answer = %+v", open)
	}
	again, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":false}`)})
	if err != nil || again.Activated || again.Run != rep.Run || again.Status != store.StatusSucceeded {
		t.Fatalf("second response = %+v, %v; want the first one's run, not activated", again, err)
	}
	// Whatever a later answer holds, even one the schema refuses or none,
	// it reports the first one's run.
	for _, v := range []json.RawMessage{json.RawMessage(`{"ok":"yes"}`), nil} {
		late, lerr := h.Respond(ctx, Answer{Request: id, Value: v})
		if lerr != nil || late.Activated || late.Run != rep.Run {
			t.Fatalf("late response %s = %+v, %v; want the first one's run", v, late, lerr)
		}
	}
	if len(a.responses) != 1 {
		t.Fatalf("the handler ran again: %+v", a.responses)
	}
	// An answered request reports its run even while the instance has
	// unfinished work this host cannot finish: no ErrBusy, nothing drained.
	if _, _, err = h.h.st.CreateRun(ctx, store.Run{ID: "foreign", Instance: "inst", AgentType: "other", TriggerID: "t", TriggerKind: "k"}); err != nil {
		t.Fatal(err)
	}
	busy, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)})
	if err != nil || busy.Activated || busy.Run != rep.Run {
		t.Fatalf("response while busy = %+v, %v; want the first one's run", busy, err)
	}
}

// TestRespondBusy: an instance with an unfinished run the host cannot
// finish takes no response, and the request stays open.
func TestRespondBusy(t *testing.T) {
	h := openAskHost(t, &asker{})
	ctx := context.Background()
	if _, err := h.Submit(ctx, Submission{AgentType: "ask", Instance: "inst", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	id := openRequests(t, h, "inst")[0].ID
	if _, _, err := h.h.st.CreateRun(ctx, store.Run{ID: "foreign", Instance: "inst", AgentType: "other", TriggerID: "t", TriggerKind: "k"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Respond(ctx, Answer{Request: id, Value: json.RawMessage(`{"ok":true}`)}); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if req, err := agent.FindRequest(ctx, h.Store(), id); err != nil {
		t.Fatal(err)
	} else if open, err := agent.RequestOpen(ctx, h.Store(), &req); err != nil || !open {
		t.Fatalf("request open = %v, %v; want still open", open, err)
	}
	if trig, err := h.h.st.Triggers(ctx, "inst"); err != nil || len(trig) != 0 {
		t.Fatalf("triggers left queued: %v %v", trig, err)
	}
}

// TestSubmitTriggerID: a caller's trigger identity names the run, a repeat
// reports the existing run, and an identity the store cannot hold is
// refused before anything is written.
func TestSubmitTriggerID(t *testing.T) {
	n := &note{}
	h := openNoteHost(t, n)
	ctx := context.Background()
	rep, err := h.Submit(ctx, Submission{AgentType: "note", Instance: "inst", Payload: payload("one"), TriggerID: "mine-1"})
	if err != nil || !rep.Activated || rep.Status != store.StatusSucceeded {
		t.Fatalf("submit = %+v, %v", rep, err)
	}
	if run, rerr := h.Store().Run(ctx, rep.Run); rerr != nil || run.TriggerID != "mine-1" {
		t.Fatalf("run = %+v, %v", run, rerr)
	}
	again, err := h.Submit(ctx, Submission{AgentType: "note", Instance: "inst", Payload: payload("two"), TriggerID: "mine-1"})
	if err != nil || again.Activated || again.Run != rep.Run {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	if len(n.runs) != 1 {
		t.Fatalf("runs = %v", n.runs)
	}
	// The trigger's own run, left runnable (a crash), is finished and
	// reported.
	if _, _, err = h.h.st.CreateRun(ctx, store.Run{ID: "inst.left", Instance: "inst", AgentType: "note", TriggerID: "mine-2", TriggerKind: SubmittedKind, Trigger: payload("left")}); err != nil {
		t.Fatal(err)
	}
	left, err := h.Submit(ctx, Submission{AgentType: "note", Instance: "inst", Payload: payload("other"), TriggerID: "mine-2"})
	if err != nil || left.Run != "inst.left" || left.Status != store.StatusSucceeded {
		t.Fatalf("leftover = %+v, %v; want inst.left finished", left, err)
	}
	if len(n.runs) != 2 || n.runs[1] != "inst.left" {
		t.Fatalf("runs = %v", n.runs)
	}
	if _, err := h.Submit(ctx, Submission{AgentType: "note", Instance: "inst", Payload: payload("x"), TriggerID: strings.Repeat(".", 81)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long trigger ID: %v", err)
	}
	if trig, err := h.h.st.Triggers(ctx, "inst"); err != nil || len(trig) != 0 {
		t.Fatalf("triggers %v %v", trig, err)
	}
}

// TestHandlerMustBeSubmitted: a configuration whose agent types open
// requests handled by a type the program does not submit is refused.
func TestHandlerMustBeSubmitted(t *testing.T) {
	p := probeProgram(t, newProbe())
	ask, _ := (&asker{}).types("answer")
	if err := p.Registry.Register(ask); err != nil {
		t.Fatal(err)
	}
	p.Submitted = []string{"ask"}
	dir := t.TempDir()
	cfg := oneShotConfig(dir)
	cfg["store"] = map[string]any{"kind": "memory"}
	_, err := Open(context.Background(), p, writeConfig(t, dir, cfg), io.Discard)
	if err == nil || !strings.Contains(err.Error(), `handler "answer"`) {
		t.Fatalf("Open = %v, want the unsubmitted handler refused", err)
	}
}
