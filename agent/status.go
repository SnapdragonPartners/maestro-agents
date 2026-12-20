package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// Phase is a run's derived phase (ADR 0024, item 7): a closed set, part of
// the external contract, so a new phase is a contract change.
type Phase string

// The phases of a run.
const (
	// PhaseQueued is a runnable run on an instance with no live lease.
	PhaseQueued Phase = "queued"
	// PhaseRunning is a runnable run on an instance with a live lease.
	PhaseRunning Phase = "running"
	// PhaseWaiting is a run waiting for input (STM-8, not built: no run
	// is stored waiting yet).
	PhaseWaiting Phase = "waiting"
	// PhaseStopping is a run with a cancel request that is not yet
	// terminal.
	PhaseStopping Phase = "stopping"
	// PhaseSucceeded, PhaseFailed and PhaseCancelled are the terminal
	// statuses, each with RUN-3's reason.
	PhaseSucceeded Phase = "succeeded"
	PhaseFailed    Phase = "failed"
	PhaseCancelled Phase = "cancelled"
)

// RunStatus is a run's status, derived from its run record, its cancel
// request, its instance's ownership record, its checkpoint and its
// execution record, and never stored (ADR 0024, item 7; docs/contract.md
// section 2). It is a snapshot assembled from several reads, not one
// transaction: a run that ends while it is read may show its new phase with
// its progress from just before.
type RunStatus struct {
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// LastActivity is the commit time of the run's latest execution-record
	// entry, or the run record's latest change if that is later.
	LastActivity time.Time `json:"last_activity"`
	// CancelRequested is the run's cancel request, nil if it has none.
	CancelRequested *store.CancelRequest `json:"cancel_requested"`
	// State is the current state of a run that is not terminal, nil
	// before its start is committed and once it is terminal.
	State *StateStatus `json:"state"`
	// Budgets are the run's budgets and what it has consumed of them, nil
	// before its start is committed.
	Budgets *BudgetUse `json:"budgets"`
	Run     string     `json:"run"`
	// Instance, AgentType and AgentVersion are the run record's.
	Instance     string `json:"instance"`
	AgentType    string `json:"agent_type"`
	AgentVersion string `json:"agent_version"`
	Phase        Phase  `json:"phase"`
	// Reason is a terminal run's RUN-3 reason, empty otherwise.
	Reason store.Reason `json:"reason"`
	// Requests are the run's open requests (ADR 0024 item 11, ADR 0030),
	// in record order: those no handler's run answers yet.
	Requests []RequestStatus `json:"requests"`
	// Artifacts are the run's published artifacts (ADR 0024 item 10, ADR
	// 0029), in publication order.
	Artifacts []ArtifactStatus `json:"artifacts"`
	// Step is the step of the run's latest execution-record entry; 0 for a
	// terminal run whose record has no run_started (ended by EndCancelled
	// before it started, ADR 0034 item 12), whatever an interrupted
	// activation's entries say.
	Step uint64 `json:"step"`
}

// StateStatus names a run's current state and its kind, as the manifest
// lists it: StateKindCode, StateKindModel or StateKindTerminal (a run
// checkpointed in a terminal state that an interrupted activation did not
// end). Kind is empty only for a run checkpointed before kinds were
// recorded.
type StateStatus struct {
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"`
}

// BudgetUse is a run's budgets (ADR 0009) and what it has consumed of
// them. A zero limit sets none, and is left out; Deadline is nil when the
// run has none. Cost budgets are not built (MVP.md, BUD-1) and not shown.
type BudgetUse struct {
	Deadline   *time.Time `json:"deadline"`
	Tokens     CountUse   `json:"tokens"`
	Turns      CountUse   `json:"turns"`
	ActiveTime TimeUse    `json:"active_time"`
}

// CountUse is a counted budget's consumption and limit.
type CountUse struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit,omitempty"`
	// Estimated marks an estimated token budget (TokenBudget.Estimated):
	// admitted on an estimate, its used may pass its limit by one
	// attempt's error.
	Estimated bool `json:"estimated,omitempty"`
}

// TimeUse is a time budget's consumption and limit. In JSON each is a Go
// duration string ("2m10s"), and a zero limit is left out.
type TimeUse struct {
	Used  time.Duration
	Limit time.Duration
}

type timeUseJSON struct {
	Used  string `json:"used"`
	Limit string `json:"limit,omitempty"`
}

// MarshalJSON writes the durations as strings.
func (u TimeUse) MarshalJSON() ([]byte, error) {
	j := timeUseJSON{Used: u.Used.String()}
	if u.Limit != 0 {
		j.Limit = u.Limit.String()
	}
	return json.Marshal(j) //nolint:wrapcheck // strings cannot fail to encode
}

