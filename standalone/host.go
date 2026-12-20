package standalone

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The claim's lease and its heartbeat (ADR 0017, item 14).
const (
	leaseDuration     = time.Minute
	heartbeatInterval = 20 * time.Second
)

// errHeartbeatLost is the cause with which a heartbeat that finds its
// ownership gone cancels its activation (ADR 0017, item 18). It is a
// shutdown cause to the controller, whose next commit then fails.
var errHeartbeatLost = errors.New("standalone: ownership lost at heartbeat")

// errAnotherConfiguration refuses an input whose run belongs to another
// agent type (ADR 0017, item 9).
var errAnotherConfiguration = errors.New("the store serves another configuration")

// host is one run command's state.
type host struct {
	st store.Store
	// cfg is ADR 0017's host's configuration; nil for the app host,
	// whose agents are agents.
	cfg *Config
	// agents are the app host's agents by name (ADR 0032); nil for ADR
	// 0017's host, whose one agent, one, agentOf builds from cfg.
	agents map[string]*agentConf
	one    *agentConf
	// slots is the app host's admission (ADR 0032, item 4); nil for ADR
	// 0017's host.
	slots admission
	// sink is the app host's Outputs copy (ADR 0032, item 11); nil for
	// ADR 0017's host.
	sink   *outputSink
	ctrl   *agent.Controller
	client *agent.ModelClient
	logger *slog.Logger
	now    func() time.Time
	// submitted holds the program's submitted agent types (ADR 0021).
	submitted map[string]bool
	// requests indexes the app host's open requests, and wake, holding one
	// pending wake, starts its watch's next pass at once (ADR 0032, items
	// 20 and 21); nil for ADR 0017's host.
	requests *requestIndex
	wake     chan struct{}
	// stops are the runs asked to stop by Stop and not yet seen ended
	// (ADR 0032, item 23).
	stops pendingStops
	// beats holds, by instance, the channel that makes its activation's
	// heartbeat beat at once (beatNow).
	beats sync.Map
	// locks serializes activations per instance in the process.
	locks instanceLocks
	// appPrincipal and appConcurrency are the app host's shared settings.
	appPrincipal string
	owner        string
	oneOnce      sync.Once
	// storeUnusable is set by a caller outside the watch that found the
	// store must be reopened, so the watch stops (ADR 0017, item 10).
	storeUnusable atomic.Bool
	// maxInput bounds an input file.
	maxInput       int64
	appConcurrency int
	// heartbeat is heartbeatInterval, shortened by tests.
	heartbeat time.Duration
}

