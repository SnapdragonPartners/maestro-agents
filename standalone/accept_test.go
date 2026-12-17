package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

var yes = json.RawMessage(`{"ok":true}`)

// askAgents are the configuration's agents "a" (type reader) and "b" (type
// other), each with a folder of its own name, polled every interval.
func askAgents(interval string) map[string]any {
	agents := map[string]any{}
	for name, typ := range map[string]string{"a": "reader", "b": "other"} {
		agents[name] = map[string]any{
			"agent_type": typ, "display_name": name,
			"trigger": map[string]any{"kind": "folder", "poll_interval": interval},
		}
	}
	return agents
}

// askedWS is a workspace, closed, in which agents "a" (type reader) and "b"
// (type other) each have files' runs finished, every one with an open
// request. It returns the request IDs, oldest first.
func askedWS(t *testing.T, p AppProgram, files ...string) (dir string, ids []string) { //nolint:gocritic // hugeParam: a test's program
	t.Helper()
	dir = t.TempDir()
	writeWSConfig(t, dir, wsConfig(askAgents("100ms")))
	ws := openWS(t, p, dir)
	stop := runWS(t, ws)
	for _, f := range files {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(f)), "ask "+f)
		want := len(ids) + 1
		eventually(t, "the requests indexed", func() bool {
			page, err := ws.OpenRequests(context.Background(), "", 0)
			if err != nil {
				t.Fatal(err)
			}
			ids = ids[:0]
			for i := range page.Requests {
				ids = append(ids, page.Requests[i].ID)
			}
			return len(ids) == want && page.Complete && !active(ws)
		})
	}
	stop()
	_ = ws.Close()
	return dir, ids
}

func active(ws *Workspace) bool {
	ws.h.requests.mu.Lock()
	defer ws.h.requests.mu.Unlock()
	return len(ws.h.requests.active) > 0
}

func openCount(t *testing.T, ws *Workspace) int {
	t.Helper()
	page, err := ws.OpenRequests(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return page.Total
}

// An answer is recorded at once and acted on by the watch, at once too
// though it polls hourly; repeating it makes nothing.
func TestAccept(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/x.txt")
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)

	if _, err := ws.Accept(ctx, Answer{Request: "a.none.1.0", Value: yes}); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("an unknown request = %v", err)
	}
	if _, err := ws.Accept(ctx, Answer{Request: ids[0], Value: json.RawMessage(`{"ok":1}`)}); !errors.Is(err, agent.ErrInvalidResponse) {
		t.Fatalf("a wrong answer = %v", err)
	}
	acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes, Operator: "Ann"})
	if err != nil || !acc.Created {
		t.Fatalf("Accept = %+v, %v", acc, err)
	}
	run, err := ws.h.st.Run(ctx, acc.Run)
	if err != nil || run.Status != store.StatusRunnable {
		t.Fatalf("not waiting to be run: %+v, %v", run, err)
	}
	var r agent.Response
	if err = json.Unmarshal(run.Trigger, &r); err != nil || r.Operator != "Ann" || string(r.Value) != string(yes) {
		t.Fatalf("payload = %+v, %v", r, err)
	}
	if q, terr := ws.h.st.Triggers(ctx, run.Instance); terr != nil || len(q) != 0 {
		t.Fatalf("queued %v, %v", q, terr)
	}
	// A repeat is answered from the record, its value not judged, whoever
	// holds the instance.
	if !ws.h.locks.tryLock(run.Instance) {
		t.Fatal("the lock is held")
	}
	again, err := ws.Accept(ctx, Answer{Request: ids[0], Value: json.RawMessage(`7`)})
	ws.h.locks.unlock(run.Instance)
	if err != nil || again.Created || again.Run != acc.Run {
		t.Fatalf("a repeat = %+v, %v", again, err)
	}
	// Run's first pass takes the run up; every slot is busy until then.
	stop := runWS(t, ws)
	eventually(t, "the answer acted on", fileIs(filepath.Join(dir, "a/Outputs/answer.txt"), string(yes)))
	stop()
	if n := openCount(t, ws); n != 0 {
		t.Fatalf("%d open", n)
	}
}