// UnmarshalJSON reads the durations MarshalJSON writes.
func (u *TimeUse) UnmarshalJSON(data []byte) error {
	var j timeUseJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err //nolint:wrapcheck // the decoder adds its context
	}
	var out TimeUse
	var err error
	if out.Used, err = time.ParseDuration(j.Used); err != nil {
		return fmt.Errorf("agent: active time used: %w", err)
	}
	if j.Limit != "" {
		if out.Limit, err = time.ParseDuration(j.Limit); err != nil {
			return fmt.Errorf("agent: active time limit: %w", err)
		}
	}
	*u = out
	return nil
}

// RequestStatus is a request as a status lists it (ADR 0024 item 11, ADR
// 0030); FindRequest reads the whole request by its ID.
type RequestStatus struct {
	// ExpiresAt is the request's deadline, zero for none (ADR 0034, item
	// 4).
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Handler   string    `json:"handler"`
	// Reason is the request's reason code, empty for none (ADR 0034,
	// item 2); the agent type's manifest describes it.
	Reason string `json:"reason,omitempty"`
}

// ArtifactStatus is a published artifact as a status lists it (ADR 0024
// item 10, ADR 0029). Its content is read with the run's instance
// (Reader.Artifact, or store.ArtifactOpener to stream it).
type ArtifactStatus struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// Status derives a run's status (ADR 0024, item 7). Its work is bounded by
// the run, never by its instance's history: for a run that is not
// terminal, the instance's latest checkpoint, if it is the run's, and the
// entries from the one it covers; for a terminal run, or one with no
// checkpoint yet, the run's execution record. A run the reader does not
// have returns store.ErrNotFound.
func Status(ctx context.Context, r store.Reader, runID string) (RunStatus, error) {
	run, err := r.Run(ctx, runID)
	if err != nil {
		return RunStatus{}, fmt.Errorf("agent: status of run %q: %w", runID, err)
	}
	return runStatus(ctx, r, &run)
}

func runStatus(ctx context.Context, r store.Reader, run *store.Run) (RunStatus, error) {
	st := RunStatus{
		Run: run.ID, Instance: run.Instance, AgentType: run.AgentType, AgentVersion: run.AgentVersion,
		CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt, LastActivity: run.UpdatedAt,
		Requests: []RequestStatus{}, Artifacts: []ArtifactStatus{},
	}
	req, ok, err := r.CancelRequest(ctx, run.ID)
	if err != nil {
		return RunStatus{}, fmt.Errorf("agent: status of run %q: %w", run.ID, err)
	}
	if ok {
		st.CancelRequested = &req
	}
	switch {
	case run.Status.Terminal():
		st.Phase, st.Reason = Phase(run.Status), run.Reason
	case ok:
		st.Phase = PhaseStopping
	case run.Status == store.StatusWaiting:
		st.Phase = PhaseWaiting
	default:
		own, err := r.Ownership(ctx, run.Instance)
		if err != nil {
			return RunStatus{}, fmt.Errorf("agent: status of run %q: %w", run.ID, err)
		}
		st.Phase = PhaseQueued
		if own.Live(own.AsOf) {
			st.Phase = PhaseRunning
		}
	}
	if err := progress(ctx, r, run, &st); err != nil {
		return RunStatus{}, fmt.Errorf("agent: status of run %q: %w", run.ID, err)
	}
	return st, nil
}

// progress fills a status's state, step, budgets and last activity.
func progress(ctx context.Context, r store.Reader, run *store.Run, st *RunStatus) error {
	var cs *checkpointState
	var covered uint64
	if !run.Status.Terminal() {
		var err error
		if cs, covered, err = ownCheckpoint(ctx, r, run); err != nil {
			return err
		}
	}
	// Read from the entry the checkpoint covers, for its time and step.
	after := uint64(0)
	if covered > 0 {
		after = covered - 1
	}
	f := newStatusFold(cs, covered, st)
	if err := scanEntries(ctx, r, run.ID, after, f.add); err != nil {
		return err
	}
	if err := openRequests(ctx, r, run, f.requests, st); err != nil {
		return err
	}
	// A terminal run whose whole record holds no run_started never
	// started, whatever an interrupted activation's entries say: it took
	// no step (ADR 0034, item 12).
	if run.Status.Terminal() && !f.sawStart {
		st.Step = 0
	}
	var used Consumption
	limits := f.started
	switch {
	case cs != nil:
		st.State = &StateStatus{Name: cs.State, Kind: cs.StateKind}
		limits = &budgetsAt{budgets: cs.Budgets}
		used = f.consumed()
	case run.Status.Terminal() && len(run.Consumed) > 0:
		if err := json.Unmarshal(run.Consumed, &used); err != nil {
			return fmt.Errorf("decode consumption: %w", err)
		}
	}
	if limits != nil {
		st.Budgets = budgetStatus(limits.budgets, &used)
	}
	return nil
}

