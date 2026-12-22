package standalone

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// ErrUnknownOutcome is Accept's and Stop's error when the store could not
// say whether the answer, or the request to stop, was recorded: read the
// request again before answering again; stopping again is safe.
// If it wraps store.ErrUnusable, only the store reopened can say.
var ErrUnknownOutcome = errors.New("standalone: it may or may not have been recorded")

// Accepted is an answer recorded: the run that acts on it.
type Accepted struct {
	// Run is the handler's run.
	Run string `json:"run"`
	// Created is false when the request was already answered, by that run.
	Created bool `json:"created"`
}

// Accept records an answer to a request without waiting for it to be acted
// on (ADR 0032, item 20): it makes the handler's run, which Run then
// activates. The answer is accepted exactly when that run exists, so
// nothing that fails later loses it. Its checks and errors are Respond's, but
// that a request of a run the workspace does not serve is ErrNoRequest;
// an instance in use or with an unfinished run is ErrBusy at once, and the
// request stays open. A request already answered returns the run that
// answered it, also while that run is executing, while the program still
// submits its handler (else ErrInvalid, as for Respond). A request closed
// without an answer (ADR 0034, item 14) is ErrRequestClosed, its handler
// submitted or not (the closure is looked for first), whether its closure
// came first or won the race to the request's run, never an Accepted
// answer; so is any other exit after a first look that found the request
// open (ErrBusy, ErrUnknownOutcome, or ErrInvalid for a handler no longer
// submitted) when a reread finds a closure.
//
// ctx ends the reads before the run is made, never its making.
func (ws *Workspace) Accept(ctx context.Context, a Answer) (Accepted, error) {
	return ws.h.accept(ctx, a)
}

func (h *host) accept(ctx context.Context, a Answer) (Accepted, error) {
	req, err := h.request(ctx, a.Request)
	if err != nil {
		return Accepted{}, err
	}
	// A closure is looked for before the handler is: a closed request
	// whose handler was since removed is closed, not unanswerable.
	st, err := h.requestRun(ctx, &req)
	if err != nil {
		return Accepted{}, err
	}
	if st.Disposition == agent.RequestClosed {
		return Accepted{}, h.closedRun(&st.Run)
	}
	if !h.submitted[req.Handler] {
		err = fmt.Errorf("%w: request %q's handler %q is not one the program submits", ErrInvalid, req.ID, req.Handler)
		if st.Disposition == agent.RequestPending {
			// A closure made since the look is still the answer.
			err = h.closedInstead(ctx, &req, err)
		}
		return Accepted{}, err
	}
	if st.Disposition != agent.RequestPending {
		// What the look found decides: the answer's run, whose existence
		// is the acceptance, or another type's.
		return h.accepted(&req, &st.Run)
	}
	acc, err := h.acceptOpen(ctx, &req, &a)
	if err != nil {
		// A closure made since the look above may be why.
		return Accepted{}, h.closedInstead(ctx, &req, err)
	}
	return acc, nil
}

// acceptOpen accepts an answer to a request found open.
func (h *host) acceptOpen(ctx context.Context, req *agent.Request, a *Answer) (Accepted, error) {
	// Before the lock, which the handler holds while it runs.
	if acc, ok, aerr := h.acceptedRun(ctx, req); aerr != nil || ok {
		return acc, aerr
	}
	payload, err := h.response(req, a)
	if err != nil {
		return Accepted{}, err
	}
	if err = h.checkSubmission(&Submission{AgentType: req.Handler, Instance: req.Instance, Payload: payload, TriggerID: req.ID}); err != nil {
		return Accepted{}, err
	}
	if !h.locks.tryLock(req.Instance) {
		return Accepted{}, fmt.Errorf("%w: %s", ErrBusy, req.Instance)
	}
	defer h.unlock(req.Instance)
	if acc, ok, aerr := h.acceptedRun(ctx, req); aerr != nil || ok {
		return acc, aerr
	}
	if active, ok, aerr := h.st.ActiveRun(ctx, req.Instance); aerr != nil {
		return Accepted{}, fmt.Errorf("standalone: read instance %s: %w", req.Instance, aerr)
	} else if ok {
		// The request's own pending closure is no busy instance (ADR
		// 0034, item 14).
		if cerr := h.closureFor(&active, req.ID); cerr != nil {
			h.requests.answered(req.Instance, req.ID)
			return Accepted{}, cerr
		}
		return Accepted{}, fmt.Errorf("%w: %s", ErrBusy, req.Instance)
	}
	return h.acceptNew(context.WithoutCancel(ctx), req, payload)
}