// What held an accepted run back wakes the hourly watch when it lets go.
func TestAcceptWakesTheWatch(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/x.txt", "b/Inbox/y.txt")
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	stop := runWS(t, ws)
	defer stop()
	eventually(t, "the requests indexed", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
	if _, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the answer acted on", fileIs(filepath.Join(dir, "a/Outputs/answer.txt"), string(yes)))

	for range cap(ws.h.slots) {
		if err := ws.h.slots.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	acc, err := ws.Accept(ctx, Answer{Request: ids[1], Value: yes})
	if err != nil {
		t.Fatal(err)
	}
	// A submission that gives up waiting for a slot wakes the watch too.
	gone, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err = ws.Submit(gone, Submission{AgentType: "handle", Instance: "a.free", Payload: yes}); err == nil {
		t.Fatal("a submission without a slot ran")
	}
	if run, rerr := ws.h.st.Run(ctx, acc.Run); rerr != nil || run.Status != store.StatusRunnable {
		t.Fatalf("ran without a slot: %+v, %v", run, rerr)
	}
	for range cap(ws.h.slots) {
		ws.h.slots.release()
	}
	ws.h.locks.tryLock("a.free")
	ws.h.unlock("a.free")
	eventually(t, "the answer acted on", fileIs(filepath.Join(dir, "b/Outputs/answer.txt"), string(yes)))
}

func TestAcceptBusy(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/x.txt")
	ws := openWS(t, p, dir)
	req, err := ws.Request(ctx, ids[0])
	if err != nil || req.AnsweredBy != "" || !req.Answerable || req.Agent != "a" {
		t.Fatalf("Request = %+v, %v", req, err)
	}
	if !ws.h.locks.tryLock(req.Instance) {
		t.Fatal("the lock is held")
	}
	if _, err = ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); !errors.Is(err, ErrBusy) {
		t.Fatalf("with the instance in use = %v", err)
	}
	ws.h.locks.unlock(req.Instance)
	// Another run of the instance is unfinished.
	if _, _, err = ws.h.st.CreateRun(ctx, store.Run{ID: req.Instance + ".z", Instance: req.Instance, AgentType: "handle", TriggerID: "z", TriggerKind: SubmittedKind}); err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); !errors.Is(err, ErrBusy) {
		t.Fatalf("with a run unfinished = %v", err)
	}
	if req, err = ws.Request(ctx, ids[0]); err != nil || req.AnsweredBy != "" {
		t.Fatalf("refused, but closed: %+v, %v", req, err)
	}
}

// Of simultaneous answers one is recorded; the rest name its run, or are
// told to try again and then name it.
func TestAcceptTwice(t *testing.T) {
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/x.txt")
	ws := openWS(t, p, dir)
	var mu sync.Mutex
	runs, made := map[string]bool{}, 0
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				acc, err := ws.Accept(context.Background(), Answer{Request: ids[0], Value: yes})
				if errors.Is(err, ErrBusy) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				runs[acc.Run] = true
				if acc.Created {
					made++
				}
				return
			}
		})
	}
	wg.Wait()
	if len(runs) != 1 || made != 1 {
		t.Fatalf("runs %v, %d made", runs, made)
	}
}

// createStore fails CreateRun, before or after the store makes the run,
// and then, if told to, the lookup by trigger.
type createStore struct {
	store.Store
	err    error
	lands  bool
	lookup bool
	failed bool
}

func (s *createStore) CreateRun(ctx context.Context, r store.Run) (store.Run, bool, error) { //nolint:gocritic // hugeParam: the interface's signature
	if s.lands {
		if _, _, err := s.Store.CreateRun(ctx, r); err != nil {
			return store.Run{}, false, err //nolint:wrapcheck // the fake's
		}
	}
	s.failed = true
	return store.Run{}, false, s.err
}

func (s *createStore) RunByTrigger(ctx context.Context, instance, id string) (store.Run, bool, error) {
	if s.failed && s.lookup {
		return store.Run{}, false, s.err
	}
	return s.Store.RunByTrigger(ctx, instance, id) //nolint:wrapcheck // the fake's
}