// budgetsAt holds the budgets a run's start recorded, nil if it set none.
type budgetsAt struct {
	budgets *Budgets
}

// ownCheckpoint returns the instance's latest checkpoint and the entry it
// covers, if it is the run's in the format this version reads.
func ownCheckpoint(ctx context.Context, r store.Reader, run *store.Run) (*checkpointState, uint64, error) {
	cp, ok, err := r.LatestCheckpoint(ctx, run.Instance)
	if err != nil {
		return nil, 0, err //nolint:wrapcheck // the caller adds its context
	}
	if !ok || cp.Scope != (store.Scope{Kind: store.ScopeRun, ID: run.ID}) || cp.Format != checkpointFormat {
		return nil, 0, nil
	}
	var s checkpointState
	if err := json.Unmarshal(cp.State, &s); err != nil {
		return nil, 0, fmt.Errorf("decode checkpoint %d: %w", cp.Seq, err)
	}
	return &s, cp.RecordSeq, nil
}

// statusFold takes what a status shows from a record's entries, one at a
// time, so a status never holds a record, whatever its entries carry.
type statusFold struct {
	st *RunStatus
	cs *checkpointState
	// started is the budgets of the run_started entry, nil if it was not
	// among those read.
	started *budgetsAt
	// tail charges used as recovery charges the entries past the
	// checkpoint (ADR 0009), and base is the checkpoint's consumption.
	tail *tailFold
	used *Consumption
	// requests are the run's, open or not (ADR 0030): the checkpoint's,
	// then the entries'.
	requests []RequestStatus
	base     Consumption
	covered  uint64
	refused  bool
	// sawStart reports a run_started entry among those read.
	sawStart bool
}

// newStatusFold starts from the run's checkpoint, which holds what the
// entries up to the one it covers added; nil when the whole record is read.
func newStatusFold(cs *checkpointState, covered uint64, st *RunStatus) *statusFold {
	f := &statusFold{st: st, cs: cs, covered: covered}
	if cs == nil {
		return f
	}
	st.Artifacts = append(st.Artifacts, cs.Published...)
	f.requests = append(f.requests, cs.Requests...)
	if cs.Consumed != nil {
		f.base = cs.Consumed.clone()
	}
	used := f.base.clone()
	f.used = &used
	f.tail = &tailFold{used: f.used}
	return f
}

func (f *statusFold) add(e store.Entry) error { //nolint:gocritic // hugeParam: store.RecordScanner's signature
	f.st.Step = max(f.st.Step, e.Step)
	if e.At.After(f.st.LastActivity) {
		f.st.LastActivity = e.At
	}
	if e.Kind == EntryRunStarted {
		var rs RunStarted
		if err := decode(&e, &rs); err != nil {
			return fmt.Errorf("entry %d: %w", e.Seq, err)
		}
		f.started = &budgetsAt{budgets: rs.Budgets}
		f.sawStart = true
	}
	if f.cs != nil && e.Seq <= f.covered {
		return nil
	}
	if f.tail != nil && !f.refused {
		f.refused = f.tail.add(&e) != nil
	}
	switch e.Kind {
	case EntryArtifactPublished:
		var p ArtifactPublished
		if err := decode(&e, &p); err != nil {
			return fmt.Errorf("entry %d: %w", e.Seq, err)
		}
		f.st.Artifacts = append(f.st.Artifacts, p.status())
	case EntryRequestOpened:
		req, err := entryRequest(&e)
		if err != nil {
			return err
		}
		f.requests = append(f.requests, req.status())
	}
	return nil
}

// consumed is the run's consumption as of its latest entry. A tail the fold
// refused (the run ended between the reads, or a record this version cannot
// read) leaves the checkpoint's.
func (f *statusFold) consumed() Consumption {
	if f.refused {
		return f.base
	}
	f.tail.interrupt()
	return *f.used
}

// openRequests lists those of a run's requests with no handler's run.
func openRequests(ctx context.Context, r store.Reader, run *store.Run, all []RequestStatus, st *RunStatus) error {
	for _, rs := range all {
		_, answered, err := r.RunByTrigger(ctx, run.Instance, rs.ID)
		if err != nil {
			return err //nolint:wrapcheck // the caller adds its context
		}
		if !answered {
			st.Requests = append(st.Requests, rs)
		}
	}
	return nil
}

func budgetStatus(b *Budgets, used *Consumption) *BudgetUse {
	var limits Budgets
	if b != nil {
		limits = *b
	}
	out := &BudgetUse{
		Tokens:     CountUse{Used: used.Tokens, Limit: limits.Tokens.Limit, Estimated: limits.Tokens.Estimated},
		Turns:      CountUse{Used: int64(used.Turns), Limit: int64(limits.Turns)},
		ActiveTime: TimeUse{Used: used.ActiveTime, Limit: limits.ActiveTime},
	}
	if !limits.Deadline.IsZero() {
		d := limits.Deadline
		out.Deadline = &d
	}
	return out
}

