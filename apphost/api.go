package apphost

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/strictjson"
)

// The sizes of a page of runs, whose every status reads its run's record,
// and of open requests.
const (
	runsPerPage     = 25
	requestsPerPage = 50
	maxPerPage      = 100
)

// query reads a request's query: known names, each at most once.
func query(r *request, names ...string) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, &refusal{"the query does not parse", http.StatusBadRequest}
	}
	for name, values := range q {
		if len(values) != 1 || !slices.Contains(names, name) {
			return nil, &refusal{"the query has an unknown or repeated name", http.StatusBadRequest}
		}
	}
	return q, nil
}

// limitOf reads a page's size.
func limitOf(q url.Values, def int) (int, error) {
	if !q.Has("limit") {
		return def, nil
	}
	n, err := strconv.Atoi(q.Get("limit"))
	if err != nil || n < 1 {
		return 0, &refusal{"limit is a number from 1", http.StatusBadRequest}
	}
	return min(n, maxPerPage), nil
}

// runStatuses are the statuses runs are listed by, in the order a page
// offers them.
func runStatuses() []store.Status {
	return []store.Status{store.StatusRunnable, store.StatusSucceeded, store.StatusFailed, store.StatusCancelled}
}

// runList is a page of an agent's runs, newest first.
type runList struct {
	// Next is the cursor of the page after this, empty on the last.
	Next string                 `json:"next"`
	Runs []standalone.RunStatus `json:"runs"`
	More bool                   `json:"more"`
}

// runs reads the page of runs a query asks for.
func (s *server) runs(ws *standalone.Workspace, r *request, q url.Values) (*runList, error) {
	limit, err := limitOf(q, runsPerPage)
	if err != nil {
		return nil, err
	}
	rq := store.RunQuery{Newest: true, Limit: limit, After: q.Get("after")}
	if q.Has("status") {
		st := store.Status(q.Get("status"))
		if !slices.Contains(runStatuses(), st) {
			return nil, &refusal{"no such status", http.StatusBadRequest}
		}
		rq.Status = []store.Status{st}
	}
	page, more, err := ws.Runs(r.Context(), q.Get("agent"), rq)
	if err != nil {
		return nil, err //nolint:wrapcheck // failure maps it
	}
	out := &runList{Runs: make([]standalone.RunStatus, 0, len(page)), More: more}
	for i := range page {
		st, err := ws.Status(r.Context(), page[i].ID)
		if err != nil {
			return nil, err //nolint:wrapcheck // failure maps it
		}
		out.Runs = append(out.Runs, st)
		if more {
			out.Next = page[i].ID
		}
	}
	return out, nil
}

func (s *server) apiRuns(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "agent", "status", "after", "limit")
	if err == nil && !q.Has("agent") {
		err = &refusal{"name an agent", http.StatusBadRequest}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	page, err := s.runs(ws, r, q)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusOK, page)
}

func (s *server) apiRun(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	st, err := ws.Status(r.Context(), r.ids["run"])
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusOK, st)
}

// apiStop asks a run to stop: 202, since its own next commit ends it, or
// 200 when it had already ended. The run is in the path, so no body is read.
func (s *server) apiStop(w http.ResponseWriter, r *request) {
	if s.workspace(w, r) == nil {
		return
	}
	st, err := s.h.cancelRun(r.Context(), r.ids["run"])
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusAccepted
	if !st.Recorded {
		status = http.StatusOK
	}
	s.json(w, status, st)
}

func (s *server) apiRequests(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "after", "limit")
	if err != nil {
		s.fail(w, err)
		return
	}
	limit, err := limitOf(q, requestsPerPage)
	if err != nil {
		s.fail(w, err)
		return
	}
	page, err := ws.OpenRequests(r.Context(), q.Get("after"), limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusOK, page)
}

func (s *server) apiRequest(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	req, err := ws.Request(r.Context(), r.ids["request"])
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusOK, req)
}

// apiRespond takes an answer: 202, since its run has yet to act on it.
func (s *server) apiRespond(w http.ResponseWriter, r *request) {
	if s.workspace(w, r) == nil {
		return
	}
	var body struct {
		Operator string          `json:"operator"`
		Value    json.RawMessage `json:"value"`
	}
	if err := readJSON(r.Request, &body); err != nil {
		s.fail(w, err)
		return
	}
	if body.Value == nil {
		s.fail(w, &refusal{"the body has no value", http.StatusBadRequest})
		return
	}
	acc, err := s.h.answer(r.Context(), r.sess, standalone.Answer{Request: r.ids["request"], Operator: body.Operator, Value: body.Value})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusAccepted, acc)
}

// readJSON reads a request's body, one JSON value decoded strictly.
func readJSON(r *http.Request, v any) error {
	ct := r.Header.Values("Content-Type")
	if len(ct) != 1 {
		return &refusal{"the body has one Content-Type", http.StatusUnsupportedMediaType}
	}
	if mt, _, err := mime.ParseMediaType(ct[0]); err != nil || mt != "application/json" {
		return &refusal{"the body is application/json", http.StatusUnsupportedMediaType}
	}
	data, err := io.ReadAll(r.Body)
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return &refusal{"the body is too large", http.StatusRequestEntityTooLarge}
	}
	if err != nil {
		return &refusal{"the body did not arrive whole", http.StatusBadRequest}
	}
	if err = strictjson.Decode(data, v); err != nil {
		return &refusal{"the body is not what this route takes: " + err.Error(), http.StatusBadRequest}
	}
	return nil
}
