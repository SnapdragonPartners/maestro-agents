package standalone

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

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
		h.stops.add(run.ID)
		h.wakeWatch()
	}
	return Stopped{Run: run.ID, Ended: !recorded}, nil
}

// pendingStops are the runs asked to stop and not yet seen ended. While
// there are any, the watch looks at the store at least every stopRecheck,
// whatever its slots and poll interval, so a stop it could not carry out
// at once (its instance held, a read or a claim that failed, a lease not
// yet expired) is carried out soon after it can be (ADR 0032, item 23).
type pendingStops struct {
	runs map[string]bool
	mu   sync.Mutex
}

// stopRecheck is how often the watch looks while stops are pending.
const stopRecheck = time.Second

func (p *pendingStops) add(run string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runs == nil {
		p.runs = map[string]bool{}
	}
	p.runs[run] = true
}

func (p *pendingStops) drop(run string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.runs, run)
}

func (p *pendingStops) list() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return sortedKeys(p.runs)
}

// beatNow makes the heartbeat of an instance's activation, if there is one
// here, beat at once, and so find a cancel request just recorded. An
// activation whose heartbeat has not started reads the request itself.
func (h *host) beatNow(instance string) {
	if c, ok := h.beats.Load(instance); ok {
		nudge(c.(chan struct{})) //nolint:forcetypeassert // startHeartbeat's
	}
}

// nudge sends on a channel of one pending wake, unless one is pending.
func nudge(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
