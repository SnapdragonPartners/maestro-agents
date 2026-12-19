package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// EndLease is the lease EndCancelled claims an instance with: long enough
// for its reads and one commit, short enough that a caller that dies
// holding it blocks the instance only briefly (ADR 0034, item 10).
const EndLease = 30 * time.Second

// endDetail is the detail of the outcome EndCancelled commits.
const endDetail = "ended without an activation"

// MaxOwnerBytes is the longest EndOptions.Owner: the Postgres store's
// identifier limit, the tightest of the reference stores'.
const MaxOwnerBytes = 1024

// checkOwner refuses an owner no reference store's Claim accepts (ADR 0034,
// item 8): CloseRequest checks it before it makes a closure, since a
// closure, once made, closes the request whatever follows, and
// EndCancelled before it records a cancel request.
func checkOwner(owner string) error {
	switch {
	case owner == "":
		return errors.New("no owner")
	case !utf8.ValidString(owner):
		return errors.New("owner is not valid UTF-8")
	case strings.IndexByte(owner, 0) >= 0:
		return errors.New("owner contains NUL")
	case len(owner) > MaxOwnerBytes:
		return fmt.Errorf("owner is %d bytes, limit %d", len(owner), MaxOwnerBytes)
	}
	return nil
}

// ErrNoCancelRequest is EndCancelled's refusal of a run that has no cancel
// request and is not a closure, or is waiting (ADR 0034, item 10): there
// is no cause to end it with.
var ErrNoCancelRequest = errors.New("agent: run has no cancel request")

// EndOptions are EndCancelled's options (ADR 0034, items 10 and 11).
type EndOptions struct {
	// Sink receives the entries' events after the commit; nil emits
	// nothing. A host using StoreSink passes it.
	Sink Sink
	// Redactor edits each event before the sink; nil clears Detail.
	Redactor Redactor
	// Logger receives the call's log lines; nil discards them.
	Logger *slog.Logger
	// Owner is the owner name the instance is claimed for. Required: 1 to
	// MaxOwnerBytes bytes of UTF-8 with no NUL, what every reference
	// store's Claim accepts, checked before anything is written.
	Owner string
}

// Ended is what EndCancelled did.
type Ended struct {
	// Progress is the error that stopped a Pending call, kept for the
	// caller's log; nil otherwise.
	Progress error
	// Run is the run as it now is: terminal once it is ended.
	Run store.Run
	// Pending reports that the call recorded the run's cancel request but
	// could not end it yet (a live lease, say); the request stands, and a
	// later call, or the lease holder's next activation, ends the run.
	Pending bool
}

// EndCancelled ends a run that has a cancel request, or is a closure, without
// an activation (ADR 0034, item 10, #63): it never loads the run's agent
// type or decodes its agent data, so a control plane with no registry can
// call it, on its own store, with the authority to cancel.
//
// A terminal run is returned as it is. A run with a cancel request is
// ended with the request's cause, whatever it is; a closure (IsClosure)
// with none gets one, with its payload's cause; any other run, and a
// waiting one whatever its request, is refused with ErrNoCancelRequest,
// with nothing written. Then it claims the instance (EndLease), reads the
// run again under the claim (releasing it, without writing, if the run
// ended meanwhile), folds the latest checkpoint's envelope and the entries
// after it for the run's consumption as recovery does, and in one commit
// appends activation_started and an outcome (cancelled, the cause's
// reason), sets the run's outcome and consumption and releases the claim.
// It writes no run_started and no checkpoint.
//
// It is safe to repeat. A live lease returns store.ErrNotClaimable, a
// commit whose result is unknown an error wrapping ErrStoreFailure after
// which the caller reads the run again; once this call has recorded the
// cancel request, every such exit is Ended.Pending instead, with no error.
func EndCancelled(ctx context.Context, s store.Store, runID string, opts EndOptions) (Ended, error) {
	if err := checkOwner(opts.Owner); err != nil {
		return Ended{}, refuse("end run %q: %v", runID, err)
	}
	run, err := s.Run(ctx, runID)
	switch {
	case err != nil:
		return Ended{}, fmt.Errorf("agent: end run %q: %w", runID, err)
	case run.Status.Terminal():
		return Ended{Run: run}, nil
	case run.Status != store.StatusRunnable:
		return Ended{Run: run}, notRunnable(&run)
	}
	cause, recorded, err := endCause(ctx, s, &run)
	if err != nil || cause == "" {
		return Ended{Run: run}, err
	}
	e := &ender{s: s, opts: opts, run: run, recorded: recorded}
	return e.end(ctx, cause)
}

