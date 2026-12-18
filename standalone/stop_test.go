package standalone

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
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

// A watch whose every slot is at work still looks when a run is asked to
// stop, though it reads nothing otherwise.
func TestStopBesideFullWatch(t *testing.T) {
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
	busy := <-w.started
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // polls that find the watch full
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	if st, err := ws.Status(ctx, busy); err != nil || st.Phase != agent.PhaseRunning {
		t.Fatalf("the busy run = %+v, %v", st.Phase, err)
	}
}

// A stop that finds its run's instance held is not forgotten: the run ends
// once the instance is free, though the watch's one slot is still at work.
func TestStopWaitsOnlyForItsInstance(t *testing.T) {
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
	busy := <-w.started
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if err := ws.h.locks.lock(ctx, stopped.Instance); err != nil { // as a submission holds it
		t.Fatal(err)
	}
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // full polls while it is held
	if st, err := ws.Status(ctx, stopped.ID); err != nil || st.Phase != agent.PhaseStopping {
		t.Fatalf("the held run = %+v, %v", st.Phase, err)
	}
	ws.h.unlock(stopped.Instance)
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	if st, err := ws.Status(ctx, busy); err != nil || st.Phase != agent.PhaseRunning {
		t.Fatalf("the busy run = %+v, %v", st.Phase, err)
	}
}

// A stop whose first claim fails is tried again after the retry delay,
// though the watch's one slot is still at work.
func TestStopRetriedAfterAFailedClaim(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	cfg := wsConfig(askAgents("100ms"))
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, p, dir)
	faulty := &faultyStore{Store: ws.h.st}
	ws.h.st = faulty
	defer runWS(t, ws)()
	writeFile(t, filepath.Join(dir, "a/Inbox/1.txt"), "block")
	busy := <-w.started
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	faulty.mu.Lock()
	faulty.claimFailures = 1
	faulty.mu.Unlock()
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	faulty.mu.Lock()
	claims := faulty.claims
	faulty.mu.Unlock()
	if st, err := ws.Status(ctx, busy); err != nil || st.Phase != agent.PhaseRunning || claims < 3 {
		t.Fatalf("the busy run = %+v, %v, after %d claims", st.Phase, err, claims)
	}
}

// cancelReadStore fails reads of cancel requests while failing is set.
type cancelReadStore struct {
	store.Store
	failing atomic.Bool
}

func (s *cancelReadStore) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	if s.failing.Load() {
		return store.CancelRequest{}, false, errors.New("the disk is busy")
	}
	return s.Store.CancelRequest(ctx, run) //nolint:wrapcheck // a test double
}

// A stop the watch could not read is looked for again, though the watch's
// one slot is at work.
func TestStopAfterAFailedRead(t *testing.T) {
	ctx := context.Background()
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	cfg := wsConfig(askAgents("100ms"))
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, p, dir)
	reads := &cancelReadStore{Store: ws.h.st}
	ws.h.st = reads
	defer runWS(t, ws)()
	writeFile(t, filepath.Join(dir, "a/Inbox/1.txt"), "block")
	busy := <-w.started
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	reads.failing.Store(true)
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // passes that cannot read it
	reads.failing.Store(false)
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	if st, err := ws.Status(ctx, busy); err != nil || st.Phase != agent.PhaseRunning {
		t.Fatalf("the busy run = %+v, %v", st.Phase, err)
	}
}

