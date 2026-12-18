package standalone

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The retry delay after an activation without a confirmed outcome (ADR
// 0017, item 17).
const (
	minRetryDelay = time.Second
	maxRetryDelay = 5 * time.Minute
)

// fileState is what a scan saw of a file.
type fileState struct {
	modTime time.Time
	// since is when a scan first saw this size and modification time.
	since time.Time
	size  int64
	// stable: seen unchanged for at least the scanner's settle time.
	stable bool
	// done: its run exists, or it was refused (too large, unreadable as
	// a regular file); it is not hashed again until it changes.
	done bool
}

// scanner finds the watched folder's new files (ADR 0017, item 16): ADR
// 0017's host's folder, by path (dir), or an app host agent's inbox,
// held as a root (ADR 0032, item 9).
type scanner struct {
	files map[string]*fileState
	now   func() time.Time
	dir   string
	root  *os.Root
	// agent is the agent whose runs the folder's files make.
	agent *agentConf
	// pattern selects the files watched.
	pattern string
	// settle is how long a file's size and modification time must hold
	// before it triggers: the poll interval, however often scan runs.
	settle time.Duration
}

// scan returns the names of the files that have become stable since the
// last scan and have no run yet: seen by an earlier scan, with the same
// size and modification time, at least settle ago. The bound is on time,
// not on scans, because the watch also scans after each activation, which
// can be milliseconds apart.
func (s *scanner) scan() ([]string, error) {
	entries, err := s.readDir()
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	ready := make([]string, 0, len(entries))
	now := s.now()
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !e.Type().IsRegular() {
			continue // dotfiles, directories, symbolic links and devices
		}
		if ok, _ := filepath.Match(s.pattern, name); !ok {
			continue
		}
		fi, err := s.info(e)
		if err != nil {
			continue // removed since the listing
		}
		present[name] = true
		prev := s.files[name]
		if prev == nil || prev.size != fi.Size() || !prev.modTime.Equal(fi.ModTime()) {
			s.files[name] = &fileState{size: fi.Size(), modTime: fi.ModTime(), since: now}
			continue
		}
		if prev.done || now.Sub(prev.since) < s.settle {
			continue
		}
		prev.stable = true
		ready = append(ready, name)
	}
	for name := range s.files {
		if !present[name] {
			delete(s.files, name)
		}
	}
	return ready, nil
}

// readDir lists the folder.
func (s *scanner) readDir() ([]os.DirEntry, error) {
	if s.root == nil {
		return os.ReadDir(s.dir) //nolint:wrapcheck // the PathError names the folder
	}
	f, err := s.root.Open(".")
	if err != nil {
		return nil, err //nolint:wrapcheck // the PathError names the folder
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1) //nolint:wrapcheck // the PathError names the folder
}

// info is a listed file's information, looked up in the root for an
// inbox, without following a link.
func (s *scanner) info(e os.DirEntry) (os.FileInfo, error) {
	if s.root == nil {
		return e.Info() //nolint:wrapcheck // the caller skips the file
	}
	fi, err := s.root.Lstat(e.Name())
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller skips the file
	}
	if !fi.Mode().IsRegular() {
		return nil, fs.ErrNotExist // replaced since the listing
	}
	return fi, nil
}

// hash reads and hashes a file the scan found ready.
func (s *scanner) hash(name string, limit int64) (*input, error) {
	if s.root == nil {
		return hashInput(filepath.Join(s.dir, name), limit, true)
	}
	return hashAppInput(s.root, name, s.agent, limit)
}