// InstanceReport is an instance's status, as InstanceStatus derives it, for agents that run continuously
// (ADR 0024, item 7; docs/contract.md section 2).
type InstanceReport struct {
	// Active is the status of the instance's run that is not terminal,
	// nil if it has none.
	Active *RunStatus `json:"active"`
	// LastSucceeded and LastFailed are the instance's newest succeeded and
	// failed runs, nil if it has none. A cancelled run is neither.
	LastSucceeded *RunSummary `json:"last_succeeded"`
	LastFailed    *RunSummary `json:"last_failed"`
	// Queued are the instance's queued triggers.
	Queued   QueuedTriggers `json:"queued"`
	Instance string         `json:"instance"`
	// Requests are the open requests of the instance's newest runs (ADR
	// 0030): one page of Reader.Runs, newest first, at the store's
	// default page size, each run's in record order. It is bounded by
	// that page, never the instance's history: RequestsTruncated reports
	// that older runs were not read, and OpenRequests walks them all.
	Requests          []RequestStatus `json:"requests"`
	RequestsTruncated bool            `json:"requests_truncated"`
}

// RunSummary is a finished run as an instance's status names it: its ID,
// when it ended (the run record's last change) and its reason.
type RunSummary struct {
	At     time.Time    `json:"at"`
	Run    string       `json:"run"`
	Reason store.Reason `json:"reason"`
}

// QueuedTriggers counts an instance's queued triggers and gives the oldest
// one's enqueue time, nil when none is queued.
type QueuedTriggers struct {
	Oldest *time.Time `json:"oldest"`
	Count  int        `json:"count"`
}

// InstanceStatus derives an instance's status (ADR 0024, item 7): its
// active run's status, its last succeeded and last failed runs (each one
// newest-first, filtered query of Reader.Runs), the open requests of its
// newest runs (ADR 0030) and its queued triggers.
// An instance the reader has no records of has an empty status.
func InstanceStatus(ctx context.Context, r store.Reader, instance string) (InstanceReport, error) {
	out := InstanceReport{Instance: instance, Requests: []RequestStatus{}}
	wrap := func(err error) error { return fmt.Errorf("agent: status of instance %q: %w", instance, err) }
	run, ok, err := r.ActiveRun(ctx, instance)
	if err != nil {
		return InstanceReport{}, wrap(err)
	}
	if ok {
		st, serr := runStatus(ctx, r, &run)
		if serr != nil {
			return InstanceReport{}, wrap(serr)
		}
		out.Active = &st
	}
	for _, last := range []struct {
		dst    **RunSummary
		status store.Status
	}{{&out.LastSucceeded, store.StatusSucceeded}, {&out.LastFailed, store.StatusFailed}} {
		runs, _, rerr := r.Runs(ctx, instance, store.RunQuery{Status: []store.Status{last.status}, Newest: true, Limit: 1})
		if rerr != nil {
			return InstanceReport{}, wrap(rerr)
		}
		if len(runs) > 0 {
			*last.dst = &RunSummary{Run: runs[0].ID, At: runs[0].UpdatedAt, Reason: runs[0].Reason}
		}
	}
	if err = instanceRequests(ctx, r, instance, &out); err != nil {
		return InstanceReport{}, wrap(err)
	}
	tr, err := r.Triggers(ctx, instance)
	if err != nil {
		return InstanceReport{}, wrap(err)
	}
	out.Queued.Count = len(tr)
	if len(tr) > 0 {
		t := tr[0].EnqueuedAt
		out.Queued.Oldest = &t
	}
	return out, nil
}

// instanceRequests lists the open requests of the instance's newest page
// of runs (ADR 0030): the active run's from its status, every other run's
// from its record.
func instanceRequests(ctx context.Context, r store.Reader, instance string, out *InstanceReport) error {
	runs, more, err := r.Runs(ctx, instance, store.RunQuery{Newest: true})
	if err != nil {
		return err //nolint:wrapcheck // the caller adds its context
	}
	out.RequestsTruncated = more
	for i := range runs {
		if out.Active != nil && runs[i].ID == out.Active.Run {
			out.Requests = append(out.Requests, out.Active.Requests...)
			continue
		}
		reqs, err := RunRequests(ctx, r, runs[i].ID)
		if err != nil {
			return err
		}
		for j := range reqs {
			open, err := RequestOpen(ctx, r, &reqs[j])
			if err != nil {
				return err
			}
			if open {
				out.Requests = append(out.Requests, reqs[j].status())
			}
		}
	}
	return nil
}
