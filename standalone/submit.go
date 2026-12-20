package standalone

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/SnapdragonPartners/maestro-agents/internal/storecore"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// SubmittedKind is the trigger kind of a submitted run (ADR 0021, item 1):
// a submitted agent type declares it in its manifest.
const SubmittedKind = "submitted"

// Submitted runs' identities (ADR 0021, item 2).
const (
	submittedTriggerPrefix = "submitted:"
	maxInstanceID          = 128
	runIDRandomBytes       = 16
)

// ErrBusy is Submit's error for an instance that has a run still
// unfinished, here or in another host's live claim: retry later (ADR 0021,
// item 3).
var ErrBusy = errors.New("standalone: the instance has an unfinished run")

// ErrInvalid is Submit's error for a submission it refuses before making a
// run: an agent type the program does not submit, or a malformed instance.
var ErrInvalid = errors.New("standalone: invalid submission")

// Submission is a trigger submitted in process (ADR 0021, item 2): a run
// of a submitted agent type on an instance, with a payload the type reads
// from agent.Env.Trigger.
type Submission struct {
	// AgentType is one of Program.Submitted.
	AgentType string
	// Instance is the run's instance: letters, digits, '.', '_' and '-',
	// at most 128 bytes.
	Instance string
	// TriggerID is the run's trigger identity, chosen by the caller (ADR
	// 0021 item 2, as ADR 0024 amends it): a submission whose trigger
	// already has a run on the instance makes none and reports that run.
	// A response uses its request's ID (Host.Respond). Empty draws
	// "submitted:<hex>" at random, never deduplicated.
	TriggerID string
	// Payload is the trigger's payload, JSON.
	Payload json.RawMessage
}

// Submit makes a run of the submission and activates it to its end, and
// returns its report (ADR 0021, items 2 and 3). It first finishes any
// runnable run the instance has, of a type the host serves, so a run left
// by a crash or a shutdown does not hold the instance. It returns ErrBusy
// when the instance still has an unfinished run, ErrInvalid for a
// submission it refuses, and otherwise an error only when the run cannot
// be made; a run that does not succeed is a report. Cancelling ctx shuts
// the activation down at its next step boundary, leaving the run runnable.
// Submit is safe for concurrent use; runs on one instance are serialized.
func (h *Host) Submit(ctx context.Context, s Submission) (Report, error) {
	return h.h.submit(ctx, s)
}

func (h *host) submit(ctx context.Context, s Submission) (Report, error) {
	if err := h.checkSubmission(&s); err != nil {
		return Report{}, err
	}
	if err := h.locks.lock(ctx, s.Instance); err != nil {
		return Report{}, fmt.Errorf("standalone: waiting for instance %s: %w", s.Instance, err)
	}
	defer h.unlock(s.Instance)
	// The app host's admission: lock, then slot, before anything that may
	// activate or make a run (ADR 0032, item 4). A wait ctx ends has made
	// nothing.
	if err := h.slots.acquire(ctx); err != nil {
		return Report{}, fmt.Errorf("standalone: waiting for an activation slot: %w", err)
	}
	defer h.slots.release()
	dctx := context.WithoutCancel(ctx)
	// A trigger that already has its run makes none (ADR 0024, item 11),
	// whatever else holds the instance: it is looked up before any
	// unrelated work is drained.
	if s.TriggerID != "" {
		if rep, ok, err := h.existingRun(ctx, &s); err != nil || ok {
			return rep, err
		}
	}
	if err := h.drain(ctx, s.Instance, s.TriggerID); err != nil {
		return Report{}, err
	}
	var b [runIDRandomBytes]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	trigger := cmp.Or(s.TriggerID, submittedTriggerPrefix+id)
	run, err := h.makeRun(dctx, &store.Trigger{
		Instance: s.Instance, ID: trigger, Kind: SubmittedKind, Payload: s.Payload,
	}, s.Instance+"."+id, s.AgentType)
	switch {
	case errors.Is(err, store.ErrInstanceBusy):
		// A submission's trigger is queued only until its run exists; a
		// refused one never gets a run, so its trigger must not linger
		// (a file trigger's stays, ADR 0017 item 12).
		if rerr := h.st.RemoveTrigger(dctx, s.Instance, trigger); rerr != nil {
			h.logger.Warn("standalone: cannot remove a refused submission's trigger", "instance", s.Instance, "error_class", errorClass(rerr))
		}
		return Report{}, fmt.Errorf("%w: %s", ErrBusy, s.Instance)
	case err != nil:
		return Report{}, err
	}
	rep := Report{Run: run.ID, Status: run.Status, Reason: run.Reason}
	if ctx.Err() != nil {
		return rep, nil // shut down before the run started: it stays runnable
	}
	h.fill(&rep, h.activate(ctx, &run))
	return rep, nil
}

// checkSubmission refuses a submission before anything is made.
func (h *host) checkSubmission(s *Submission) error {
	if !h.submitted[s.AgentType] {
		return fmt.Errorf("%w: agent type %q is not one the program submits", ErrInvalid, s.AgentType)
	}
	if err := checkInstanceID(s.Instance); err != nil {
		return err
	}
	if _, ok := h.agentOf(s.Instance); !ok {
		// The app host runs a submission under the agent its instance
		// names (ADR 0032, item 10).
		return fmt.Errorf("%w: instance %q names no configured agent", ErrInvalid, s.Instance)
	}
	if !json.Valid(s.Payload) {
		return fmt.Errorf("%w: the payload is not JSON", ErrInvalid)
	}
	if s.TriggerID != "" {
		if err := storecore.CheckID("trigger ID", s.TriggerID); err != nil {
			return fmt.Errorf("%w: trigger ID %q: %w", ErrInvalid, s.TriggerID, err)
		}
	}
	return nil
}