// watcher is a folder watch's scheduler state.
type watcher struct {
	*host
	// inflight holds the instances this process is activating.
	inflight map[string]bool
	// notBefore holds each instance's retry time, and backoff its delay.
	notBefore map[string]time.Time
	backoff   map[string]time.Duration
	// refused holds runs not to activate again while the process lives:
	// ErrNotActivatable, or another configuration's.
	refused map[string]bool
	// expedited holds runs claimed past their retry delay for a cancel
	// request: once each, so a cancellation that fails backs off as any
	// other activation does (Codex round 1 on 85a8abb).
	expedited map[string]bool
	// unslotted holds the instances activated for a cancel request, which
	// take no slot.
	unslotted map[string]bool
	results   chan *result
	// cutoff is the time the last dispatch judged retry delays by: a delay
	// over after it has yet to be acted on.
	cutoff time.Time
	scans  []*scanner
	// interrupted counts activations a shutdown or a store failure left
	// unfinished.
	interrupted int
	fatal       bool
	// surveyed is true once the claimable runs have been listed: until
	// then a stop recorded before the process started may be among them,
	// so the watch looks every stopRecheck (ADR 0032, item 23).
	surveyed bool
	// slotsTaken is set in a pass that found every slot taken, so the rest
	// of its runs that need one are not read for nothing.
	slotsTaken bool
}

// watch runs the folder watch until ctx ends or the store must be
// reopened, and returns the exit code (ADR 0017, items 16, 21 and 22).
func (h *host) watch(ctx context.Context) int {
	w := &watcher{
		host:      h,
		scans:     h.scanners(),
		inflight:  map[string]bool{},
		notBefore: map[string]time.Time{},
		backoff:   map[string]time.Duration{},
		refused:   map[string]bool{},
		expedited: map[string]bool{},
		unslotted: map[string]bool{},
		results:   make(chan *result),
	}
	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	tick := time.NewTicker(w.pollInterval())
	defer tick.Stop()
	if h.agents == nil {
		h.logger.Info("standalone: watching", "agent_type", h.cfg.AgentType, "concurrency", h.concurrency())
	} else {
		h.logger.Info("standalone: watching", "agents", len(h.agents), "folders", len(w.scans), "concurrency", h.concurrency())
	}
	for {
		w.pass(wctx)
		if w.fatal || wctx.Err() != nil {
			stop(nil)
			for len(w.inflight) > 0 {
				w.done(<-w.results, true)
			}
			return w.exitCode()
		}
		retry, stopRetry := w.retryTimer()
		recheck, stopRecheckTimer := w.recheckTimer()
		select {
		case <-wctx.Done():
		case r := <-w.results:
			w.done(r, wctx.Err() != nil)
			w.drain(wctx.Err() != nil)
		case <-tick.C:
		case <-w.wake: // a run was accepted, or a lock or slot came free
		case <-retry: // a retry delay is over
		case <-recheck: // a stop is pending
		}
		stopRetry()
		stopRecheckTimer()
	}
}

// drain records every result already waiting, so a batch of activations
// ending together (stops, which take no slot) frees its instances before
// the next pass rather than one a pass (ADR 0032, item 23).
func (w *watcher) drain(shuttingDown bool) {
	for {
		select {
		case r := <-w.results:
			w.done(r, shuttingDown)
		default:
			return
		}
	}
}

// recheckTimer fires after stopRecheck while a stop is pending or the
// first survey is not done, and never otherwise.
func (w *watcher) recheckTimer() (<-chan time.Time, func()) {
	if w.surveyed && len(w.stops.list()) == 0 {
		return nil, func() {}
	}
	t := time.NewTimer(stopRecheck)
	return t.C, func() { t.Stop() }
}