// Whatever the create's error says, the run's existence decides.
func TestAcceptUncertainCreate(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("broken")
	for name, c := range map[string]struct {
		st   createStore
		want error
	}{
		"not made":          {createStore{err: broken}, broken},
		"made":              {createStore{err: broken, lands: true}, nil},
		"made, unreadable":  {createStore{err: broken, lands: true, lookup: true}, ErrUnknownOutcome},
		"another host's":    {createStore{err: store.ErrInstanceBusy}, ErrBusy},
		"must be reopened":  {createStore{err: store.ErrUnusable, lookup: true}, store.ErrUnusable},
		"not made, unknown": {createStore{err: broken, lookup: true}, ErrUnknownOutcome},
	} {
		t.Run(name, func(t *testing.T) {
			p := wsProgram(newWSAgent())
			dir, ids := askedWS(t, p, "a/Inbox/x.txt") //nolint:contextcheck // a test's fixture
			ws := openWS(t, p, dir)                    //nolint:contextcheck // a test's fixture
			c.st.Store = ws.h.st
			ws.h.st = &c.st
			acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
			if !errors.Is(err, c.want) || c.want == nil && !acc.Created {
				t.Fatalf("Accept = %+v, %v; want %v", acc, err, c.want)
			}
			ws.h.st = c.st.Store
			req, err := ws.Request(ctx, ids[0])
			if err != nil || (req.AnsweredBy != "") != c.st.lands || acc.Run != "" && acc.Run != req.AnsweredBy {
				t.Fatalf("then Request = %+v, %v", req, err)
			}
		})
	}
}

// A file store that fails past its commit point cannot say whether the
// answer landed: the watch stops, and the store reopened knows.
func TestAcceptPoisonedStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any folder")
	}
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/x.txt")
	writeWSConfig(t, dir, wsConfig(askAgents("1h")))
	ws := openWS(t, p, dir)
	done := make(chan int, 1)
	go func() { code, _ := ws.Run(ctx); done <- code }()
	eventually(t, "the requests indexed", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })

	runs := filepath.Join(dir, filepath.FromSlash(workspaceStore), "runs")
	chmod := func(mode os.FileMode) {
		if err := os.Chmod(runs, mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod(0o500)
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) }) //nolint:gosec // G302: a directory
	_, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
	chmod(0o700)
	if !errors.Is(err, ErrUnknownOutcome) || !errors.Is(err, store.ErrUnusable) {
		t.Fatalf("Accept = %v", err)
	}
	select {
	case code := <-done:
		if code != ExitIncomplete {
			t.Fatalf("Run = %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch still runs over a store that must be reopened")
	}
	_ = ws.Close()
	ws = openWS(t, p, dir)
	acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
	if err != nil || acc.Run == "" {
		t.Fatalf("after reopening = %+v, %v", acc, err)
	}
	if all, _, err := ws.Runs(ctx, "a", store.RunQuery{}); err != nil || len(all) != 2 {
		t.Fatalf("runs = %+v, %v", all, err)
	}
}

// The index finds old requests after a restart, pages them past one that
// was answered, and loses one only to its own answer.
func TestOpenRequests(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt", "b/Inbox/2.txt", "a/Inbox/3.txt")
	ws := openWS(t, p, dir)
	if page, err := ws.OpenRequests(ctx, "", 0); err != nil || page.Complete || page.Total != 0 {
		t.Fatalf("before Run = %+v, %v", page, err)
	}
	stop := runWS(t, ws)
	eventually(t, "the requests indexed", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
	page, err := ws.OpenRequests(ctx, "", 2)
	if err != nil || page.Total != 3 || !page.More || len(page.Requests) != 2 || page.Requests[0].ID != ids[0] || page.Requests[1].Agent != "b" {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	// Another instance's run under the same trigger ID closes nothing.
	if _, err = ws.Submit(ctx, Submission{AgentType: "handle", Instance: "b.free", TriggerID: ids[1], Payload: yes}); err != nil {
		t.Fatal(err)
	}
	if n := openCount(t, ws); n != 3 {
		t.Fatalf("%d open after another instance's run", n)
	}
	if _, err = ws.Respond(ctx, Answer{Request: ids[1], Value: yes}); err != nil {
		t.Fatal(err)
	}
	ws.h.requests.mu.Lock()
	left := len(ws.h.requests.open)
	ws.h.requests.mu.Unlock()
	if left != 2 {
		t.Fatalf("%d indexed with nobody reading the list", left)
	}
	if page, err = ws.OpenRequests(ctx, ids[1], 2); err != nil || page.More || len(page.Requests) != 1 || page.Requests[0].ID != ids[2] {
		t.Fatalf("after the answered one = %+v, %v", page, err)
	}
	if _, err = ws.OpenRequests(ctx, "nope", 0); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("a bad cursor = %v", err)
	}
	stop()
	_ = ws.Close()

	// A removed agent's requests are not this configuration's, and a
	// handler the program lost leaves its requests unanswerable.
	agents := askAgents("100ms")
	delete(agents, "b")
	writeWSConfig(t, dir, wsConfig(agents))
	p.Bundles[0].Agents[0].Type = newWSAgent().quiet("reader")
	p.Bundles[0].Handlers = nil
	ws = openWS(t, p, dir)
	defer runWS(t, ws)()
	eventually(t, "the requests indexed", func() bool { page, err = ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
	if page.Total != 2 || page.Requests[0].Answerable {
		t.Fatalf("without the handler = %+v", page)
	}
	if _, err = ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("answered without a handler: %v", err)
	}
	if _, err = ws.Accept(ctx, Answer{Request: ids[1], Value: yes}); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("an answer to a removed agent's request = %v", err)
	}
	if _, err = ws.Request(ctx, ids[1]); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("a removed agent's request = %v", err)
	}
	if _, err = ws.OpenRequests(ctx, ids[1], 0); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("a removed agent's request as a cursor = %v", err)
	}
	if _, err = ws.Status(ctx, strings.TrimSuffix(ids[1], ".1.0")); !errors.Is(err, ErrNoRun) {
		t.Fatalf("a removed agent's run = %v", err)
	}
}

