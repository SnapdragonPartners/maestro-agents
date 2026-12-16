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
// answer. ErrBusy reports an instance with an unfinished run: the request
// stays open, and the responder tries again. ErrNoRequest reports an ID
// that names no request; ErrInvalid wraps agent.ErrInvalidResponse for an
// answer the schema refuses, or reports a request whose handler the
// program does not submit.
func (h *Host) Respond(ctx context.Context, a Answer) (Report, error) {
	return h.h.respond(ctx, a)
}

func (h *host) respond(ctx context.Context, a Answer) (Report, error) {
	req, err := agent.FindRequest(ctx, h.st, a.Request)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return Report{}, fmt.Errorf("%w: %q", ErrNoRequest, a.Request)
	case err != nil:
		return Report{}, fmt.Errorf("standalone: read request %q: %w", a.Request, err)
	case !h.submitted[req.Handler]:
		return Report{}, fmt.Errorf("%w: request %q's handler %q is not one the program submits", ErrInvalid, req.ID, req.Handler)
	}
	// The app host never answers a request left open by a run it does not
	// serve (another configuration's, or a removed agent's) (ADR 0032,
	// item 10). ADR 0017's host keeps its behavior: its handler answers.
	if h.agents != nil {
		run, rerr := h.st.Run(ctx, req.Run)
		switch {
		case rerr != nil:
			return Report{}, fmt.Errorf("standalone: read request %q's run: %w", a.Request, rerr)
		case !h.serves(run.Instance, run.AgentType):
			return Report{}, fmt.Errorf("%w: request %q's run %s is not one this host serves", ErrInvalid, req.ID, run.ID)
		}
	}
	// A request already answered reports its handler's run, whatever this
	// answer holds (submit checks again under the lock before making one).
	if rep, ok, aerr := h.answered(ctx, &req); aerr != nil || ok {
		return rep, aerr
	}
	if err = agent.CheckResponse(&req, a.Value); err != nil {
		return Report{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	payload, err := json.Marshal(agent.Response{
		Request: req, Value: a.Value, By: h.principal(), At: h.now().UTC(), Operator: a.Operator,
	})
	if err != nil {
		return Report{}, fmt.Errorf("%w: encode the response: %w", ErrInvalid, err)
	}
	return h.submit(ctx, Submission{AgentType: req.Handler, Instance: req.Instance, Payload: payload, TriggerID: req.ID})
}

// answered reports the run of a request's handler, if it exists, under the
// request instance's lock.
func (h *host) answered(ctx context.Context, req *agent.Request) (Report, bool, error) {
	if err := h.locks.lock(ctx, req.Instance); err != nil {
		return Report{}, false, fmt.Errorf("standalone: waiting for instance %s: %w", req.Instance, err)
	}
	defer h.locks.unlock(req.Instance)
	// existingRun may drain the handler's run: the app host's admission,
	// lock then slot (ADR 0032, item 4).
	if err := h.slots.acquire(ctx); err != nil {
		return Report{}, false, fmt.Errorf("standalone: waiting for an activation slot: %w", err)
	}
	defer h.slots.release()
	return h.existingRun(ctx, &Submission{AgentType: req.Handler, Instance: req.Instance, TriggerID: req.ID})
}
