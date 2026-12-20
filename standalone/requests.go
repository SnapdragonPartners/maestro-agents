package standalone

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// OpenRequest is a request waiting for an answer, without its body.
type OpenRequest struct {
	OpenedAt time.Time `json:"opened_at"`
	ID       string    `json:"id"`
	Run      string    `json:"run"`
	Instance string    `json:"instance"`
	// Agent is the configured agent whose run opened it.
	Agent   string `json:"agent"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Handler string `json:"handler"`
	// Answerable is false when the program no longer submits the handler:
	// nothing here can act on an answer.
	Answerable bool `json:"answerable"`
}

// OpenRequestPage is a page of the open requests, oldest first.
type OpenRequestPage struct {
	// Next is the cursor for the page after this one, to pass as after: the
	// last request checked, which may not be the last returned (ADR 0034,
	// item 14). Empty when none was checked.
	Next     string        `json:"next"`
	Requests []OpenRequest `json:"requests"`
	// Total is an estimate: every open request known, those closed since
	// and not yet checked included.
	Total int `json:"total"`
	// More says whether others follow the request Next names. A page may
	// be short, or empty, with more to follow.
	More bool `json:"more"`
	// Complete is false while there may be requests not known yet: until
	// Run has read the runs there were at its start, and while one cannot
	// be read.
	Complete bool `json:"complete"`
}

// requestKey is what closes a request: a run of its instance with its ID
// as the trigger ID.
type requestKey struct{ instance, id string }

// looking is what a look in progress must allow for: the requests answered
// meanwhile, and whether one's answer became uncertain.
type looking struct {
	answered map[requestKey]bool
	unsure   bool
}

// requestIndex is the app host's open requests, in memory and never stored
// (ADR 0032, item 21): built from the records by the walk Run starts, and
// kept by looking at each run again when its activation ends and dropping
// a request when the run that answers it is made.
type requestIndex struct {
	// open holds them by the run that opened them, then by ID.
	open map[string]map[string]OpenRequest
	// active counts the activations in progress, by run: their records may
	// hold requests not looked at yet.
	active map[string]int
	// unread are runs whose requests could not be read, to be read again.
	unread map[string]bool
	// looking has what happened to a run since the look at it in progress
	// began, which what that look read may not show.
	looking map[string]*looking
	// looks holds one look at a run at a time: what an older reading found
	// must not replace what a newer one did.
	looks  instanceLocks
	mu     sync.Mutex
	walked bool
}

func newRequestIndex() *requestIndex {
	return &requestIndex{open: map[string]map[string]OpenRequest{}, active: map[string]int{}, unread: map[string]bool{}, looking: map[string]*looking{}}
}

// answered drops a request whose run now exists: one of that instance, as
// another may use the same trigger ID. It does nothing on a nil index, ADR
// 0017's host's.
func (x *requestIndex) answered(instance, id string) {
	if x == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	run := runOfRequest(id)
	if l := x.looking[run]; l != nil {
		l.answered[requestKey{instance, id}] = true
	}
	if x.open[run][id].Instance != instance {
		return
	}
	delete(x.open[run], id)
	if len(x.open[run]) == 0 {
		delete(x.open, run)
	}
}

// unsure has a request's run looked at again, when the store could not say
// whether its answer's run was made.
func (x *requestIndex) unsure(id string) {
	if x == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	// Only one known here: a submission's own trigger ID may have the shape
	// of a request's, and name a run there never was.
	run := runOfRequest(id)
	_, known := x.open[run][id]
	l := x.looking[run]
	if l != nil {
		l.unsure = true
	}
	if known || l != nil {
		x.unread[run] = true
	}
}

// runOfRequest is the run that opened a request, from its ID,
// "<run>.<step>.<n>"; empty for an ID of another shape.
func runOfRequest(id string) string {
	for range 2 {
		i := strings.LastIndexByte(id, '.')
		if i < 0 {
			return ""
		}
		id = id[:i]
	}
	return id
}

// activating marks a run active until the returned function is called,
// which looks at its requests first, so a reader that finds the run no
// longer active finds its requests in the index.
func (h *host) activating(ctx context.Context, run string) (done func()) {
	x := h.requests
	if x == nil {
		return func() {}
	}
	x.mu.Lock()
	x.active[run]++
	x.mu.Unlock()
	return func() {
		h.look(ctx, run)
		x.mu.Lock()
		defer x.mu.Unlock()
		x.active[run]--
		if x.active[run] <= 0 {
			delete(x.active, run)
		}
	}
}

// look makes the index hold a run's open requests, and no others of it. It may be repeated. A run
// that cannot be read is kept to be read again.
func (h *host) look(ctx context.Context, run string) {
	x := h.requests
	err := x.looks.lock(ctx, run)
	if err == nil {
		defer x.looks.unlock(run)
		err = h.reconcile(ctx, run)
	}
	if err == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.unread[run] = true
	if ctx.Err() == nil {
		h.logger.Warn("standalone: cannot read a run's requests; tried again later", "run", run, "error_class", errorClass(err))
	}
}

// reconcile replaces a run's entries with what its record and the store
// say, less what was answered while they were read. The caller holds the
// run's turn.
func (h *host) reconcile(ctx context.Context, run string) error {
	x := h.requests
	l := &looking{answered: map[requestKey]bool{}}
	x.mu.Lock()
	x.looking[run] = l
	x.mu.Unlock()
	open, err := h.openRequestsOf(ctx, run)
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.looking, run)
	if err != nil {
		return err
	}
	now := map[string]OpenRequest{}
	for i := range open {
		if !l.answered[requestKey{open[i].Instance, open[i].ID}] {
			now[open[i].ID] = open[i]
		}
	}
	delete(x.open, run)
	if len(now) > 0 {
		x.open[run] = now
	}
	// Only now: until these are in, the list is not complete.
	if !l.unsure {
		delete(x.unread, run)
	}
	return nil
}

// openRequestsOf reads a run's open requests from its record: none for a
// run this host does not serve, whose requests it could not answer.
func (h *host) openRequestsOf(ctx context.Context, id string) ([]OpenRequest, error) {
	run, err := h.st.Run(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read run %s: %w", id, err)
	}
	if !h.serves(run.Instance, run.AgentType) {
		return nil, nil
	}
	a, _ := h.agentOf(run.Instance)
	var out []OpenRequest
	err = agent.ScanRequests(ctx, h.st, id, func(r *agent.Request) error {
		open, oerr := agent.RequestOpen(ctx, h.st, r)
		if oerr == nil && open {
			out = append(out, OpenRequest{
				OpenedAt: r.OpenedAt, ID: r.ID, Run: r.Run, Instance: r.Instance, Agent: a.name,
				Kind: r.Kind, Title: r.Title, Handler: r.Handler, Answerable: h.submitted[r.Handler],
			})
		}
		return oerr //nolint:wrapcheck // names the request
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // names the run
	}
	return out, nil
}

// indexRequests reads every run there is once, then, until ctx ends, the
// ones that could not be read, again at each tick.
func (h *host) indexRequests(ctx context.Context, every time.Duration) {
	x := h.requests
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		x.mu.Lock()
		walked := x.walked
		again := sortedKeys(x.unread)
		x.mu.Unlock()
		for _, run := range again {
			if ctx.Err() != nil {
				return
			}
			h.look(ctx, run)
		}
		if !walked {
			h.walkRuns(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// walkRuns looks at every run in the store. Runs made after the listing
// are looked at when their activations end.
func (h *host) walkRuns(ctx context.Context) {
	l, ok := h.st.(store.RunLister)
	if !ok {
		return // never complete; the app host's store is one
	}
	ids, err := l.RunIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.logger.Warn("standalone: cannot list the runs; tried again later", "error_class", errorClass(err))
		}
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		h.look(ctx, id)
	}
	h.requests.mu.Lock()
	defer h.requests.mu.Unlock()
	h.requests.walked = true
}

// maxChecked bounds the requests a page checks, in pages' sizes: a page
// reads on past requests found closed or answered until it is full or it
// has checked this many times its size (ADR 0034, item 14).
const maxChecked = 4

// OpenRequests returns a page of the workspace's open requests, oldest
// first: at most limit (all for zero) of those after the request after
// names, empty for the first page. That request may have been answered or
// closed since; one that names no request of a run the workspace serves
// is ErrNoRequest, as Request has it.
//
// Each request is checked for a run under its ID before it is returned
// (ADR 0034, item 14): one answered, taken or closed, a closure not yet
// ended included, is dropped, here and from the index, since a closure
// runs no activation that would drop it. A page reads on past those
// until it has limit requests or has checked maxChecked times limit (no
// bound for zero), so it may be short, or empty, with More set: page by
// Next, never by the last request returned.
func (ws *Workspace) OpenRequests(ctx context.Context, after string, limit int) (OpenRequestPage, error) {
	if limit < 0 {
		return OpenRequestPage{}, fmt.Errorf("%w: negative limit", ErrInvalid)
	}
	all, complete, err := ws.h.openRequests(ctx)
	if err != nil {
		return OpenRequestPage{}, err
	}
	page := OpenRequestPage{Total: len(all), Complete: complete}
	if after != "" {
		last, err := ws.h.request(ctx, after)
		if err != nil {
			return OpenRequestPage{}, err
		}
		i, found := slices.BinarySearchFunc(all, &last, func(r OpenRequest, l *agent.Request) int { //nolint:gocritic // hugeParam: the signature is slices'
			return byOpening(r.OpenedAt, r.ID, l.OpenedAt, l.ID)
		})
		if found {
			i++
		}
		all = all[i:]
	}
	page.Requests = []OpenRequest{}
	bound := math.MaxInt // a limit too large to multiply checks them all
	if limit > 0 && limit <= math.MaxInt/maxChecked {
		bound = maxChecked * limit
	}
	for i := range all {
		if limit > 0 && (len(page.Requests) == limit || i == bound) {
			page.More = true
			break
		}
		r := &all[i]
		_, taken, err := ws.h.st.RunByTrigger(ctx, r.Instance, r.ID)
		if err != nil {
			return OpenRequestPage{}, fmt.Errorf("standalone: read request %q: %w", r.ID, err)
		}
		page.Next = r.ID
		if taken {
			ws.h.requests.answered(r.Instance, r.ID)
			continue
		}
		page.Requests = append(page.Requests, *r)
	}
	return page, nil
}

// byOpening orders requests by opening time, then ID.
func byOpening(at time.Time, id string, otherAt time.Time, otherID string) int {
	if c := at.Compare(otherAt); c != 0 {
		return c
	}
	return strings.Compare(id, otherID)
}

// openRequests is every open request known, in order, and whether that is
// all of them. The active runs are taken before the index is: a run that
// ends in between is in the index by then (activating).
func (h *host) openRequests(ctx context.Context) ([]OpenRequest, bool, error) {
	x := h.requests
	x.mu.Lock()
	active := sortedKeys(x.active)
	x.mu.Unlock()
	found := map[string]OpenRequest{}
	complete := true
	for _, run := range active {
		open, err := h.openRequestsOf(ctx, run)
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, fmt.Errorf("standalone: read the open requests: %w", cerr)
		}
		if err != nil {
			complete = false
			continue
		}
		for i := range open {
			found[open[i].ID] = open[i]
		}
	}
	x.mu.Lock()
	for _, reqs := range x.open {
		maps.Copy(found, reqs)
	}
	complete = complete && x.walked && len(x.unread) == 0
	x.mu.Unlock()
	out := make([]OpenRequest, 0, len(found))
	for _, r := range found { //nolint:gocritic // rangeValCopy: copied into the result
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b OpenRequest) int { //nolint:gocritic // hugeParam: the signature is slices'
		return byOpening(a.OpenedAt, a.ID, b.OpenedAt, b.ID)
	})
	return out, complete, nil
}