// retryTimer fires when the first retry delay still running is over, so a
// run waits out its delay and no longer, however long the poll interval
// (ADR 0032, item 23); it never fires when none is running.
func (w *watcher) retryTimer() (<-chan time.Time, func()) {
	var first time.Time
	for _, at := range w.notBefore {
		// After the last dispatch's time, which judged the rest: one that
		// has passed since fires at once.
		if at.After(w.cutoff) && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	if first.IsZero() {
		return nil, func() {}
	}
	t := time.NewTimer(max(time.Until(first), 0))
	return t.C, func() { t.Stop() }
}

// pass is one pass of the watch: runs asked to stop first, so they wait for
// no sweep (ADR 0032, item 23); then pending outputs (item 11), before any
// other run locks an instance whose copy is pending; then claimable runs,
// so unfinished work resumes; then new files, and their runs.
func (w *watcher) pass(ctx context.Context) {
	if w.storeUnusable.Load() {
		w.logger.Error("standalone: the store must be reopened")
		w.fatal = true
	}
	going := func() bool { return !w.fatal && ctx.Err() == nil }
	if going() {
		w.dispatch(ctx, true)
	}
	if w.sink != nil && going() {
		w.sink.sweep(ctx, w.host)
	}
	if going() {
		w.dispatch(ctx, false) // after the sweep, which skips a locked instance
		w.scanOnce(ctx)
		w.dispatch(ctx, false)
	}
}

// scanners are the watch's folders: ADR 0017's host's one, or one per
// app host agent with an inbox, in name order.
func (h *host) scanners() []*scanner {
	if h.agents == nil {
		a, _ := h.agentOf("")
		return []*scanner{{
			dir: h.cfg.Trigger.Dir, pattern: h.cfg.Trigger.pattern(), files: map[string]*fileState{},
			now: time.Now, settle: h.cfg.Trigger.pollInterval(), agent: a,
		}}
	}
	out := make([]*scanner, 0, len(h.agents))
	for _, name := range sortedKeys(h.agents) {
		a := h.agents[name]
		if a.inbox == nil {
			continue
		}
		out = append(out, &scanner{
			root: a.inbox, agent: a, pattern: a.trigger.pattern(), files: map[string]*fileState{},
			now: time.Now, settle: a.trigger.pollInterval(),
		})
	}
	return out
}

// pollInterval is how often the watch ticks: its folders' shortest poll
// interval.
func (w *watcher) pollInterval() time.Duration {
	d := DefaultPollInterval
	for i, s := range w.scans {
		if i == 0 || s.settle < d {
			d = s.settle
		}
	}
	return d
}

func (h *host) concurrency() int {
	if h.cfg != nil {
		return max(h.cfg.Concurrency, 1)
	}
	return max(h.appConcurrency, 1)
}

func (w *watcher) exitCode() int {
	if w.fatal || w.interrupted > 0 {
		return ExitIncomplete
	}
	return ExitComplete
}

// scanOnce makes a run for each new stable file of each folder.
func (w *watcher) scanOnce(ctx context.Context) {
	for _, s := range w.scans {
		if w.fatal || ctx.Err() != nil {
			return
		}
		w.scanFolder(ctx, s)
	}
}

// scanFolder makes a run for each new stable file of one folder.
func (w *watcher) scanFolder(ctx context.Context, s *scanner) {
	names, err := s.scan()
	if err != nil {
		if s.agent.name == "" {
			w.logger.Warn("standalone: cannot scan the watched folder", "error_class", scanErrorClass(err))
		} else {
			w.logger.Warn("standalone: cannot scan an agent's inbox", "agent", s.agent.name, "error_class", scanErrorClass(err))
		}
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		st := s.files[name]
		in, err := s.hash(name, w.maxInput)
		if err != nil {
			if errors.Is(err, errTooLarge) || errors.Is(err, fs.ErrNotExist) {
				st.done = true
			}
			w.logger.Warn("standalone: input refused", "error_class", inputErrorClass(err))
			continue
		}
		if w.agents != nil {
			// The app host makes a run under its instance's lock, so the
			// Outputs ledger's sweep never drops its pending entry (ADR
			// 0032, item 11); a held instance waits for the next scan.
			// It takes no slot: making a run activates nothing, and
			// dispatch takes one to activate it (item 4).
			if !w.locks.tryLock(in.instance) {
				continue
			}
		}
		_, err = w.makeFileRun(context.WithoutCancel(ctx), in, agent.TriggerFolder, s.agent)
		if w.agents != nil {
			w.locks.unlock(in.instance)
		}
		if err != nil {
			w.logger.Error("standalone: cannot make the input's run", "instance", in.instance, "error_class", errorClass(err))
			switch {
			case errors.Is(err, store.ErrUnusable):
				w.fatal = true
				return
			case errors.Is(err, errAnotherConfiguration):
				st.done = true // not tried again until it changes
			}
			continue // tried again at the next scan
		}
		st.done = true
	}
}

// dispatch activates claimable runs up to the concurrency cap. A run with
// a cancel request takes no slot (ADR 0032, item 23): its activation
// commits cancelled before any step, so it never waits behind work that can
// take hours, whatever holds the slots or waits for one. With stopsOnly it
// starts no other run.
func (w *watcher) dispatch(ctx context.Context, stopsOnly bool) {
	now := time.Now()
	w.cutoff = now
	if w.surveyed && !w.stopsPending(ctx) && (stopsOnly || len(w.inflight)-len(w.unslotted) >= w.concurrency()) {
		// Nothing can start but a run asked to stop, and none is waiting:
		// no need to read the store. A request recorded by another way
		// than Stop waits for a free slot, as before.
		return
	}
	w.slotsTaken = false
	claimable, stopping := w.claimable(ctx)
	for _, c := range claimable {
		if w.fatal || ctx.Err() != nil {
			return
		}
		if stopsOnly && !stopping[c.Run] {
			continue
		}
		w.start(ctx, c, stopping[c.Run], now)
	}
}

// stopsPending forgets the pending stops whose runs have ended, or are no
// runs of this host's, and reports whether any remain. A run it cannot
// read stays.
func (w *watcher) stopsPending(ctx context.Context) bool {
	pending := false
	for _, id := range w.stops.list() {
		run, err := w.st.Run(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound), err == nil && (run.Status.Terminal() || w.refused[id]):
			w.stops.drop(id)
		case err == nil && w.stops.unread(id):
			// Read its request here, claimable or not: a run at work is
			// not listed, and its marker would outlive the doubt.
			_, ok, rerr := w.st.CancelRequest(ctx, id)
			switch {
			case errors.Is(rerr, store.ErrUnusable):
				w.fatal = true
				return false
			case rerr != nil:
				pending = true
			case ok:
				w.stops.add(id)
				pending = true
			default:
				w.stops.dropUnread(id)
			}
		case errors.Is(err, store.ErrUnusable):
			// A stop's write may have left it so: the watch stops (ADR
			// 0017, item 10).
			w.fatal = true
			return false
		default:
			pending = true
		}
	}
	return pending
}

