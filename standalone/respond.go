package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// ErrNoRequest is Respond's error for a request ID that names no request
// in the host's store.
var ErrNoRequest = errors.New("standalone: no such request")

// Answer is one response to a request, as Respond takes it.
type Answer struct {
	// Request is the request's ID.
	Request string
	// Operator is a name the responder typed: attribution only, never
	// authority (ADR 0024, item 11). The host authenticates a session,
	// not people, so the response's principal is the configuration's.
	Operator string
	// Value is the answer, which the request's response schema must
	// accept.
	Value json.RawMessage
}

// Respond answers a request (ADR 0024 item 11, ADR 0030): it reads the
// request, checks the answer against its response schema, and submits a
// run of its handler on the request's instance, whose trigger ID is the
// request's ID and whose payload is an agent.Response, by the configured
// principal, at the host's clock. It returns that run's report.
//
// A request is answered once: if its handler's run already exists, no
// run is made and the report is that run's (Activated false), whatever the
// answer, while the program still submits the handler; the handler is
// checked before an existing run is reported (ADR 0030, item 14), so one
// no longer submitted is ErrInvalid even then. A closure is looked for
// before either: a request closed without an answer (ADR 0034, item 14),
// its handler submitted or not, is ErrRequestClosed with its closure's
// report, whether the closure came first or won the race to the
// request's run: nothing is made or activated. When Respond's first look found the request open and the
// answer then fails (ErrBusy, a lost race to the run, an outcome the store
// could not say, or a handler no longer submitted), it reads the trigger
// again, and a closure it finds there is ErrRequestClosed too; if that
// read fails, the answer's own error stands. ErrBusy reports an
// instance with an unfinished run: the request stays open, and the
// responder tries again. ErrNoRequest reports an ID that names no
// request; ErrInvalid wraps agent.ErrInvalidResponse for an answer the
// schema refuses, or reports a request whose handler the program does not
// submit (unless the reread above finds a closure) or whose ID another
// type's run took.
func (h *Host) Respond(ctx context.Context, a Answer) (Report, error) {
	return h.h.respond(ctx, a)
}

func (h *host) respond(ctx context.Context, a Answer) (Report, error) {
	req, err := h.answerable(ctx, a.Request)
	if err != nil {
		return Report{}, err
	}
	// A closure is looked for before the handler is: a closed request
	// whose handler was since removed is closed, not unanswerable.
	st, err := h.requestRun(ctx, &req)
	if err != nil {
		return Report{}, err
	}
	if st.Disposition == agent.RequestClosed {
		return h.reportClosedRun(ctx, &st.Run)
	}
	if !h.submitted[req.Handler] {
		if st.Disposition == agent.RequestPending {
			// A closure made since the look is still the answer.
			if crep, ok, cerr := h.closedReport(context.WithoutCancel(ctx), &req); ok {
				return crep, cerr
			}
		}
		return Report{}, fmt.Errorf("%w: request %q's handler %q is not one the program submits", ErrInvalid, req.ID, req.Handler)
	}
	if st.Disposition == agent.RequestTaken {
		// What the look found decides: another type's run has the ID.
		return Report{}, fmt.Errorf("%w: trigger %q already has run %s of agent type %q", ErrInvalid, req.ID, st.Run.ID, st.Run.AgentType)
	}
	if st.Disposition == agent.RequestAnswered && st.Run.Status.Terminal() {
		// What the look found decides: the answer's run, ended. One still
		// unfinished is finished first, below, as before.
		rep := Report{Run: st.Run.ID, Status: st.Run.Status, Reason: st.Run.Reason}
		h.recordedOutcome(context.WithoutCancel(ctx), &rep)
		return rep, nil
	}
	rep, err := h.respondOpen(ctx, &req, &a)
	if err != nil {
		// A closure met on the way is reported as met; one made since the
		// look above that nothing met may still be why: ErrBusy, a lost
		// race to the run, or an outcome the store could not say.
		var crep Report
		var ok bool
		if crep, ok, err = h.reportClosed(ctx, &req, err); ok {
			return crep, err
		}
		if crep, ok, cerr := h.closedReport(context.WithoutCancel(ctx), &req); ok {
			return crep, cerr
		}
	}
	return rep, err
}

