package standalone

import (
	"context"
	"errors"
	"fmt"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// ErrRequestClosed is Respond's and Accept's error for a request closed
// without an answer (ADR 0034, item 14): a closure run, an expiry's or an
// operator's cancel, holds its ID. The request is never answered; reading
// it says why (RequestStatus.ClosedBy, ClosedReason).
var ErrRequestClosed = errors.New("standalone: the request is closed")

// requestRun reads the run for a request's ID and classifies it
// (agent.RequestState). A request with any run is no longer open, so the
// app host's index drops it (ADR 0034, item 14): a closure runs no
// activation that would.
func (h *host) requestRun(ctx context.Context, req *agent.Request) (agent.RequestRun, error) {
	st, err := agent.RequestState(ctx, h.st, req)
	if err != nil {
		return agent.RequestRun{}, fmt.Errorf("standalone: read request %q: %w", req.ID, err)
	}
	if st.Disposition != agent.RequestPending {
		h.requests.answered(req.Instance, req.ID)
	}
	return st, nil
}

// requestClosed is ErrRequestClosed with the closure's run, as found: a
// caller that met the closure reports it from this, never from another
// read that may fail (ADR 0034, item 14).
type requestClosed struct {
	// by is the host that met the closure in its own store: one met
	// anywhere else (another host's error, passed along as a context's
	// cancellation cause, may name the same request and instance) is no
	// evidence here.
	by      *host
	request string
	run     store.Run
}

func (e *requestClosed) Error() string {
	return fmt.Sprintf("%v: request %q, by run %s", ErrRequestClosed, e.request, e.run.ID)
}

func (e *requestClosed) Unwrap() error { return ErrRequestClosed }

// closedRun is ErrRequestClosed for a closure's run this host read, the
// request its trigger ID.
func (h *host) closedRun(run *store.Run) error {
	return &requestClosed{by: h, run: *run, request: run.TriggerID}
}

// closureFor is ErrRequestClosed when run, read by this host, is the
// closure of the request whose trigger ID is trigger, on the run's
// instance; nil otherwise.
func (h *host) closureFor(run *store.Run, trigger string) error {
	if trigger == "" || run.TriggerID != trigger {
		return nil
	}
	if _, ok := agent.IsClosure(run); ok {
		return h.closedRun(run)
	}
	return nil
}

// closure is ErrRequestClosed when a closure holds the request's ID, nil
// when none does, or the read's error.
func (h *host) closure(ctx context.Context, req *agent.Request) error {
	st, err := h.requestRun(ctx, req)
	switch {
	case err != nil:
		return err
	case st.Disposition == agent.RequestClosed:
		return h.closedRun(&st.Run)
	}
	return nil
}

// closedInstead reads a request's trigger again after an answer failed
// (ADR 0034, item 14): a closure made meanwhile, which may be why it
// failed, is ErrRequestClosed, so no responder is told to retry, or that
// the outcome is unknown, for a request already closed. Otherwise, and if
// the read fails, it is the answer's own error.
func (h *host) closedInstead(ctx context.Context, req *agent.Request, err error) error {
	rc, err := h.ownClosure(req, err)
	if rc != nil {
		return err
	}
	if cerr := h.closure(context.WithoutCancel(ctx), req); errors.Is(cerr, ErrRequestClosed) {
		return cerr
	}
	return err
}

// closedReport is Respond's report of a request's closure: the closure's
// run, its status and reason, and its recorded outcome once it has ended,
// with ErrRequestClosed. ok is false when no closure holds the ID; err is
// then the read's, if it failed.
func (h *host) closedReport(ctx context.Context, req *agent.Request) (rep Report, ok bool, err error) {
	st, err := h.requestRun(ctx, req)
	if err != nil || st.Disposition != agent.RequestClosed {
		return Report{}, false, err
	}
	rep, err = h.reportClosedRun(ctx, &st.Run)
	return rep, true, err
}

// reportClosedRun is Respond's report of a closure this host read, with
// ErrRequestClosed.
func (h *host) reportClosedRun(ctx context.Context, run *store.Run) (Report, error) {
	rep := Report{Run: run.ID, Status: run.Status, Reason: run.Reason}
	if run.Status.Terminal() {
		h.recordedOutcome(context.WithoutCancel(ctx), &rep)
	}
	return rep, h.closedRun(run)
}

// ownClosure sorts an answer's error by the closure it carries: one this
// host read for req is returned with the error; any other (another
// request's, or another host's, passed along as a context's cancellation
// cause) never classes this answer, so the error loses that class,
// keeping its text, and the caller's own reread decides.
func (h *host) ownClosure(req *agent.Request, err error) (*requestClosed, error) {
	var rc *requestClosed
	switch {
	case errors.As(err, &rc) && rc.by == h && rc.request == req.ID && rc.run.Instance == req.Instance:
		return rc, err
	case !errors.Is(err, ErrRequestClosed):
		return nil, err
	}
	// Closed with no evidence of this host's for req: a bare or wrapped
	// sentinel, or another's closure.
	return nil, fmt.Errorf("standalone: answer to request %q stopped: %s", req.ID, err.Error()) //nolint:err113 // its cause belongs to another request
}

// reportClosed is the report of req's closure an error carries, with the
// error; ok is false when it carries none, and err is then the error,
// without another request's closure's class.
func (h *host) reportClosed(ctx context.Context, req *agent.Request, err error) (rep Report, ok bool, _ error) {
	rc, err := h.ownClosure(req, err)
	if rc == nil {
		return Report{}, false, err
	}
	rep, err = h.reportClosedRun(ctx, &rc.run)
	return rep, true, err
}