// start activates one claimable run, unless it must wait: for its retry
// delay, its instance, or a slot, which a run asked to stop (free) does not
// take.
func (w *watcher) start(ctx context.Context, c store.Claimable, free bool, now time.Time) {
	if !free && (w.slotsTaken || len(w.inflight)-len(w.unslotted) >= w.concurrency()) || w.inflight[c.Instance] || w.refused[c.Run] {
		return
	}
	wait, expedite := w.delayed(c, now, free)
	if wait {
		return
	}
	run, ok := w.claimableRun(ctx, c)
	if !ok {
		return
	}
	if !w.locks.tryLock(c.Instance) {
		return // a submission is running on it (ADR 0021, item 3)
	}
	if !free && !w.slots.tryAcquire() {
		// Every slot is taken by a submission or a response (ADR 0032,
		// item 4): no other run needing one is tried this pass.
		w.slotsTaken = true
		w.locks.unlock(c.Instance)
		return
	}
	if expedite {
		// Spent only once the activation starts: a run left waiting for a
		// lock keeps its bypass (ADR 0024, item 6).
		w.expedited[c.Run] = true
	}
	if free {
		w.unslotted[c.Instance] = true
	}
	w.inflight[c.Instance] = true
	go func() { w.results <- w.activateRun(ctx, &run, !free) }()
}

// claimable lists the claimable runs, and those of them with a cancel
// request, which it keeps as pending stops, as it does a run whose request
// it could not read, until a read says it has none; none if it cannot list
// them. The first listing reads every run's request, the survey that finds
// stops recorded before the process started; later ones read only those of
// runs kept already and of runs waiting out a retry delay, which a request
// lets past it once (ADR 0024, item 6). Any other run is started as work, and
// its activation, which reads the request itself, commits cancelled if it
// has one.
func (w *watcher) claimable(ctx context.Context) ([]store.Claimable, map[string]bool) {
	runs, err := w.st.Claimable(ctx)
	if err != nil {
		w.logger.Error("standalone: cannot list claimable runs", "error_class", errorClass(err))
		w.fatal = w.fatal || errors.Is(err, store.ErrUnusable)
		return nil, nil
	}
	stopping := map[string]bool{}
	now := w.cutoff
	for _, c := range runs {
		if w.fatal || ctx.Err() != nil {
			return nil, nil
		}
		if w.refused[c.Run] {
			continue // another configuration's, left alone
		}
		if w.surveyed && !w.stops.has(c.Run) && !now.Before(w.notBefore[c.Instance]) {
			continue
		}
		requested, known := w.cancelRequested(ctx, c.Run)
		switch {
		case requested:
			stopping[c.Run] = true
			w.stops.add(c.Run)
		case known:
			// None, as of a read that may have begun before a stop was
			// recorded: only an entry for an unread request goes.
			w.stops.dropUnread(c.Run)
		default:
			// Perhaps a stop: kept, so the watch looks again within a
			// second, wherever the run is by then (ADR 0032, item 23).
			w.stops.addUnread(c.Run)
		}
	}
	w.surveyed = true
	return runs, stopping
}