// A run's requests are listed while it still runs, and a run that cannot
// be read makes the list incomplete until it can.
func TestOpenRequestsOfActiveAndUnreadRuns(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	run := strings.Join(strings.Split(ids[0], ".")[:2], ".")
	done := ws.h.activating(ctx, run)
	if page, err := ws.OpenRequests(ctx, "", 0); err != nil || page.Total != 1 || page.Complete {
		t.Fatalf("of an active run = %+v, %v", page, err)
	}
	done()
	if n := openCount(t, ws); n != 1 {
		t.Fatalf("%d once it ended", n)
	}
	ws.h.requests.walked = true
	ws.h.look(ctx, "a.missing")
	if page, err := ws.OpenRequests(ctx, "", 0); err != nil || page.Complete || page.Total != 1 {
		t.Fatalf("with a run unread = %+v, %v", page, err)
	}
	if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: "a.missing", Instance: "a.missing", AgentType: "reader", TriggerID: "m"}); err != nil {
		t.Fatal(err)
	}
	ictx, stop := context.WithCancel(ctx)
	defer stop()
	go ws.h.indexRequests(ictx, 10*time.Millisecond)
	eventually(t, "the requests indexed", func() bool { page, err := ws.OpenRequests(ctx, "", 0); return err == nil && page.Complete })
}

// A look that stopped half-way leaves nothing the next does not put right.
func TestLookReplacesWhatItLeft(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	req, err := ws.Request(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	ws.h.look(ctx, req.Run)
	stale := maps.Clone(ws.h.requests.open[req.Run])
	if _, err = ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); err != nil {
		t.Fatal(err)
	}
	ws.h.requests.open[req.Run] = stale
	ws.h.look(ctx, req.Run)
	if n := openCount(t, ws); n != 0 {
		t.Fatalf("%d open after a second look", n)
	}
}

// pausedStore holds its first reading of a record, made before anything was
// asked, until told to go on.
type pausedStore struct {
	store.Store
	reading, resume chan struct{}
	once            sync.Once
}

func (s *pausedStore) ScanEntries(ctx context.Context, run string, after uint64, fn func(store.Entry) error) error {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.reading)
		<-s.resume
		return nil // as the record was: nothing opened yet
	}
	return s.Store.(store.RecordScanner).ScanEntries(ctx, run, after, fn) //nolint:wrapcheck,forcetypeassert // the fake's
}

// An older reading of a run never replaces a newer one's requests.
func TestLooksOfOneRunTakeTurns(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	ps := &pausedStore{Store: ws.h.st, reading: make(chan struct{}), resume: make(chan struct{})}
	ws.h.st = ps
	run := runOfRequest(ids[0])
	var wg sync.WaitGroup
	wg.Go(func() { ws.h.look(ctx, run) })
	<-ps.reading
	// Nor is the list complete while a run that could not be read is read.
	ws.h.requests.mu.Lock()
	ws.h.requests.walked, ws.h.requests.unread[run] = true, true
	ws.h.requests.mu.Unlock()
	if page, err := ws.OpenRequests(ctx, "", 0); err != nil || page.Complete {
		t.Errorf("with a retry in progress = %+v, %v", page, err)
	}
	wg.Go(func() { ws.h.look(ctx, run) })
	time.Sleep(20 * time.Millisecond)
	close(ps.resume)
	wg.Wait()
	if n := openCount(t, ws); n != 1 {
		t.Fatalf("%d open after the newer look", n)
	}
}

