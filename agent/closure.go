package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/strictjson"
)

// ClosureType is the reserved agent type and trigger kind of a closure run
// (ADR 0034, item 8): the run a host makes for a request's ID to close the
// request without an answer, ended at once by EndCancelled. No type may be
// registered under it (ReservedPrefix), so no worker ever activates one.
const ClosureType = ReservedPrefix + "request-closed"

// RequestClosure is a closure run's payload: the request it closes, the
// cause it is cancelled with and the host's time (ADR 0034, item 8).
type RequestClosure struct {
	At      time.Time         `json:"at"`
	Request string            `json:"request"`
	Cause   store.CancelCause `json:"cause"`
}

// RequestRef names a request: its instance and its ID (ADR 0030).
type RequestRef struct {
	Instance string `json:"instance"`
	ID       string `json:"id"`
}

// Ref returns the request's reference.
func (r *Request) Ref() RequestRef { return RequestRef{Instance: r.Instance, ID: r.ID} }

// IsClosure reports whether a run is a closure, and returns its payload: its
// agent type and trigger kind are both ClosureType and its payload decodes
// strictly as a RequestClosure with a valid cause naming the run's own
// trigger ID (ADR 0034, item 10). A run that names the type but fails the
// test is not one.
func IsClosure(run *store.Run) (RequestClosure, bool) {
	if run.AgentType != ClosureType || run.TriggerKind != ClosureType {
		return RequestClosure{}, false
	}
	var c RequestClosure
	if err := strictjson.Decode(run.Trigger, &c); err != nil {
		return RequestClosure{}, false
	}
	if !c.Cause.Valid() || c.Request == "" || c.Request != run.TriggerID {
		return RequestClosure{}, false
	}
	return c, true
}

// closureOf is IsClosure, by its other name inside the package.
func closureOf(run *store.Run) (RequestClosure, bool) { return IsClosure(run) }

// NewClosureRun builds the closure run for a request (ADR 0034, item 8): on
// the request's instance, with its ID as the trigger ID, ClosureType as the
// agent type and trigger kind, and a RequestClosure payload. It checks the
// cause and the reference's shape, not that the request is open: a host
// writing its own run record verifies that first, as CloseRequest does.
func NewClosureRun(req RequestRef, cause store.CancelCause, at time.Time, runID string) (store.Run, error) {
	switch {
	case !cause.Valid():
		return store.Run{}, fmt.Errorf("agent: close request %q: cause %q: %w", req.ID, cause, store.ErrInvalid)
	case req.Instance == "" || runID == "":
		return store.Run{}, fmt.Errorf("agent: close request %q: no instance or run ID: %w", req.ID, store.ErrInvalid)
	}
	if _, ok := requestRun(req.ID); !ok {
		return store.Run{}, fmt.Errorf("agent: close request %q: not a request ID: %w", req.ID, store.ErrInvalid)
	}
	payload, err := json.Marshal(RequestClosure{Request: req.ID, Cause: cause, At: at.UTC()})
	if err != nil {
		return store.Run{}, fmt.Errorf("agent: close request %q: %w", req.ID, err)
	}
	return store.Run{
		ID: runID, Instance: req.Instance, AgentType: ClosureType, TriggerKind: ClosureType,
		TriggerID: req.ID, Trigger: payload,
	}, nil
}

// Closed is what CloseRequest found or did.
type Closed struct {
	// Progress is the error that stopped a Pending call, kept for the
	// caller's log; nil otherwise.
	Progress error
	// Run is the request's run: the closure, or the answer's run (or
	// another type's, ADR 0030) that came first.
	Run store.Run
	// Closure reports that Run is a closure (IsClosure).
	Closure bool
	// Made reports that this call created it.
	Made bool
	// Pending reports that the closure exists, so the request is closed,
	// but it is not ended yet; the sweep (UnfinishedClosures) ends it.
	Pending bool
}

// StatusReader is a store that computes a run's status itself, so a check
// of a run's open requests is one bounded response however long its
// record (ADR 0034, item 8); storehttp.Client is one.
type StatusReader interface {
	Status(ctx context.Context, run string) (RunStatus, error)
}

// ExpireRequest is CloseRequest with the cause expired (ADR 0034, item 8).
func ExpireRequest(ctx context.Context, s store.Store, req RequestRef, opts EndOptions) (Closed, error) {
	return CloseRequest(ctx, s, req, store.CancelExpired, opts)
}