// notRunnable is the refusal of a run neither runnable nor terminal, at
// the first read and under the claim alike: only a waiting run is, ADR
// 0034 item 10's ErrNoCancelRequest (none exists before #71, which
// decides how one is ended).
func notRunnable(run *store.Run) error {
	return fmt.Errorf("%w: end run %q: it is %s", ErrNoCancelRequest, run.ID, run.Status)
}

// endCause returns the cause to end the run with: its cancel request's,
// recording one from a closure's payload if it has none. An empty cause
// with no error means the run turned out to be terminal, now in run.
func endCause(ctx context.Context, s store.Store, run *store.Run) (store.CancelCause, bool, error) {
	req, ok, err := s.CancelRequest(ctx, run.ID)
	switch {
	case err != nil:
		return "", false, storeFailure(err)
	case ok:
		return checkedCause(run.ID, req.Cause)
	}
	c, isClosure := closureOf(run)
	if !isClosure {
		return "", false, fmt.Errorf("%w: run %q is not a closure", ErrNoCancelRequest, run.ID)
	}
	req, recorded, err := s.RequestCancel(ctx, run.ID, c.Cause)
	switch {
	case err != nil:
		return "", false, storeFailure(err)
	case req.Cause == "":
		// Nothing recorded and no earlier request: the run is terminal.
		again, serr := s.Run(ctx, run.ID)
		if serr != nil {
			return "", false, storeFailure(serr)
		}
		*run = again
		if !run.Status.Terminal() {
			return "", false, storeFailure(fmt.Errorf("run %q: no cancel request recorded, but the run is %s", run.ID, run.Status))
		}
		return "", false, nil
	}
	cause, _, err := checkedCause(run.ID, req.Cause)
	return cause, recorded, err
}

func checkedCause(run string, c store.CancelCause) (store.CancelCause, bool, error) {
	if CancelCause(c) == nil {
		return "", false, storeFailure(fmt.Errorf("run %q has a cancel request with unknown cause %q", run, c))
	}
	return c, false, nil
}

// causeReason is the RUN-3 reason a cancel request's cause ends a run with.
func causeReason(c store.CancelCause) string {
	switch c {
	case store.CancelOperator:
		return ReasonOperator
	case store.CancelSuperseded:
		return ReasonSuperseded
	case store.CancelUnauthorized:
		return ReasonUnauthorized
	case store.CancelExpired:
		return ReasonExpired
	}
	return ""
}

// ender is one EndCancelled call past its cause.
type ender struct {
	s    store.Store
	opts EndOptions
	run  store.Run
	// recorded reports that this call recorded the cancel request, so a
	// failure from here on is Pending.
	recorded bool
}

// stopped returns a failure after the cause is known: Pending, with no
// error, if this call recorded the cancel request.
func (e *ender) stopped(run store.Run, err error) (Ended, error) { //nolint:gocritic // hugeParam: a record, returned by value
	if e.recorded {
		return Ended{Run: run, Pending: true, Progress: err}, nil
	}
	return Ended{Run: run}, err
}

