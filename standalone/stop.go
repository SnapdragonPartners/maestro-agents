package standalone

import (
	"context"
	"errors"
	"fmt"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// Stopped is what came of asking a run to stop.
type Stopped struct {
	Run string `json:"run"`
	// Ended is true when the run had already ended, and so keeps its
	// outcome, whatever was asked of it before.
	Ended bool `json:"ended"`
}

// Stop asks a run to stop, for the person at the workspace (ADR 0032, item
// 23): it records the cancel request of ADR 0024, item 6, and returns. An
// activation in progress is told at once, and a run between activations is
// claimed for it before any other; it then ends cancelled, for the reason
// "operator". A run that was already committing its end keeps that outcome,
// so only its status says how it ended. Asking again changes nothing. A run
// the workspace does not serve is ErrNoRun.
//
// ctx ends the read before the request is recorded, never its recording. An
// error that leaves it unsure whether it was is ErrUnknownOutcome, and
// asking again is safe.
func (ws *Workspace) Stop(ctx context.Context, id string) (Stopped, error) {
	h := ws.h
	run, err := h.servedRun(ctx, id)
	if err != nil {
		return Stopped{}, err
	}
	if run.Status.Terminal() {
		return Stopped{Run: run.ID, Ended: true}, nil
	}
	_, recorded, err := h.st.RequestCancel(context.WithoutCancel(ctx), run.ID, store.CancelOperator)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return Stopped{}, fmt.Errorf("%w: %q", ErrNoRun, id)
	case err != nil:
		return Stopped{}, fmt.Errorf("%w: stop run %s: %w", ErrUnknownOutcome, run.ID, err)
	}
	if recorded {
		h.logger.Info("standalone: stop requested", "run", run.ID)
		h.beatNow(run.Instance)
		h.stopNoticed.Store(true)
		h.wakeWatch()
	}
	return Stopped{Run: run.ID, Ended: !recorded}, nil
}

// beatNow makes the heartbeat of an instance's activation, if there is one
// here, beat at once, and so find a cancel request just recorded. An
// activation whose heartbeat has not started reads the request itself.
func (h *host) beatNow(instance string) {
	if c, ok := h.beats.Load(instance); ok {
		select {
		case c.(chan struct{}) <- struct{}{}: //nolint:forcetypeassert // startHeartbeat's
		default: // one is pending
		}
	}
}
