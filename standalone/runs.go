package standalone

import (
	"context"
	"errors"
	"fmt"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// ErrNoRun is the error for a run ID that names no run of the workspace's
// configured agents.
var ErrNoRun = errors.New("standalone: no such run")

// ErrNoAgent is the error for a name that is no configured agent's.
var ErrNoAgent = errors.New("standalone: no such agent")

// RunStatus is a run's status with what the workspace knows of it.
type RunStatus struct {
	// Agent is the configured agent the run is under.
	Agent string `json:"agent"`
	// Input is the input file's name, empty for a run with none.
	Input string `json:"input"`
	agent.RunStatus
}

// RequestStatus is a request and what can be done with it here.
type RequestStatus struct {
	// Agent is the configured agent whose run opened it.
	Agent string `json:"agent"`
	// AnsweredBy is the run that acts on its answer, empty while it is
	// open, and for a closed request.
	AnsweredBy string `json:"answered_by"`
	// ClosedBy is the closure run that closed it without an answer (ADR
	// 0034, item 14), an expiry's or an operator's cancel; empty unless it
	// is closed.
	ClosedBy string `json:"closed_by,omitempty"`
	// ClosedReason is the closure's reason, its cause's, once it has
	// ended: expired for an expiry, operator for an admin's cancel, or
	// superseded or unauthorized, the other causes CloseRequest takes;
	// empty before, and unless it is closed.
	ClosedReason string `json:"closed_reason,omitempty"`
	agent.Request
	// Answerable is false when nothing here can act on an answer: the
	// program no longer submits the handler, another type's run was
	// submitted under the request's ID, or it is closed.
	Answerable bool `json:"answerable"`
}

// Runs returns a page of a configured agent's runs, its handlers' included
// (ADR 0032, item 19), as store.RunLister pages them, and whether more
// follow. A cursor that names no run of the agent is ErrNoRun.
func (ws *Workspace) Runs(ctx context.Context, name string, q store.RunQuery) ([]store.Run, bool, error) {
	a, ok := ws.h.agents[name]
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrNoAgent, name)
	}
	l, ok := ws.h.st.(store.RunLister)
	if !ok {
		return nil, false, errors.New("standalone: the store does not list an agent's runs")
	}
	if q.After != "" {
		run, err := ws.h.servedRun(ctx, q.After)
		if err != nil {
			return nil, false, err
		}
		if of, _ := ws.h.agentOf(run.Instance); of != a {
			return nil, false, fmt.Errorf("%w: %q is not agent %q's", ErrNoRun, q.After, name)
		}
	}
	runs, more, err := l.RunsByPrefix(ctx, a.prefix(), append(sortedKeys(ws.h.submitted), a.agentType), q)
	if err != nil {
		return nil, false, fmt.Errorf("standalone: list agent %s's runs: %w", name, err)
	}
	return runs, more, nil
}

// servedRun reads a run, ErrNoRun unless a configured agent serves it.
func (h *host) servedRun(ctx context.Context, id string) (store.Run, error) {
	run, err := h.st.Run(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalid):
		return store.Run{}, fmt.Errorf("%w: %q", ErrNoRun, id)
	case err != nil:
		return store.Run{}, fmt.Errorf("standalone: read run %q: %w", id, err)
	case !h.serves(run.Instance, run.AgentType):
		return store.Run{}, fmt.Errorf("%w: %q", ErrNoRun, id)
	}
	return run, nil
}

// Status derives a run's status (agent.Status). A run of no configured
// agent is ErrNoRun, as one never made is.
func (ws *Workspace) Status(ctx context.Context, id string) (RunStatus, error) {
	run, err := ws.h.servedRun(ctx, id)
	if err != nil {
		return RunStatus{}, err
	}
	st, err := agent.Status(ctx, ws.h.st, id)
	if err != nil {
		return RunStatus{}, fmt.Errorf("standalone: read run %q: %w", id, err)
	}
	a, _ := ws.h.agentOf(run.Instance)
	out := RunStatus{RunStatus: st, Agent: a.name}
	if in, ok, ierr := agent.TriggerInput(run.Trigger); ierr == nil && ok {
		out.Input = in.Name
	}
	return out, nil
}

// Request reads a request, open, answered or closed (ADR 0034, item 14):
// a closed request is no error, and is never reported as answered. One of
// no configured agent's run is ErrNoRequest, as one never opened is.
func (ws *Workspace) Request(ctx context.Context, id string) (RequestStatus, error) {
	req, err := ws.h.request(ctx, id)
	if err != nil {
		return RequestStatus{}, err
	}
	st, err := ws.h.requestRun(ctx, &req)
	if err != nil {
		return RequestStatus{}, err
	}
	a, _ := ws.h.agentOf(req.Instance)
	out := RequestStatus{Request: req, Agent: a.name}
	switch st.Disposition {
	case agent.RequestPending:
		out.Answerable = ws.h.submitted[req.Handler]
	case agent.RequestAnswered:
		out.AnsweredBy, out.Answerable = st.Run.ID, ws.h.submitted[req.Handler]
	case agent.RequestClosed:
		out.ClosedBy = st.Run.ID
		if st.Run.Status.Terminal() {
			out.ClosedReason = st.Run.Reason.Code
		}
	case agent.RequestTaken:
	}
	return out, nil
}