func newOwnerID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("standalone-%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

// result is what became of one run: its outcome, or the error that left
// it without a confirmed one and the status reread after it.
type result struct {
	// Err is the activation's error, nil for a confirmed outcome.
	Err error
	// Status and Reason are the run's: the outcome's, or reread after an
	// error (empty if the reread failed).
	Reason   store.Reason
	Run      string
	Instance string
	Status   store.Status
	Outcome  agent.Outcome
	// Fatal marks a store that must be reopened (ADR 0017, item 10).
	Fatal bool
}

// interrupted reports whether the run was left unfinished.
func (r *result) interrupted() bool { return !r.Status.Terminal() }

// makeRun turns a trigger into its run (ADR 0017, item 12): enqueue the
// trigger, create the run, remove the trigger, each idempotent on the
// trigger's identity. A file trigger's run ID is its instance's; a
// submitted one's is its own (ADR 0021, item 2).
func (h *host) makeRun(ctx context.Context, t *store.Trigger, runID, agentType string) (store.Run, error) {
	if h.sink != nil {
		// Before the run exists, under the caller's instance lock (ADR
		// 0032, item 11): a crash between its commit and its copy loses
		// nothing.
		if err := h.sink.recordPending(runID, t.Instance); err != nil {
			return store.Run{}, err
		}
	}
	if _, err := h.st.EnqueueTrigger(ctx, *t); err != nil {
		return store.Run{}, fmt.Errorf("enqueue trigger: %w", err)
	}
	run, created, err := h.st.CreateRun(ctx, store.Run{
		ID: runID, Instance: t.Instance, AgentType: agentType,
		TriggerID: t.ID, TriggerKind: t.Kind, Trigger: t.Payload,
	})
	if err != nil {
		h.requests.unsure(t.ID) // it may have been made
		return store.Run{}, fmt.Errorf("create run: %w", err)
	}
	h.requests.answered(t.Instance, t.ID)
	// A request closed without an answer (ADR 0034, item 14) is known from
	// here, whatever the cleanup meets.
	closed := h.closureFor(&run, t.ID)
	if err := h.st.RemoveTrigger(ctx, t.Instance, t.ID); err != nil {
		if closed != nil {
			h.logger.Warn("standalone: cannot remove an answer's trigger after its request closed", "instance", t.Instance, "error_class", errorClass(err))
			return store.Run{}, closed
		}
		return store.Run{}, fmt.Errorf("remove trigger: %w", err)
	}
	if closed != nil {
		return store.Run{}, closed
	}
	if run.AgentType != agentType {
		return store.Run{}, fmt.Errorf("%w: run %s is agent type %q's, not %q's", errAnotherConfiguration, run.ID, run.AgentType, agentType)
	}
	if created {
		h.logger.Info("standalone: run created", "run", run.ID, "agent_type", agentType, "trigger_kind", t.Kind)
	}
	return run, nil
}

// makeFileRun makes an input file's run, of its agent's type.
func (h *host) makeFileRun(ctx context.Context, in *input, kind string, a *agentConf) (store.Run, error) {
	t := store.Trigger{Instance: in.instance, ID: in.id, Kind: kind, Payload: in.payload}
	return h.makeRun(ctx, &t, in.instance, a.agentType)
}

// activate claims a run's instance and activates the run (ADR 0017, items
// 14, 17 and 18). It always returns a result.
func (h *host) activate(ctx context.Context, run *store.Run) *result {
	return h.activateRun(ctx, run, true)
}

// activateRun is activate, copying a terminal run's publications into
// Outputs if copy is true; otherwise the next sweep copies them, one at a
// time (ADR 0032, item 11), as for an activation that took no slot (item
// 23).
func (h *host) activateRun(ctx context.Context, run *store.Run, copyOut bool) *result {
	dctx := context.WithoutCancel(ctx)
	a, ok := h.agentOf(run.Instance)
	if !ok || !h.serves(run.Instance, run.AgentType) {
		// Every caller checks serves first; this is the second check.
		return h.afterError(dctx, run, fmt.Errorf("%w: run %s", errAnotherConfiguration, run.ID), nil)
	}
	defer h.activating(ctx, run.ID)()
	own, err := h.st.Claim(dctx, run.Instance, h.owner, leaseDuration)
	if err != nil {
		return h.afterError(dctx, run, fmt.Errorf("claim: %w", err), nil)
	}
	fence := own.Fence()
	actx, cancel := context.WithCancelCause(ctx)
	// The heartbeat outlives the activation's context: a cancelled
	// activation still holds the claim until its final commit.
	life, stopBeat := context.WithCancel(context.WithoutCancel(ctx))
	beat := h.startHeartbeat(life, cancel, fence)
	in := agent.ActivationInput{
		Client:    h.client,
		Scope:     store.Scope{Kind: store.ScopeRun, ID: run.ID},
		Fence:     fence,
		Config:    a.config,
		Namespace: a.namespace,
		Principal: h.principal(),
		Inputs:    h.inputSources(run, a),
		Budgets:   a.budgets.budgets(h.now()),
	}
	if run.AgentType != a.agentType {
		// A submitted type's configuration is absent and its budgets its
		// manifest's defaults (ADR 0021, item 1).
		in.Config, in.Budgets = json.RawMessage("null"), agent.Budgets{}
	}
	out, err := h.ctrl.Activate(actx, in)
	cancel(nil)
	stopBeat()
	if fatal := <-beat; fatal != nil {
		// The store must be reopened: whatever the activation returned,
		// the host stops (ADR 0017, item 10).
		r := h.afterError(dctx, run, fatal, nil)
		r.Fatal = true
		return r
	}
	if err != nil {
		return h.afterError(dctx, run, err, &fence)
	}
	h.logger.Info("standalone: run activated", "run", run.ID, "status", out.Status, "reason", out.Reason.Code,
		"budget", out.Reason.Budget, "steps", out.Steps)
	if h.sink != nil && copyOut {
		h.sink.afterActivation(ctx, h, run, out.Status)
	}
	return &result{Run: run.ID, Instance: run.Instance, Outcome: out, Status: out.Status, Reason: out.Reason}
}

// afterError handles an activation without a confirmed outcome (ADR 0003,
// item 14): release the claim if still held, then reread the run.
func (h *host) afterError(ctx context.Context, run *store.Run, err error, fence *store.Fence) *result {
	r := &result{Run: run.ID, Instance: run.Instance, Err: err, Fatal: errors.Is(err, store.ErrUnusable)}
	h.logger.Error("standalone: activation has no confirmed outcome", "run", run.ID, "error_class", errorClass(err))
	if r.Fatal {
		return r
	}
	if fence != nil {
		if rerr := h.st.Release(ctx, *fence); rerr != nil && !errors.Is(rerr, store.ErrOwnership) {
			h.logger.Warn("standalone: release failed", "run", run.ID, "error_class", errorClass(rerr))
			r.Fatal = errors.Is(rerr, store.ErrUnusable)
		}
	}
	reread, rerr := h.st.Run(ctx, run.ID)
	if rerr != nil {
		h.logger.Warn("standalone: reread failed", "run", run.ID, "error_class", errorClass(rerr))
		r.Fatal = r.Fatal || errors.Is(rerr, store.ErrUnusable)
		return r
	}
	r.Status, r.Reason = reread.Status, reread.Reason
	return r
}

// startHeartbeat renews the claim's lease until ctx ends; the host ends
// it when the activation returns. A heartbeat that returns a cancel
// request cancels the activation with the request's cause (ADR 0024, item
// 6; beatNow makes it look at once, and again soon if that beat fails) and
// goes on renewing the lease until the activation's final commit.
// Its channel delivers one value when it has stopped: the
// store.ErrUnusable that stopped it, after cancelling the activation (ADR
// 0017, item 10), or nil.
func (h *host) startHeartbeat(ctx context.Context, cancel context.CancelCauseFunc, f store.Fence) <-chan error {
	done := make(chan error, 1)
	// Before the activation reads its run's cancel request: one recorded
	// after that read finds the channel here.
	now := make(chan struct{}, 1)
	h.beats.Store(f.Instance, now)
	go func() {
		var fatal error
		defer func() { done <- fatal }()
		defer h.beats.CompareAndDelete(f.Instance, now)
		t := time.NewTicker(h.heartbeat)
		defer t.Stop()
		requested := false
		for {
			urgent := false
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-now:
				urgent = true
			}
			_, req, err := h.st.Heartbeat(context.WithoutCancel(ctx), f, leaseDuration)
			switch {
			case err == nil && req != nil && !requested:
				requested = true
				h.cancelFor(req, f, cancel)
			case err == nil:
			case errors.Is(err, store.ErrOwnership):
				if h.releasedByUs(ctx, f) {
					return // the activation's final commit released the claim
				}
				h.logger.Error("standalone: ownership lost at heartbeat", "instance", f.Instance)
				cancel(errHeartbeatLost)
				return
			case errors.Is(err, store.ErrUnusable):
				h.logger.Error("standalone: the store must be reopened", "instance", f.Instance)
				fatal = fmt.Errorf("heartbeat: %w", err)
				cancel(fatal)
				return
			default:
				h.logger.Warn("standalone: heartbeat failed", "instance", f.Instance, "error_class", errorClass(err))
				if urgent {
					// A beat for a stop: tried again soon, not at the
					// next tick (ADR 0032, item 23).
					time.AfterFunc(stopRecheck, func() { nudge(now) })
				}
			}
		}
	}()
	return done
}

