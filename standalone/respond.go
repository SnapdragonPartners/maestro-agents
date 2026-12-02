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
	// A request already answered reports its handler's run, whatever this
	// answer holds (submit checks again under the lock before making one).
	if rep, ok, aerr := h.answered(ctx, &req); aerr != nil || ok {
		return rep, aerr
	}
	if err = agent.CheckResponse(&req, a.Value); err != nil {
		return Report{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	payload, err := json.Marshal(agent.Response{
		Request: req, Value: a.Value, By: h.cfg.Principal, At: h.now().UTC(), Operator: a.Operator,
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
	return h.existingRun(ctx, &Submission{AgentType: req.Handler, Instance: req.Instance, TriggerID: req.ID})
}