// The same under an hourly poll with nothing at work: nothing else would
// wake the watch.
func TestStopAfterFailedReadsUnderAnHourlyPoll(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	reads := &cancelReadStore{Store: ws.h.st}
	ws.h.st = reads
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	// Every slot held, as submissions would, so only a stop can start it.
	for range cap(ws.h.slots) {
		if err := ws.h.slots.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reads.failing.Store(true)
	defer runWS(t, ws)()
	time.Sleep(300 * time.Millisecond) // the first passes cannot read it
	reads.failing.Store(false)
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	eventually(t, "the stop forgotten", func() bool { return len(ws.h.stops.list()) == 0 })
	for range cap(ws.h.slots) {
		ws.h.slots.release()
	}
}

// A stop recorded before the process started is carried out though the
// first reads of it fail, under an hourly poll with every slot held.
func TestStopRecordedBeforeAStart(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	reads := &cancelReadStore{Store: ws.h.st}
	ws.h.st = reads
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	// Recorded as a process that stopped before carrying it out left it.
	if _, _, err := ws.h.st.RequestCancel(ctx, stopped.ID, store.CancelOperator); err != nil {
		t.Fatal(err)
	}
	for range cap(ws.h.slots) {
		if err := ws.h.slots.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reads.failing.Store(true)
	defer runWS(t, ws)()
	// Unread, it is kept as a stop, wherever it goes meanwhile.
	eventually(t, "the unread run kept", func() bool { return slices.Contains(ws.h.stops.list(), stopped.ID) })
	time.Sleep(300 * time.Millisecond)
	reads.failing.Store(false)
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
	for range cap(ws.h.slots) {
		ws.h.slots.release()
	}
}

// A removed agent's stopped run is left alone: no pending stop for it, so
// the watch does not look every second.
func TestStopOfARemovedAgentsRun(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	run := store.Run{ID: "b.z", Instance: "b.z", AgentType: "other", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Stop(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	agents := askAgents("1h")
	delete(agents, "b")
	writeWSConfig(t, dir, wsConfig(agents))
	ws = openWS(t, p, dir)
	defer runWS(t, ws)()
	time.Sleep(2500 * time.Millisecond) // two rechecks, were there any
	if n := len(ws.h.stops.list()); n != 0 {
		t.Fatalf("%d pending stops for a run not served", n)
	}
	if st, err := ws.h.st.Run(ctx, run.ID); err != nil || st.Status != store.StatusRunnable {
		t.Fatalf("the removed agent's run = %s, %v; want it left alone", st.Status, err)
	}
}

// A read that found no request never forgets a stop recorded since; it
// forgets only a run kept because its request was unread.
func TestPendingStops(t *testing.T) {
	var p pendingStops
	p.add("stopped")
	p.dropUnread("stopped") // a read that began before the stop
	p.addUnread("unread")
	p.addUnread("stopped") // a later failed read
	if got := p.list(); !slices.Equal(got, []string{"stopped", "unread"}) {
		t.Fatalf("pending = %v", got)
	}
	p.add("unread") // its stop is read after all
	p.dropUnread("unread")
	p.dropUnread("stopped")
	if got := p.list(); !slices.Equal(got, []string{"stopped", "unread"}) {
		t.Fatalf("pending = %v", got)
	}
	p.addUnread("other")
	p.dropUnread("other")
	p.drop("stopped")
	if got := p.list(); !slices.Equal(got, []string{"unread"}) {
		t.Fatalf("pending = %v", got)
	}
}

// unusableRunStore answers every read of a run as a store left unusable,
// once broken is set.
type unusableRunStore struct {
	store.Store
	broken atomic.Bool
}

func (s *unusableRunStore) Run(ctx context.Context, id string) (store.Run, error) {
	if s.broken.Load() {
		return store.Run{}, store.ErrUnusable
	}
	return s.Store.Run(ctx, id) //nolint:wrapcheck // a test double
}

// A watch told the store is unusable stops at its next pass, whatever its
// slots.
func TestWatchToldTheStoreIsUnusable(t *testing.T) {
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	cfg := wsConfig(askAgents("1h"))
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, p, dir)
	if _, _, err := ws.h.st.CreateRun(context.Background(), store.Run{ID: "a.b", Instance: "a.b", AgentType: "reader", TriggerID: "b", TriggerKind: agent.TriggerFolder}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { code, _ := ws.Run(ctx); done <- code }()
	time.Sleep(200 * time.Millisecond)
	ws.h.storeUnusable.Store(true)
	ws.h.wakeWatch()
	select {
	case code := <-done:
		if code != ExitIncomplete {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch did not stop")
	}
}

// A pending stop's read that finds the store unusable stops the watch,
// which looks at pending stops whatever its slots.
func TestPendingStopFindsAnUnusableStore(t *testing.T) {
	broken := &unusableRunStore{Store: memstore.New()}
	broken.broken.Store(true)
	w := &watcher{host: &host{st: broken}, refused: map[string]bool{}}
	w.stops.addUnread("a.z") // as Stop keeps an unsure one
	if w.stopsPending(context.Background()) || !w.fatal {
		t.Fatalf("fatal = %v", w.fatal)
	}
}

// runReads counts reads of run records.
type runReads struct {
	store.Store
	n atomic.Int32
}

func (s *runReads) Run(ctx context.Context, id string) (store.Run, error) {
	s.n.Add(1)
	return s.Store.Run(ctx, id) //nolint:wrapcheck // a test double
}

// A pass that finds every slot taken by submissions reads no more runs that
// need one.
func TestFullSlotsEndThePassForWork(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	reads := &runReads{Store: mem}
	h := &host{st: reads, slots: make(admission, 1), agents: map[string]*agentConf{}, logger: slog.New(slog.DiscardHandler)}
	h.slots <- struct{}{} // a submission's
	w := &watcher{host: h, inflight: map[string]bool{}, notBefore: map[string]time.Time{}, refused: map[string]bool{},
		expedited: map[string]bool{}, unslotted: map[string]bool{}, backoff: map[string]time.Duration{}, surveyed: true}
	for _, id := range []string{"a.1", "a.2", "a.3"} {
		if _, _, err := mem.CreateRun(ctx, store.Run{ID: id, Instance: id, AgentType: "reader", TriggerID: id}); err != nil {
			t.Fatal(err)
		}
	}
	h.agents["a"] = &agentConf{name: "a", agentType: "reader"}
	h.appConcurrency = 2
	w.dispatch(ctx, false)
	if n := reads.n.Load(); n != 1 {
		t.Fatalf("%d runs read; want 1, the one that found the slots taken", n)
	}
}

// An unread marker is resolved by reading the request, claimable or not:
// one found is kept as a stop, none forgets it.
func TestUnreadStopResolved(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	for _, id := range []string{"a.1", "a.2"} {
		if _, _, err := mem.CreateRun(ctx, store.Run{ID: id, Instance: id, AgentType: "reader", TriggerID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := mem.RequestCancel(ctx, "a.2", store.CancelOperator); err != nil {
		t.Fatal(err)
	}
	w := &watcher{host: &host{st: mem}, refused: map[string]bool{}}
	w.stops.addUnread("a.1")
	w.stops.addUnread("a.2")
	if !w.stopsPending(ctx) || w.stops.has("a.1") || w.stops.unread("a.2") || !w.stops.has("a.2") {
		t.Fatalf("pending = %v", w.stops.list())
	}
}

// Stop that finds the store unusable at its first read tells the watch.
func TestStopFindsAnUnusableStoreFirst(t *testing.T) {
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	if _, _, err := ws.h.st.CreateRun(context.Background(), store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z"}); err != nil {
		t.Fatal(err)
	}
	broken := &unusableRunStore{Store: ws.h.st}
	broken.broken.Store(true)
	ws.h.st = broken
	if _, err := ws.Stop(context.Background(), "a.z"); !errors.Is(err, store.ErrUnusable) || !ws.h.storeUnusable.Load() {
		t.Fatalf("Stop = %v, told %v", err, ws.h.storeUnusable.Load())
	}
}

// Results waiting together are recorded together: every instance freed
// before the watch's next pass.
func TestDrainRecordsEveryWaitingResult(t *testing.T) {
	const n = 5
	w := &watcher{
		host:     &host{slots: make(admission, 1), logger: slog.New(slog.DiscardHandler)},
		inflight: map[string]bool{}, unslotted: map[string]bool{}, notBefore: map[string]time.Time{},
		backoff: map[string]time.Duration{}, refused: map[string]bool{}, results: make(chan *result, n),
	}
	for i := range n {
		id := fmt.Sprintf("a.%d", i)
		if !w.locks.tryLock(id) {
			t.Fatal("not locked")
		}
		w.inflight[id], w.unslotted[id] = true, true
		w.results <- &result{Run: id, Instance: id, Status: store.StatusCancelled}
	}
	w.drain(false)
	if len(w.results) != 0 || len(w.inflight) != 0 || len(w.unslotted) != 0 {
		t.Fatalf("%d results left, %d in flight", len(w.results), len(w.inflight))
	}
	for i := range n {
		if id := fmt.Sprintf("a.%d", i); !w.locks.tryLock(id) {
			t.Fatalf("%s still locked", id)
		}
	}
}

// A retry delay that ended after the last dispatch judged the delays, but
// before the wait, fires at once; one that dispatch saw over arms nothing.
func TestRetryTimerAfterTheCutoff(t *testing.T) {
	now := time.Now()
	w := &watcher{notBefore: map[string]time.Time{"a": now.Add(-time.Millisecond)}, cutoff: now.Add(-time.Second)}
	c, stop := w.retryTimer()
	defer stop()
	select {
	case <-c:
	case <-time.After(time.Second):
		t.Fatal("a delay over since the dispatch did not fire")
	}
	w.cutoff = now
	if c, _ := w.retryTimer(); c != nil {
		t.Fatal("a delay the dispatch saw over armed a timer")
	}
}

// The pass's first dispatch, before the Outputs sweep, starts only runs
// asked to stop: it reads no other run, and locks no instance whose copy the
// sweep would then skip.
func TestFirstDispatchOnlyStops(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	reads := &runReads{Store: mem}
	h := &host{st: reads, slots: make(admission, 1), agents: map[string]*agentConf{}, logger: slog.New(slog.DiscardHandler)}
	w := &watcher{host: h, inflight: map[string]bool{}, notBefore: map[string]time.Time{}, refused: map[string]bool{},
		expedited: map[string]bool{}, unslotted: map[string]bool{}, backoff: map[string]time.Duration{}}
	if _, _, err := mem.CreateRun(ctx, store.Run{ID: "a.1", Instance: "a.1", AgentType: "reader", TriggerID: "1"}); err != nil {
		t.Fatal(err)
	}
	w.dispatch(ctx, true) // the survey: nothing asked to stop
	w.dispatch(ctx, true)
	if n := reads.n.Load(); n != 0 || len(w.inflight) != 0 {
		t.Fatalf("%d runs read, %d in flight", n, len(w.inflight))
	}
}

// countingStore counts reads of cancel requests.
type countingStore struct {
	store.Store
	reads atomic.Int32
}

func (s *countingStore) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	s.reads.Add(1)
	return s.Store.CancelRequest(ctx, run) //nolint:wrapcheck // a test double
}

// After its first survey the watch reads no queued run's cancel request
// unless it has a reason to: no stop pending, no retry delay.
func TestNoSurveyAfterTheFirst(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("100ms")))
	ws := openWS(t, p, dir)
	count := &countingStore{Store: ws.h.st}
	ws.h.st = count
	for _, id := range []string{"a.w", "a.x", "a.y"} {
		if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: id, Instance: id, AgentType: "reader", TriggerID: id, TriggerKind: agent.TriggerFolder}); err != nil {
			t.Fatal(err)
		}
	}
	for range cap(ws.h.slots) { // queued for good
		if err := ws.h.slots.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	defer runWS(t, ws)()
	eventually(t, "the survey", func() bool { return count.reads.Load() >= 3 })
	time.Sleep(200 * time.Millisecond)
	before := count.reads.Load()
	time.Sleep(500 * time.Millisecond) // polls
	if n := count.reads.Load() - before; n != 0 {
		t.Fatalf("%d reads of cancel requests after the survey", n)
	}
	for range cap(ws.h.slots) {
		ws.h.slots.release()
	}
}

// A stop retried after failed claims is retried when its delay is over,
// not at the hourly poll.
func TestStopRetriedAtItsDelay(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	// Its claims fail twice, for retry delays of one and two seconds;
	// the store is wrapped, and the run stopped, before the watch starts.
	faulty := &faultyStore{Store: ws.h.st, claimFailures: 2}
	ws.h.st = faulty
	stopped := store.Run{ID: "a.z", Instance: "a.z", AgentType: "reader", TriggerID: "z", TriggerKind: agent.TriggerFolder}
	if _, _, err := ws.h.st.CreateRun(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	defer runWS(t, ws)()
	eventually(t, "the stopped run ended", func() bool {
		st, err := ws.Status(ctx, stopped.ID)
		return err == nil && st.Phase == agent.PhaseCancelled
	})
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
	ws.h.wakeWatch() // as a submission's unlock does after its release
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

// cancelStore fails the next cancel request, after recording it if lands,
// and makes reads of requests fail as a store left unusable if poisoned.
type cancelStore struct {
	store.Store
	lands, poisoned bool
}

func (s *cancelStore) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	if s.poisoned {
		return store.CancelRequest{}, false, store.ErrUnusable
	}
	return s.Store.CancelRequest(ctx, run) //nolint:wrapcheck // a test double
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
	for _, id := range []string{"a.y", "a.z"} {
		if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: id, Instance: id, AgentType: "reader", TriggerID: id}); err != nil {
			t.Fatal(err)
		}
	}
	whole := ws.h.st
	// A write that failed and did not land.
	ws.h.st = &cancelStore{Store: whole}
	if _, err := ws.Stop(ctx, "a.x"); err == nil || errors.Is(err, ErrUnknownOutcome) || errors.Is(err, store.ErrUnusable) {
		t.Fatalf("a write the read back shows did not land = %v", err)
	}
	if ws.h.stops.has("a.x") {
		t.Fatal("a write the read back says did not land is kept")
	}
	ws.h.st = whole
	if st, err := ws.Stop(ctx, "a.x"); err != nil || st.Ended {
		t.Fatalf("asked again = %+v, %v", st, err)
	}
	// One that landed, as the read back says.
	ws.h.st = &cancelStore{Store: whole, lands: true}
	if st, err := ws.Stop(ctx, "a.y"); err != nil || st != (Stopped{Run: "a.y"}) || !ws.h.stops.has("a.y") {
		t.Fatalf("a write that landed = %+v, %v", st, err)
	}
	// One that left the store unusable: reported so.
	ws.h.st = &cancelStore{Store: whole, lands: true, poisoned: true}
	if _, err := ws.Stop(ctx, "a.z"); !errors.Is(err, ErrUnknownOutcome) || !errors.Is(err, store.ErrUnusable) {
		t.Fatalf("a poisoned store = %v", err)
	}
	if !ws.h.storeUnusable.Load() {
		t.Fatal("the watch is not told the store is unusable")
	}
	ws.h.storeUnusable.Store(false)
	ws.h.st = whole
}