// cancelFor cancels an activation for the cancel request its heartbeat
// found: it commits cancelled with the request's cause at its next safe
// point (ADR 0024, item 6; ADR 0017, item 18 as amended). A cause outside
// the four is the store breaking its contract: never a cancellation or a
// shutdown; the run's next activation ends with ErrStoreFailure.
func (h *host) cancelFor(req *store.CancelRequest, f store.Fence, cancel context.CancelCauseFunc) {
	cause := agent.CancelCause(req.Cause)
	if cause == nil {
		h.logger.Error("standalone: cancel request with an unknown cause; the store broke its contract",
			"instance", f.Instance, "run", req.Run)
		return
	}
	h.logger.Info("standalone: cancel requested", "instance", f.Instance, "run", req.Run, "cause", string(req.Cause))
	cancel(fmt.Errorf("cancel request: %w", cause))
}

// releasedByUs reports whether the instance has no owner at the fence's
// epoch: the activation's final commit released it, racing the heartbeat
// (ADR 0003, item 10). A claim by anyone else moves the epoch.
func (h *host) releasedByUs(ctx context.Context, f store.Fence) bool {
	own, err := h.st.Ownership(context.WithoutCancel(ctx), f.Instance)
	return err == nil && own.Owner == "" && own.Epoch == f.Epoch
}

// errorClassOther is the class of an error no other class names.
const errorClassOther = "other"

// errorClass names an error's class for a log line, never its text, which
// can quote content (ADR 0016, item 10).
func errorClass(err error) string {
	for _, c := range []struct {
		err  error
		name string
	}{
		{errAnotherConfiguration, "another_configuration"},
		{agent.ErrOwnershipLost, "ownership_lost"},
		{agent.ErrNotActivatable, "not_activatable"},
		{store.ErrUnusable, "store_unusable"},
		{agent.ErrStoreFailure, "store_failure"},
		{store.ErrOwnership, "ownership"},
		{store.ErrNotClaimable, "not_claimable"},
		{store.ErrNotFound, "not_found"},
		{store.ErrInvalid, "invalid"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "deadline_exceeded"},
	} {
		if errors.Is(err, c.err) {
			return c.name
		}
	}
	return errorClassOther
}
