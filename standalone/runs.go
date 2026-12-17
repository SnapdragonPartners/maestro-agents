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
	// AnsweredBy is the run that acts on its answer, empty while it is open.
	AnsweredBy string `json:"answered_by"`
	agent.Request
	// Answerable is false when nothing here can act on an answer: the
	// program no longer submits the handler, or another type's run was
	// submitted under the request's ID.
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

// Request reads a request, open or answered. One of no configured agent's
// run is ErrNoRequest, as one never opened is.
func (ws *Workspace) Request(ctx context.Context, id string) (RequestStatus, error) {
	req, err := ws.h.request(ctx, id)
	if err != nil {
		return RequestStatus{}, err
	}
	by, _, err := ws.h.acceptedRun(ctx, &req)
	taken := errors.Is(err, ErrInvalid)
	if err != nil && !taken {
		return RequestStatus{}, err
	}
	a, _ := ws.h.agentOf(req.Instance)
	return RequestStatus{Request: req, Agent: a.name, AnsweredBy: by.Run, Answerable: ws.h.submitted[req.Handler] && !taken}, nil
}
