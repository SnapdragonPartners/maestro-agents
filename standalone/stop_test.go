package standalone

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// A run at work is told to stop at once, not at its next heartbeat, and
// ends for the operator's reason; asking again changes nothing.
func TestStopRunningRun(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	p.heartbeat = time.Hour
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("100ms")))
	ws := openWS(t, p, dir)
	defer runWS(t, ws)()
	writeFile(t, filepath.Join(dir, "a/Inbox/1.txt"), "block")
	run := <-w.started
	if st, err := ws.Stop(ctx, run); err != nil || st != (Stopped{Run: run}) {
		t.Fatalf("Stop = %+v, %v", st, err)
	}
	stopped := func() bool {
		st, err := ws.Status(ctx, run)
		return err == nil && st.Phase == agent.PhaseCancelled && st.Reason.Code == agent.ReasonOperator
	}
	eventually(t, "the run stopped", stopped)
	if st, err := ws.Stop(ctx, run); err != nil || !st.Ended || !stopped() {
		t.Fatalf("stopped again = %+v, %v", st, err)
	}
	// A file's run and its instance share an ID.
	eventually(t, "the activation over", func() bool { return !active(ws) })
	if _, ok := ws.h.beats.Load(run); ok {
		t.Fatal("the heartbeat left its channel")
	}
}

// A run nothing is executing is claimed at once and ends without a step,
// in a watch that would next look in an hour.
func TestStopQueuedRun(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	defer runWS(t, ws)()
	// Made behind the watch's back, after its first pass.
	eventually(t, "the watch at rest", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
	time.Sleep(100 * time.Millisecond)
	run := store.Run{ID: "a.x", Instance: "a.x", AgentType: "reader", TriggerID: "x", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if st, err := ws.Stop(ctx, run.ID); err != nil || st.Ended {
		t.Fatalf("Stop = %+v, %v", st, err)
	}
	eventually(t, "the run stopped", func() bool {
		st, err := ws.Status(ctx, run.ID)
		return err == nil && st.Phase == agent.PhaseCancelled && st.Reason.Code == agent.ReasonOperator
	})
	if len(w.started) != 0 {
		t.Fatal("the run took a step")
	}
}

// A stopped run does not wait behind a run that sorts before it for the
// one slot, which a run at work holds.
func TestStoppedRunIsClaimedFirst(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	cfg := wsConfig(askAgents("100ms"))
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, p, dir)
	defer runWS(t, ws)()
	writeFile(t, filepath.Join(dir, "a/Inbox/1.txt"), "block")
	first := <-w.started
	writeFile(t, filepath.Join(dir, "a/Inbox/2.txt"), "block too")
	var other string
	eventually(t, "the second run made", func() bool {
		runs, _, err := ws.Runs(ctx, "a", store.RunQuery{Newest: true, Limit: 1})
		if err != nil || len(runs) == 0 {
			return false
		}
		other = runs[0].ID
		return other != first
	})
	last := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, last); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{last.ID, first} {
		if _, err := ws.Stop(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if next := <-w.started; next != other {
		t.Fatalf("%s started, want %s", next, other)
	}
	// The other run has the one slot for good, so the stopped run had it
	// before.
	if st, err := ws.Status(ctx, last.ID); err != nil || st.Phase != agent.PhaseCancelled {
		t.Fatalf("the stopped run = %+v, %v", st, err)
	}
}

// A stopped run takes no slot: it ends while submissions hold every one,
// and the run beside it, which needs one, waits.
func TestStoppedRunTakesNoSlot(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	defer runWS(t, ws)()
	eventually(t, "the watch at rest", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
	for range cap(ws.h.slots) { // held, as submissions would
		if err := ws.h.slots.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a.y", "a.z"} {
		run := store.Run{ID: id, Instance: id, AgentType: "reader", TriggerID: id, TriggerKind: agent.TriggerFolder}
		if _, _, err := ws.h.st.CreateRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ws.Stop(ctx, "a.z"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, "a.z")
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	if run, err := ws.h.st.Run(ctx, "a.y"); err != nil || run.Status != store.StatusRunnable {
		t.Fatalf("the other run = %s, %v; want it waiting for a slot", run.Status, err)
	}
	for range cap(ws.h.slots) {
		ws.h.slots.release()
	}
	// The slots it took none of are all there.
	eventually(t, "the other run ended", func() bool {
		run, err := ws.h.st.Run(ctx, "a.y")
		return err == nil && run.Status.Terminal()
	})
	taken := 0
	eventually(t, "every slot free", func() bool {
		for taken < cap(ws.h.slots) && ws.h.slots.tryAcquire() {
			taken++
		}
		return taken == cap(ws.h.slots)
	})
}

// cancelStore fails the next cancel request, after recording it if lands.
type cancelStore struct {
	store.Store
	lands bool
}

func (s *cancelStore) RequestCancel(ctx context.Context, run string, cause store.CancelCause) (store.CancelRequest, bool, error) {
	if s.lands {
		_, _, _ = s.Store.RequestCancel(ctx, run, cause)
	}
	return store.CancelRequest{}, false, errors.New("the disk is gone")
}

// A run that has ended keeps its outcome, one the workspace does not serve
// is none of its runs, and a store that cannot say is reported so.
func TestStopRefusals(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt", "b/Inbox/2.txt")
	agents := askAgents("100ms")
	delete(agents, "b")
	writeWSConfig(t, dir, wsConfig(agents))
	ws := openWS(t, p, dir)
	ended, removed := runOfRequest(ids[0]), runOfRequest(ids[1])
	if st, err := ws.Stop(ctx, ended); err != nil || st != (Stopped{Run: ended, Ended: true}) {
		t.Fatalf("an ended run = %+v, %v", st, err)
	}
	if st, err := ws.Status(ctx, ended); err != nil || st.Phase != agent.PhaseSucceeded || st.CancelRequested != nil {
		t.Fatalf("its status = %+v, %v", st, err)
	}
	for _, id := range []string{"nope", "", removed} {
		if _, err := ws.Stop(ctx, id); !errors.Is(err, ErrNoRun) {
			t.Errorf("Stop(%q) = %v, want ErrNoRun", id, err)
		}
	}
	if _, ok, err := ws.h.st.CancelRequest(ctx, removed); err != nil || ok {
		t.Fatalf("a removed agent's run has a request: %v, %v", ok, err)
	}
	if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: "a.x", Instance: "a.x", AgentType: "reader", TriggerID: "x"}); err != nil {
		t.Fatal(err)
	}
	whole := ws.h.st
	ws.h.st = &cancelStore{Store: whole, lands: true}
	if _, err := ws.Stop(ctx, "a.x"); !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("an unsure store = %v", err)
	}
	ws.h.st = whole
	if st, err := ws.Stop(ctx, "a.x"); err != nil || st.Ended {
		t.Fatalf("asked again = %+v, %v", st, err)
	}
}