// acceptNew makes the handler's run, under the instance's lock. It queues
// no trigger: the queue holds one until its run exists, and an answer
// becomes a run now or is refused, so a single write decides.
func (h *host) acceptNew(ctx context.Context, req *agent.Request, payload json.RawMessage) (Accepted, error) {
	var b [runIDRandomBytes]byte
	_, _ = rand.Read(b[:])
	id := req.Instance + "." + hex.EncodeToString(b[:])
	if h.sink != nil {
		if err := h.sink.recordPending(id, req.Instance); err != nil {
			return Accepted{}, err
		}
	}
	run, created, err := h.st.CreateRun(ctx, store.Run{
		ID: id, Instance: req.Instance, AgentType: req.Handler,
		TriggerID: req.ID, TriggerKind: SubmittedKind, Trigger: payload,
	})
	if err != nil {
		acc, ok, aerr := h.acceptedRun(ctx, req)
		switch {
		case errors.Is(aerr, ErrInvalid), errors.Is(aerr, ErrRequestClosed):
			return Accepted{}, aerr // a closure, or another type's run, has the ID
		case aerr != nil:
			h.requests.unsure(req.ID)
			h.logger.Error("standalone: an answer's run has no confirmed outcome", "run", id, "error_class", errorClass(err))
			// The lookup's error is kept too: it is the one that says the
			// store must be reopened.
			return Accepted{}, fmt.Errorf("%w: %w; then %w", ErrUnknownOutcome, err, aerr)
		case !ok && errors.Is(err, store.ErrInstanceBusy):
			return Accepted{}, fmt.Errorf("%w: %s", ErrBusy, req.Instance)
		case !ok:
			return Accepted{}, fmt.Errorf("standalone: create run: %w", err)
		}
		// The create landed: if its run is this one, this answer made it.
		acc.Created = acc.Run == id
		h.requests.answered(req.Instance, req.ID)
		return acc, nil
	}
	h.requests.answered(req.Instance, req.ID)
	if !created {
		// Another run had the ID first: a closure, or another type's.
		return h.accepted(req, &run)
	}
	h.logger.Info("standalone: run created", "run", run.ID, "agent_type", req.Handler, "trigger_kind", SubmittedKind)
	return Accepted{Run: run.ID, Created: true}, nil
}

// acceptedRun is the run that answered a request, if one has.
func (h *host) acceptedRun(ctx context.Context, req *agent.Request) (Accepted, bool, error) {
	st, err := h.requestRun(ctx, req)
	if err != nil || st.Disposition == agent.RequestPending {
		return Accepted{}, false, err
	}
	acc, err := h.accepted(req, &st.Run)
	return acc, err == nil, err
}

// accepted is the answer a request's run records: its handler's run, the
// answer's; a closure is ErrRequestClosed (ADR 0034, item 14); another
// type's run under the request's ID, which Submit can make, is ErrInvalid.
func (h *host) accepted(req *agent.Request, run *store.Run) (Accepted, error) {
	if _, ok := agent.IsClosure(run); ok {
		return Accepted{}, h.closedRun(run)
	}
	if run.AgentType == agent.ClosureType || run.AgentType != req.Handler {
		return Accepted{}, fmt.Errorf("%w: request %q's trigger has run %s of agent type %q", ErrInvalid, req.ID, run.ID, run.AgentType)
	}
	return Accepted{Run: run.ID}, nil
}

// unlock releases an instance's lock and wakes the app host's watch, for
// every holder but the watch itself: what held a run back from a dispatch
// (the lock, or the slot, which is given back before it) is free now. The
// watch's own unlocks do not wake it, or it would never rest.
func (h *host) unlock(instance string) {
	h.locks.unlock(instance)
	h.wakeWatch()
}

// wakeWatch starts the watch's next pass at once.
func (h *host) wakeWatch() {
	select {
	case h.wake <- struct{}{}:
	default: // one is pending, or this is ADR 0017's host, which has none
	}
}