// existingRun reports the run a submission's trigger already has (ADR 0024,
// item 11): a repeated response makes no run and drains nothing else. Its
// own run, if unfinished (a crash or a shutdown), is drained first, which
// finishes it if it is runnable here; otherwise the instance is ErrBusy.
func (h *host) existingRun(ctx context.Context, s *Submission) (Report, bool, error) {
	run, ok, err := h.st.RunByTrigger(ctx, s.Instance, s.TriggerID)
	switch {
	case err != nil:
		return Report{}, false, fmt.Errorf("standalone: read instance %s: %w", s.Instance, err)
	case !ok:
		return Report{}, false, nil
	}
	h.requests.answered(s.Instance, s.TriggerID)
	if err = h.closureFor(&run, s.TriggerID); err != nil {
		// A request closed without an answer (ADR 0034, item 14).
		return Report{}, false, err
	}
	if run.AgentType != s.AgentType {
		return Report{}, false, fmt.Errorf("%w: trigger %q already has run %s of agent type %q", ErrInvalid, s.TriggerID, run.ID, run.AgentType)
	}
	if !run.Status.Terminal() {
		if err = h.drain(ctx, s.Instance, ""); err != nil {
			return Report{}, false, err
		}
		if run, err = h.st.Run(ctx, run.ID); err != nil {
			return Report{}, false, fmt.Errorf("standalone: read run %s: %w", run.ID, err)
		}
	}
	rep := Report{Run: run.ID, Status: run.Status, Reason: run.Reason}
	if run.Status.Terminal() {
		h.recordedOutcome(context.WithoutCancel(ctx), &rep)
	}
	return rep, true, nil
}

// drain activates the instance's runnable run, if it has one of a type the
// host serves, under the caller's instance lock. A run still unfinished
// afterwards, or one this host cannot activate, is ErrBusy; but the
// pending closure of the request whose ID is trigger, if one is given, is
// ErrRequestClosed (ADR 0034, item 14).
func (h *host) drain(ctx context.Context, instance, trigger string) error {
	run, ok, err := h.st.ActiveRun(ctx, instance)
	switch {
	case err != nil:
		return fmt.Errorf("standalone: read instance %s: %w", instance, err)
	case !ok:
		return nil
	}
	if err = h.closureFor(&run, trigger); err != nil {
		h.requests.answered(instance, trigger)
		return err
	}
	if run.Status != store.StatusRunnable || !h.serves(run.Instance, run.AgentType) || ctx.Err() != nil {
		return fmt.Errorf("%w: %s", ErrBusy, instance)
	}
	if r := h.activate(ctx, &run); r.interrupted() {
		return fmt.Errorf("%w: %s", ErrBusy, instance)
	}
	return nil
}

// fill copies an activation's result into a report.
func (h *host) fill(rep *Report, r *result) {
	rep.Activated = true
	rep.Status, rep.Reason = r.Status, r.Reason
	if r.Err != nil {
		rep.Error = r.Err.Error()
		return
	}
	rep.Detail, rep.Steps = r.Outcome.Detail, r.Outcome.Steps
	c := r.Outcome.Consumed
	rep.Consumed = &c
}

func checkInstanceID(s string) error {
	if s == "" || len(s) > maxInstanceID {
		return fmt.Errorf("%w: instance %q: 1 to %d bytes", ErrInvalid, s, maxInstanceID)
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("%w: instance %q: letters, digits, '.', '_' and '-' only", ErrInvalid, s)
		}
	}
	// The stores encode an uppercase letter or '.' in three bytes, so the
	// derived run ID, the longest name made from the instance, must fit a
	// path component before anything is enqueued under it.
	if err := storecore.CheckID("run ID", s+"."+strings.Repeat("0", 2*runIDRandomBytes)); err != nil {
		return fmt.Errorf("%w: instance %q makes a run ID too long for the store", ErrInvalid, s)
	}
	return nil
}

// instanceLocks serializes activations per instance within the process
// (ADR 0002; ADR 0021, item 3): the scheduler takes an instance's lock
// without waiting, Submit and RunInput wait for it. The zero value is
// ready to use.
type instanceLocks struct {
	held map[string]chan struct{}
	mu   sync.Mutex
}

// take marks the instance held; l.mu is held by the caller.
func (l *instanceLocks) take(instance string) {
	if l.held == nil {
		l.held = map[string]chan struct{}{}
	}
	l.held[instance] = make(chan struct{})
}

// tryLock takes the instance's lock if it is free.
func (l *instanceLocks) tryLock(instance string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[instance]; ok {
		return false
	}
	l.take(instance)
	return true
}

// lock waits for the instance's lock, or for ctx to end.
func (l *instanceLocks) lock(ctx context.Context, instance string) error {
	for {
		l.mu.Lock()
		ch, ok := l.held[instance]
		if !ok {
			l.take(instance)
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return context.Cause(ctx) //nolint:wrapcheck // the caller names the wait
		}
	}
}

// unlock releases the instance's lock, waking its waiters.
func (l *instanceLocks) unlock(instance string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ch, ok := l.held[instance]; ok {
		close(ch)
		delete(l.held, instance)
	}
}