// CloseRequest closes an open request without an answer (ADR 0034, item 8):
// it makes the request's closure run, records its cancel request and ends
// it with EndCancelled. It needs the control plane's authority, on the
// host's own store.
//
// It checks before it writes: the cause must be valid, and unless a run
// already exists for the request's ID, the request must be open, listed by
// its asking run's status on the request's instance; otherwise it returns
// an error wrapping store.ErrInvalid (or the read's), with nothing written.
// A run already there is returned: an answer's run unchanged (Closure
// false), a closure ended if it was not, with the cause its payload
// records. store.ErrInstanceBusy from CreateRun leaves the request open,
// to try again.
//
// Once the closure is known to exist, every exit returns it with no error;
// what did not finish leaves Closed.Pending and Progress. Only an error
// from CreateRun that leaves its result unknown is indeterminate, and the
// caller reads again.
func CloseRequest(ctx context.Context, s store.Store, req RequestRef, cause store.CancelCause, opts EndOptions) (Closed, error) {
	if !cause.Valid() {
		return Closed{}, fmt.Errorf("agent: close request %q: cause %q: %w", req.ID, cause, store.ErrInvalid)
	}
	asking, ok := requestRun(req.ID)
	if !ok || req.Instance == "" {
		return Closed{}, fmt.Errorf("agent: close request %q: not a request ID on an instance: %w", req.ID, store.ErrInvalid)
	}
	// EndCancelled's own refusal, checked before anything is written: a
	// closure, once made, closes the request whatever follows.
	if err := checkOwner(opts.Owner); err != nil {
		return Closed{}, refuse("close request %q: %v", req.ID, err)
	}
	if run, ok, err := s.RunByTrigger(ctx, req.Instance, req.ID); err != nil {
		return Closed{}, fmt.Errorf("agent: close request %q: %w", req.ID, err)
	} else if ok {
		return finishClosure(ctx, s, &run, false, opts), nil
	}
	if err := checkOpen(ctx, s, req, asking); err != nil {
		// Not listed: a run may have been made for it since the first
		// look, so the trigger is read again before refusing.
		run, ok, rerr := s.RunByTrigger(ctx, req.Instance, req.ID)
		switch {
		case rerr != nil:
			return Closed{}, fmt.Errorf("agent: close request %q: %w", req.ID, rerr)
		case ok:
			return finishClosure(ctx, s, &run, false, opts), nil
		}
		return Closed{}, err
	}
	id, err := closureID()
	if err != nil {
		return Closed{}, err
	}
	want, err := NewClosureRun(req, cause, time.Now(), id)
	if err != nil {
		return Closed{}, err
	}
	run, created, err := s.CreateRun(ctx, want)
	if err != nil {
		return Closed{}, fmt.Errorf("agent: close request %q: %w", req.ID, err)
	}
	return finishClosure(ctx, s, &run, created, opts), nil
}

// checkOpen checks that the asking run is on the request's instance and its
// status lists exactly the request among its open ones.
func checkOpen(ctx context.Context, s store.Store, req RequestRef, asking string) error {
	var st RunStatus
	var err error
	if sr, ok := s.(StatusReader); ok {
		st, err = sr.Status(ctx, asking)
	} else {
		st, err = Status(ctx, s, asking)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("agent: close request %q: no asking run: %w", req.ID, store.ErrInvalid)
	case err != nil:
		return fmt.Errorf("agent: close request %q: %w", req.ID, err)
	case st.Instance != req.Instance:
		return fmt.Errorf("agent: close request %q: its run is not on instance %q: %w", req.ID, req.Instance, store.ErrInvalid)
	case !slices.ContainsFunc(st.Requests, func(r RequestStatus) bool { return r.ID == req.ID }):
		return fmt.Errorf("agent: close request %q: not an open request: %w", req.ID, store.ErrInvalid)
	}
	return nil
}

// finishClosure returns the request's run, ending it first if it is a
// closure not yet ended.
func finishClosure(ctx context.Context, s store.Store, run *store.Run, made bool, opts EndOptions) Closed {
	if _, ok := closureOf(run); !ok {
		return Closed{Run: *run}
	}
	out := Closed{Run: *run, Closure: true, Made: made}
	if run.Status.Terminal() {
		return out
	}
	ended, err := EndCancelled(ctx, s, run.ID, opts)
	if ended.Run.ID != "" {
		out.Run = ended.Run
	}
	switch {
	case err != nil:
		out.Pending, out.Progress = true, err
	case ended.Pending:
		out.Pending, out.Progress = true, ended.Progress
	}
	return out
}