// respondOpen answers a request found open.
func (h *host) respondOpen(ctx context.Context, req *agent.Request, a *Answer) (Report, error) {
	// A request already answered reports its handler's run, whatever this
	// answer holds (submit checks again under the lock before making one).
	if rep, ok, aerr := h.answered(ctx, req); aerr != nil || ok {
		return rep, aerr
	}
	payload, err := h.response(req, a)
	if err != nil {
		return Report{}, err
	}
	return h.submit(ctx, Submission{AgentType: req.Handler, Instance: req.Instance, Payload: payload, TriggerID: req.ID})
}

// request reads a request this host may show. The app host neither shows
// nor answers one left by a run it does not serve (another
// configuration's, or a removed agent's).
func (h *host) request(ctx context.Context, id string) (agent.Request, error) {
	req, err := agent.FindRequest(ctx, h.st, id)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalid):
		return agent.Request{}, fmt.Errorf("%w: %q", ErrNoRequest, id)
	case err != nil:
		return agent.Request{}, fmt.Errorf("standalone: read request %q: %w", id, err)
	}
	if _, err = h.servedRun(ctx, req.Run); errors.Is(err, ErrNoRun) {
		return agent.Request{}, fmt.Errorf("%w: %q", ErrNoRequest, id)
	}
	return req, err
}

// answerable reads a request and checks that this host serves its run.
// Whether its handler is still submitted is the caller's to check, after
// looking for a closure (ADR 0034, item 14).
func (h *host) answerable(ctx context.Context, id string) (agent.Request, error) {
	req, err := agent.FindRequest(ctx, h.st, id)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalid):
		return agent.Request{}, fmt.Errorf("%w: %q", ErrNoRequest, id)
	case err != nil:
		return agent.Request{}, fmt.Errorf("standalone: read request %q: %w", id, err)
	}
	// The app host never answers a request left open by a run it does not
	// serve (another configuration's, or a removed agent's) (ADR 0032,
	// item 10). ADR 0017's host keeps its behavior: its handler answers.
	if h.agents != nil {
		run, rerr := h.st.Run(ctx, req.Run)
		switch {
		case rerr != nil:
			return agent.Request{}, fmt.Errorf("standalone: read request %q's run: %w", id, rerr)
		case !h.serves(run.Instance, run.AgentType):
			return agent.Request{}, fmt.Errorf("%w: request %q's run %s is not one this host serves", ErrInvalid, req.ID, run.ID)
		}
	}
	return req, nil
}

// response checks an answer against its request's schema and makes the
// handler's payload of it.
func (h *host) response(req *agent.Request, a *Answer) (json.RawMessage, error) {
	if err := agent.CheckResponse(req, a.Value); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	payload, err := json.Marshal(agent.Response{
		Request: *req, Value: a.Value, By: h.principal(), At: h.now().UTC(), Operator: a.Operator,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: encode the response: %w", ErrInvalid, err)
	}
	return payload, nil
}

// answered reports the run of a request's handler, if it exists, under the
// request instance's lock.
func (h *host) answered(ctx context.Context, req *agent.Request) (Report, bool, error) {
	if err := h.locks.lock(ctx, req.Instance); err != nil {
		return Report{}, false, fmt.Errorf("standalone: waiting for instance %s: %w", req.Instance, err)
	}
	defer h.unlock(req.Instance)
	// existingRun may drain the handler's run: the app host's admission,
	// lock then slot (ADR 0032, item 4).
	if err := h.slots.acquire(ctx); err != nil {
		return Report{}, false, fmt.Errorf("standalone: waiting for an activation slot: %w", err)
	}
	defer h.slots.release()
	return h.existingRun(ctx, &Submission{AgentType: req.Handler, Instance: req.Instance, TriggerID: req.ID})
}
