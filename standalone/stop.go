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
// asking again is safe, as it is after a write a read shows did not land; if it also wraps store.ErrUnusable, only the store
// reopened can say.
func (ws *Workspace) Stop(ctx context.Context, id string) (st Stopped, err error) {
	h := ws.h
	defer func() {
		if errors.Is(err, store.ErrUnusable) {
			// Whichever read or write found it: the watch stops,
			// whatever its slots (ADR 0017, item 10).
			h.storeUnusable.Store(true)
			h.wakeWatch()
		}
	}()
	run, err := h.servedRun(ctx, id)
	if err != nil {
		return Stopped{}, err
	}
	if run.Status.Terminal() {
		return Stopped{Run: run.ID, Ended: true}, nil
	}
	dctx := context.WithoutCancel(ctx)
	_, recorded, err := h.st.RequestCancel(dctx, run.ID, store.CancelOperator)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return Stopped{}, fmt.Errorf("%w: %q", ErrNoRun, id)
	case err != nil:
		// The write may have landed: a read says. A store left unusable
		// says so to the read too, which the caller then reports, and the
		// watch, woken, finds (ADR 0005, item 17).
		_, ok, rerr := h.st.CancelRequest(dctx, run.ID)
		unusable := errors.Is(err, store.ErrUnusable) || errors.Is(rerr, store.ErrUnusable)
		switch {
		case rerr == nil && ok:
			recorded = true
		case rerr == nil && !unusable:
			// The read found none: the write did not land, which is no
			// doubt. Asking again is safe.
			return Stopped{}, fmt.Errorf("standalone: stop run %s: not recorded: %w", run.ID, err)
		default:
			if !unusable {
				// Perhaps a stop: kept, so the watch reads it within a
				// second, whatever its slots. A store left unusable is
				// reported, and the watch told, below.
				h.stops.addUnread(run.ID)
			}
			h.wakeWatch()
			return Stopped{}, fmt.Errorf("%w: stop run %s: %w; then %w", ErrUnknownOutcome, run.ID, err, readErr(rerr))
		}
	}
	if recorded {
		h.logger.Info("standalone: stop requested", "run", run.ID)
		h.beatNow(run.Instance)
		h.stops.add(run.ID)
		h.wakeWatch()
	}
	return Stopped{Run: run.ID, Ended: !recorded}, nil
}

// readErr is a read's error, or what a read that found nothing says.
func readErr(err error) error {
	if err == nil {
		return errors.New("no request was found")
	}
	return err
}

// pendingStops are the runs asked to stop and not yet seen ended. While
// there are any, the watch looks at the store at least every stopRecheck,
// whatever its slots and poll interval, so a stop it could not carry out
// at once (its instance held, a read or a claim that failed, a lease not
// yet expired) is carried out soon after it can be (ADR 0032, item 23).
type pendingStops struct {
	// runs holds each pending run: true for a stop known to be recorded,
	// false for a run whose request could not be read.
	runs map[string]bool
	mu   sync.Mutex
}

// stopRecheck is how often the watch looks while stops are pending.
const stopRecheck = time.Second

// add keeps a run whose stop is known to be recorded.
func (p *pendingStops) add(run string) { p.set(run, true) }

// addUnread keeps a run whose request could not be read, unless it is
// kept already.
func (p *pendingStops) addUnread(run string) { p.set(run, false) }

func (p *pendingStops) set(run string, recorded bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runs == nil {
		p.runs = map[string]bool{}
	}
	p.runs[run] = p.runs[run] || recorded
}

// unread reports whether a run is kept only because its request could not
// be read.
func (p *pendingStops) unread(run string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	recorded, ok := p.runs[run]
	return ok && !recorded
}

// dropUnread forgets a run kept only because its request could not be
// read: a read that found none, which may have begun before a stop was
// recorded, never forgets a stop.
func (p *pendingStops) dropUnread(run string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if recorded, ok := p.runs[run]; ok && !recorded {
		delete(p.runs, run)
	}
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

// has reports whether a run is kept.
func (p *pendingStops) has(run string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.runs[run]
	return ok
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