// claimableRun reads a claimable run, reporting false for one it cannot
// read (marking a store that must be reopened fatal) and for one this host
// does not serve, which it refuses for the process's life (ADR 0017 item
// 9, ADR 0021 item 4, ADR 0032 item 8).
func (w *watcher) claimableRun(ctx context.Context, c store.Claimable) (store.Run, bool) {
	run, err := w.st.Run(ctx, c.Run)
	if err != nil {
		w.logger.Error("standalone: cannot read a claimable run", "run", c.Run, "error_class", errorClass(err))
		w.fatal = w.fatal || errors.Is(err, store.ErrUnusable)
		return store.Run{}, false
	}
	if !w.serves(run.Instance, run.AgentType) {
		w.refused[c.Run] = true
		if w.agents != nil {
			w.logger.Info("standalone: leaving another configuration's run alone", "run", c.Run, "agent_type", run.AgentType)
		}
		return store.Run{}, false
	}
	return run, true
}

// delayed reports whether a claimable run waits out its retry delay, and
// whether it is claimed past it for a cancel request. Such a run is
// claimed past it once (ADR 0024, item 6), the bypass spent when its
// activation starts; after that the delay holds, so a cancellation that
// keeps failing backs off like any other activation (Codex round 1 on
// 85a8abb).
func (w *watcher) delayed(c store.Claimable, now time.Time, requested bool) (wait, expedite bool) {
	if !now.Before(w.notBefore[c.Instance]) {
		return false, false
	}
	if w.expedited[c.Run] || !requested {
		return true, false
	}
	return false, true
}

// cancelRequested reports whether a run has a cancel request: such a run
// takes no slot, and is claimed past its retry delay once, so its activation
// commits cancelled (ADR 0024, item 6). A failed read counts as none for
// this pass; a stop pending is looked at again within stopRecheck.
func (w *watcher) cancelRequested(ctx context.Context, run string) (requested, known bool) {
	_, ok, err := w.st.CancelRequest(ctx, run)
	if err != nil {
		w.logger.Warn("standalone: cannot read a run's cancel request", "run", run, "error_class", errorClass(err))
		w.fatal = w.fatal || errors.Is(err, store.ErrUnusable)
		return false, false
	}
	return ok, true
}

// done records an activation's result. During a shutdown, a run left
// unfinished counts against the exit code; otherwise it is retried after a
// delay (ADR 0017, items 17 and 22).
func (w *watcher) done(r *result, shuttingDown bool) {
	instance := r.Instance
	delete(w.inflight, instance)
	if w.unslotted[instance] {
		delete(w.unslotted, instance)
	} else {
		w.slots.release()
	}
	w.locks.unlock(instance)
	if r.Fatal {
		w.fatal = true
	}
	switch {
	case !r.interrupted():
		delete(w.backoff, instance)
		delete(w.notBefore, instance)
	case shuttingDown:
		w.interrupted++
	case errors.Is(r.Err, agent.ErrNotActivatable):
		w.refused[r.Run] = true
	default:
		d := min(max(w.backoff[instance]*2, minRetryDelay), maxRetryDelay)
		w.backoff[instance] = d
		w.notBefore[instance] = time.Now().Add(d)
	}
}

func scanErrorClass(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not_exist"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	}
	return "other"
}

func inputErrorClass(err error) string {
	if errors.Is(err, errTooLarge) {
		return "too_large"
	}
	return scanErrorClass(err)
}