// A request answered while a look reads its run is not put back.
func TestLookDoesNotPutBackAnAnswered(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	st := &answeringStore{Store: ws.h.st}
	ws.h.st = st
	st.checked = func() {
		if _, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); err != nil {
			t.Error(err)
		}
	}
	st.armed = true
	ws.h.look(ctx, runOfRequest(ids[0]))
	if n := openCount(t, ws); n != 0 {
		t.Fatalf("%d open once answered", n)
	}
}

// What the store could not say is read again; an ID no request has is not.
func TestUnsureAnswerIsReadAgain(t *testing.T) {
	x := newRequestIndex()
	x.open["a.b"] = map[string]OpenRequest{"a.b.1.0": {Instance: "a.b", ID: "a.b.1.0"}}
	x.unsure("a.b.1.0")
	x.unsure("never.was.1.0")
	x.unsure("plain")
	if len(x.unread) != 1 || !x.unread["a.b"] {
		t.Fatalf("unread = %v", x.unread)
	}
}

// answeringStore calls checked just after it first finds a request open.
type answeringStore struct {
	store.Store
	checked func()
	armed   bool
}

func (s *answeringStore) RunByTrigger(ctx context.Context, instance, id string) (store.Run, bool, error) {
	run, ok, err := s.Store.RunByTrigger(ctx, instance, id)
	if s.armed {
		s.armed = false
		s.checked()
	}
	return run, ok, err //nolint:wrapcheck // the fake's
}

// A run of another type under a request's ID is no answer to it.
func TestRequestTakenByAnotherType(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt")
	ws := openWS(t, p, dir)
	req, err := ws.Request(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = ws.h.st.CreateRun(ctx, store.Run{ID: req.Instance + ".z", Instance: req.Instance, AgentType: "reader", TriggerID: req.ID}); err != nil {
		t.Fatal(err)
	}
	if req, err = ws.Request(ctx, ids[0]); err != nil || req.AnsweredBy != "" || req.Answerable {
		t.Fatalf("Request = %+v, %v", req, err)
	}
	if _, err = ws.Accept(ctx, Answer{Request: ids[0], Value: yes}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Accept = %v", err)
	}
	// It is open no more, whatever type took it, so the list, which says
	// answerable of open requests, never disagrees with Request.
	defer runWS(t, ws)()
	eventually(t, "the requests indexed", func() bool {
		page, perr := ws.OpenRequests(ctx, "", 0)
		return perr == nil && page.Complete && page.Total == 0
	})
}

func TestWorkspaceRuns(t *testing.T) {
	ctx := context.Background()
	p := wsProgram(newWSAgent())
	dir, ids := askedWS(t, p, "a/Inbox/1.txt", "b/Inbox/2.txt")
	ws := openWS(t, p, dir)
	acc, err := ws.Accept(ctx, Answer{Request: ids[0], Value: yes})
	if err != nil {
		t.Fatal(err)
	}
	runs, more, err := ws.Runs(ctx, "a", store.RunQuery{Newest: true, Limit: 1})
	if err != nil || !more || len(runs) != 1 || runs[0].ID != acc.Run {
		t.Fatalf("Runs = %+v, %v, %v", runs, more, err)
	}
	runs, more, err = ws.Runs(ctx, "a", store.RunQuery{Newest: true, After: acc.Run})
	if err != nil || more || len(runs) != 1 {
		t.Fatalf("the next = %+v, %v, %v", runs, more, err)
	}
	st, err := ws.Status(ctx, runs[0].ID)
	if err != nil || st.Agent != "a" || st.Input != "1.txt" || st.Phase != agent.PhaseSucceeded || len(st.Artifacts) != 1 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if _, _, err = ws.Runs(ctx, "c", store.RunQuery{}); !errors.Is(err, ErrNoAgent) {
		t.Fatalf("an unknown agent = %v", err)
	}
	if _, _, err = ws.Runs(ctx, "b", store.RunQuery{After: acc.Run}); !errors.Is(err, ErrNoRun) {
		t.Fatalf("another agent's cursor = %v", err)
	}
	if _, err = ws.Status(ctx, "a.none"); !errors.Is(err, ErrNoRun) {
		t.Fatalf("an unknown run = %v", err)
	}
}
