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

// closedBy is ErrRequestClosed for a request and its closure's run.
func closedBy(req *agent.Request, run *store.Run) error {
	return fmt.Errorf("%w: request %q, by run %s", ErrRequestClosed, req.ID, run.ID)
}

// closure is ErrRequestClosed when a closure holds the request's ID, nil
// when none does, or the read's error.
func (h *host) closure(ctx context.Context, req *agent.Request) error {
	st, err := h.requestRun(ctx, req)
	switch {
	case err != nil:
		return err
	case st.Disposition == agent.RequestClosed:
		return closedBy(req, &st.Run)
	}
	return nil
}

// closedInstead reads a request's trigger again after an answer failed
// (ADR 0034, item 14): a closure made meanwhile, which may be why it
// failed, is ErrRequestClosed, so no responder is told to retry, or that
// the outcome is unknown, for a request already closed. Otherwise, and if
// the read fails, it is the answer's own error.
func (h *host) closedInstead(ctx context.Context, req *agent.Request, err error) error {
	if errors.Is(err, ErrRequestClosed) {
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
	rep = Report{Run: st.Run.ID, Status: st.Run.Status, Reason: st.Run.Reason}
	if st.Run.Status.Terminal() {
		h.recordedOutcome(context.WithoutCancel(ctx), &rep)
	}
	return rep, true, closedBy(req, &st.Run)
}