// closureID draws a closure run's ID.
func closureID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("agent: closure run ID: %w", err)
	}
	return "closure-" + hex.EncodeToString(b[:]), nil
}

// UnfinishedClosures lists an instance's closure runs that are not yet
// ended (ADR 0034, item 8), for a host's sweep to pass to EndCancelled.
func UnfinishedClosures(ctx context.Context, r store.Reader, instance string) ([]store.Run, error) {
	var out []store.Run
	q := store.RunQuery{Status: []store.Status{store.StatusRunnable}}
	for {
		runs, more, err := r.Runs(ctx, instance, q)
		if err != nil {
			return nil, fmt.Errorf("agent: unfinished closures of instance %q: %w", instance, err)
		}
		for i := range runs {
			if _, ok := closureOf(&runs[i]); ok {
				out = append(out, runs[i])
			}
		}
		if !more || len(runs) == 0 {
			return out, nil
		}
		q.After = runs[len(runs)-1].ID
	}
}

// UnfinishedClosuresAll lists the store's closure runs that are not yet
// ended, across instances (ADR 0034, item 8): every one, leased or not,
// from a store.RunLister; otherwise those Reader.Claimable returns, which
// an unfinished closure is once its caller's lease is gone. It is for a
// host on its own store: over the wire, Claimable is one response of every
// ready run, which a busy store can push past the client's cap, so a host
// there sweeps the instances it closes requests on with
// UnfinishedClosures instead.
func UnfinishedClosuresAll(ctx context.Context, r store.Reader) ([]store.Run, error) {
	var ids []string
	if l, ok := r.(store.RunLister); ok {
		all, err := l.RunIDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("agent: unfinished closures: %w", err)
		}
		ids = all
	} else {
		ready, err := r.Claimable(ctx)
		if err != nil {
			return nil, fmt.Errorf("agent: unfinished closures: %w", err)
		}
		for _, c := range ready {
			ids = append(ids, c.Run)
		}
	}
	var out []store.Run
	for _, id := range ids {
		run, err := r.Run(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("agent: unfinished closures: %w", err)
		}
		if _, ok := closureOf(&run); ok && !run.Status.Terminal() {
			out = append(out, run)
		}
	}
	return out, nil
}

// RequestDisposition is what has become of a request (ADR 0034, item 14).
type RequestDisposition string

// The four dispositions.
const (
	// RequestPending: no run exists for the request's ID; it is open.
	RequestPending RequestDisposition = "open"
	// RequestAnswered: the request's handler's run, the answer's.
	RequestAnswered RequestDisposition = "answered"
	// RequestClosed: a closure run (IsClosure); its cause, once it has
	// ended, is the run's reason.
	RequestClosed RequestDisposition = "closed"
	// RequestTaken: a run of another type was made under the request's
	// ID: not open, not answerable, and neither answered nor closed.
	RequestTaken RequestDisposition = "taken"
)

// RequestRun is a request's disposition and the run that decided it, if
// any.
type RequestRun struct {
	// Closure is a closed request's closure payload.
	Closure     *RequestClosure
	Disposition RequestDisposition
	// Run is the run for the request's ID; zero when it is open.
	Run store.Run
}

// RequestState classifies a request by the run for its ID (ADR 0034, item
// 14): none, its handler's, a closure, or another's.
func RequestState(ctx context.Context, r store.Reader, req *Request) (RequestRun, error) {
	run, ok, err := r.RunByTrigger(ctx, req.Instance, req.ID)
	switch {
	case err != nil:
		return RequestRun{}, fmt.Errorf("agent: request %q: %w", req.ID, err)
	case !ok:
		return RequestRun{Disposition: RequestPending}, nil
	}
	if c, ok := closureOf(&run); ok {
		return RequestRun{Run: run, Disposition: RequestClosed, Closure: &c}, nil
	}
	// A run that names the reserved type but is not a closure is taken,
	// even where a request names that type as its handler (ADR 0034,
	// item 14).
	if run.AgentType != ClosureType && run.AgentType == req.Handler {
		return RequestRun{Run: run, Disposition: RequestAnswered}, nil
	}
	return RequestRun{Run: run, Disposition: RequestTaken}, nil
}