func (e *ender) end(ctx context.Context, cause store.CancelCause) (Ended, error) {
	own, err := e.s.Claim(ctx, e.run.Instance, e.opts.Owner, EndLease)
	if err != nil {
		return e.stopped(e.run, fmt.Errorf("agent: end run %q: claim: %w", e.run.ID, err))
	}
	fence := own.Fence()
	release := func() {
		// Giving the claim up is best effort, even once the caller's
		// context has ended: the short lease ends it anyway.
		_ = e.s.Release(durable(ctx), fence)
	}
	run, err := e.s.Run(ctx, e.run.ID)
	switch {
	case err != nil:
		release()
		return e.stopped(e.run, storeFailure(err))
	case run.Status.Terminal():
		// An activation ended the run between the first read and the
		// claim (ADR 0034, item 10).
		release()
		return Ended{Run: run}, nil
	case run.Status != store.StatusRunnable:
		release()
		return e.stopped(run, notRunnable(&run))
	}
	a, err := e.activation(ctx, &run, fence)
	if err != nil {
		release()
		return e.stopped(run, err)
	}
	out := OutcomeEntry{Status: store.StatusCancelled, Reason: store.Reason{Code: causeReason(cause)}, Detail: endDetail}
	// A run that never started took no step, and its entries say so (ADR
	// 0034, item 12); a started one's are at its checkpoint's step.
	var step uint64
	if a.own {
		step = a.step1()
	}
	b := a.entries()
	b.add(step, EntryActivationStarted, &ActivationStarted{
		Owner: fence.Owner, Epoch: fence.Epoch, CheckpointSeq: a.ckSeq, RecordSeq: a.nextEntry - 1,
	})
	b.outcome(step, &out)
	if b.err != nil {
		release()
		return e.stopped(run, b.err)
	}
	if cerr := a.commit(ctx, append(b.ops, a.finalOps(&out)...), b.next); cerr != nil {
		return e.unknown(ctx, &run, fence, cerr)
	}
	a.c.logger.Info("agent: run ended without an activation", "run", run.ID, "instance", run.Instance, "reason", out.Reason.Code)
	ended, rerr := e.s.Run(durable(ctx), run.ID)
	if rerr != nil {
		// The commit landed, so the run is ended even if it cannot be
		// read back, and the read's failure is not the call's: the run
		// is returned as the commit left it (ADR 0003 item 13).
		return Ended{Run: committed(run, &out)}, nil //nolint:nilerr // see above
	}
	return Ended{Run: ended}, nil
}

// committed returns the run record as the final commit's update left it:
// its outcome, its consumption and the next version. The store's time of
// the update is not known, so UpdatedAt is zero, never the earlier one.
func committed(run store.Run, out *OutcomeEntry) store.Run { //nolint:gocritic // hugeParam: a record, returned by value
	run.Status, run.Reason, run.Version = out.Status, out.Reason, run.Version+1
	run.UpdatedAt = time.Time{}
	if out.Consumed != nil {
		// Consumption is plain data; it always encodes.
		run.Consumed, _ = json.Marshal(out.Consumed) //nolint:errchkjson // see above
	}
	return run
}

// unknown handles a commit that did not land, or may not have: the run is
// read again, and returned if it is terminal (ADR 0034, item 10).
func (e *ender) unknown(ctx context.Context, run *store.Run, fence store.Fence, cerr error) (Ended, error) {
	if again, err := e.s.Run(durable(ctx), run.ID); err == nil {
		if again.Status.Terminal() {
			return Ended{Run: again}, nil
		}
		*run = again
	}
	_ = e.s.Release(durable(ctx), fence)
	return e.stopped(*run, commitErr(cerr).err)
}

// activation builds the view EndCancelled commits through: the run, its
// latest checkpoint's envelope (never its agent data) and the tail's
// consumption, folded as recovery folds it.
func (e *ender) activation(ctx context.Context, run *store.Run, fence store.Fence) (*activation, error) {
	logger := e.opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	c := &Controller{store: e.s, sink: e.opts.Sink, redact: e.opts.Redactor, logger: logger, telemetryTimeout: TelemetryTimeout}
	a := &activation{c: c, run: *run, fence: fence, scope: store.Scope{Kind: store.ScopeRun, ID: run.ID}, nextCk: 1}
	latest, ok, err := e.s.LatestCheckpoint(ctx, run.Instance)
	if err != nil {
		return nil, storeFailure(err)
	}
	var after uint64
	if ok && latest.Scope == a.scope {
		if latest.Format != checkpointFormat {
			return nil, refuse("run %q checkpoint %d has format %d, want %d", run.ID, latest.Seq, latest.Format, checkpointFormat)
		}
		// The envelope's fields are the runtime's; Data stays raw.
		if err := json.Unmarshal(latest.State, &a.cs); err != nil {
			return nil, refuse("run %q checkpoint %d: %v", run.ID, latest.Seq, err)
		}
		if a.cs.Consumed != nil {
			a.used = a.cs.Consumed.clone()
		}
		a.own, a.ckSeq, after = true, latest.Seq, latest.RecordSeq
	}
	if _, err := a.foldTail(ctx, after); err != nil {
		return nil, err
	}
	return a, nil
}
