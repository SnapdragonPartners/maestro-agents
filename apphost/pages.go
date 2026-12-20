package apphost

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

const (
	// homeRequests is how many open requests the home page shows, and
	// homeRuns how many of each agent's runs.
	homeRequests = 10
	homeRuns     = 5
	// maxInline bounds the artifacts' text a page shows, all together.
	maxInline = 256 << 10
)

// homeView is the home page: what waits for a person, then each agent.
type homeView struct {
	Agents   []homeAgent
	Requests standalone.OpenRequestPage
}

type homeAgent struct {
	agentView
	Runs []standalone.RunStatus
}

func (s *server) home(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	var v homeView
	var err error
	if v.Requests, err = ws.OpenRequests(r.Context(), "", homeRequests); err != nil {
		s.failPage(w, err)
		return
	}
	for _, a := range s.agents(ws) { //nolint:gocritic // rangeValCopy: a few agents
		page, err := s.runs(ws, r, url.Values{"agent": {a.Name}, "limit": {strconv.Itoa(homeRuns)}})
		if err != nil {
			s.failPage(w, err)
			return
		}
		v.Agents = append(v.Agents, homeAgent{a, page.Runs})
	}
	s.render(w, http.StatusOK, "home", &view{Title: "Agents", Data: v})
}

// requestsView is a page of the open requests.
type requestsView struct {
	standalone.OpenRequestPage
}

func (s *server) requestsPage(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "after")
	if err != nil {
		s.failPage(w, err)
		return
	}
	var v requestsView
	if v.OpenRequestPage, err = ws.OpenRequests(r.Context(), q.Get("after"), requestsPerPage); err != nil {
		s.failPage(w, err)
		return
	}
	s.render(w, http.StatusOK, "requests", &view{Title: "Waiting for you", Data: v})
}

// runsView is a page of one agent's runs.
type runsView struct {
	*runList
	Agent, Status string
	Agents        []standalone.AgentInfo
	Statuses      []store.Status
}

func (s *server) runsPage(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "agent", "status", "after")
	if err != nil {
		s.failPage(w, err)
		return
	}
	agents := ws.Agents()
	if !q.Has("agent") && len(agents) > 0 {
		q.Set("agent", agents[0].Name)
	}
	page, err := s.runs(ws, r, q)
	if err != nil {
		s.failPage(w, err)
		return
	}
	s.render(w, http.StatusOK, "runs", &view{Title: "Runs", Data: runsView{
		runList: page, Agent: q.Get("agent"), Status: q.Get("status"), Agents: agents,
		Statuses: runStatuses(),
	}})
}

// runView is a run's page.
type runView struct {
	standalone.RunStatus
	// CanStop is false for a run that has ended or is being stopped.
	CanStop bool
}

// run reads the run a page is about, or answers the request itself and
// returns nil.
func (s *server) run(w http.ResponseWriter, r *request) *runView {
	ws := s.workspace(w, r)
	if ws == nil {
		return nil
	}
	st, err := ws.Status(r.Context(), r.ids["run"])
	if err != nil {
		s.failPage(w, err)
		return nil
	}
	return &runView{RunStatus: st, CanStop: !ended(st.Phase) && st.Phase != agent.PhaseStopping}
}

func (s *server) runPage(w http.ResponseWriter, r *request) {
	v := s.run(w, r)
	if v == nil {
		return
	}
	title := v.Input
	if title == "" {
		title = "Run"
	}
	s.render(w, http.StatusOK, "run", &view{Title: title, Refresh: !ended(v.Phase), Data: v})
}

// stopPage asks whether to stop a run, which cannot be undone.
func (s *server) stopPage(w http.ResponseWriter, r *request) {
	v := s.run(w, r)
	switch {
	case v == nil:
	case !v.CanStop:
		redirect(w, "/runs/"+v.Run) // which says why
	default:
		s.render(w, http.StatusOK, "stop", &view{Title: "Stop this run?", CSRF: r.sess.csrf, Data: v})
	}
}

func (s *server) stopSubmit(w http.ResponseWriter, r *request) {
	if s.workspace(w, r) == nil {
		return
	}
	st, err := s.h.cancelRun(r.Context(), r.ids["run"])
	if err != nil {
		s.failPage(w, err)
		return
	}
	redirect(w, "/runs/"+st.Run)
}

func ended(p agent.Phase) bool {
	return p == agent.PhaseSucceeded || p == agent.PhaseFailed || p == agent.PhaseCancelled
}

// requestView is a request's page: its body, and the form to answer it.
type requestView struct {
	Form             *answerForm
	Errors, Operator string
	Blocks           []blockView
	Cites            []citeView
	standalone.RequestStatus
	// Newer says the body is of a version this program does not know, and
	// Long that it is too long to draw.
	Newer, Long bool
}

// blockView is a display block as a page draws it.
type blockView struct {
	Artifact *artifactLink
	// Code is a code block's text; without it, Artifact is linked.
	Code string
	Rows []*rowView
	blocks.Block
	// Unread says the artifact could not be read to be shown.
	Unread bool
}

// rowView is a table's row. Its cells are looked up as the page is drawn:
// a short request can have millions, all empty, and the page's bound must
// stop them before they are made.
type rowView struct {
	row      *blocks.Row
	Cites    []int
	Controls []*control
}

// Cell is the row's text in a column, empty if it gives none.
func (r *rowView) Cell(column string) string { return r.row.Cells[column] }

// citeView is a citation, drawn once and referred to by its number: a
// table may cite one in every row.
type citeView struct {
	Artifact                   *artifactLink
	Label, Document, URL, Host string
	N, Page                    int
}

type artifactLink struct{ Run, Digest, Name string }

func (s *server) requestPage(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "raw")
	if err != nil {
		s.failPage(w, err)
		return
	}
	req, err := ws.Request(r.Context(), r.ids["request"])
	if err != nil {
		s.failPage(w, err)
		return
	}
	s.showRequest(w, r, ws, http.StatusOK, &requestView{RequestStatus: req, Form: formOf(&req, q.Has("raw")), Operator: s.sessions.operator(r.sess)})
}

// formOf is a request's form, nil when it cannot be answered here.
func formOf(req *standalone.RequestStatus, raw bool) *answerForm {
	if req.AnsweredBy != "" || req.ClosedBy != "" || !req.Answerable || req.BlocksVersion != blocks.Version {
		return nil
	}
	return newAnswerForm(req.ResponseSchema, req.Body, raw)
}

// requestSubmit takes the form. A refused answer comes back with
// everything that was entered.
func (s *server) requestSubmit(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	req, err := ws.Request(r.Context(), r.ids["request"])
	if err != nil {
		s.failPage(w, err)
		return
	}
	if req.AnsweredBy != "" || req.ClosedBy != "" {
		redirect(w, "/requests/"+req.ID) // which says so
		return
	}
	v := &requestView{RequestStatus: req, Form: formOf(&req, r.form.Has(fieldRaw)), Operator: r.form.Get(fieldOperator)}
	if v.Form == nil {
		s.failPage(w, standalone.ErrInvalid)
		return
	}
	value, err := v.Form.read(r.form)
	var mistake *errForm
	if err != nil && (errors.As(err, new(*refusal)) || !errors.As(err, &mistake)) {
		s.failPage(w, err)
		return
	}
	if err != nil {
		v.Errors = clip(err.Error())
		s.showRequest(w, r, ws, http.StatusUnprocessableEntity, v)
		return
	}
	acc, err := s.h.answer(r.Context(), r.sess, standalone.Answer{Request: req.ID, Operator: v.Operator, Value: value})
	if errors.Is(err, standalone.ErrRequestClosed) {
		redirect(w, "/requests/"+req.ID) // closed meanwhile, which it now says
		return
	}
	if err != nil {
		var status int
		status, v.Errors = s.failure(err)
		s.showRequest(w, r, ws, status, v)
		return
	}
	redirect(w, "/runs/"+acc.Run)
}

func (s *server) showRequest(w http.ResponseWriter, r *request, ws *standalone.Workspace, status int, v *requestView) {
	v.Newer = v.BlocksVersion != blocks.Version
	if !v.Newer {
		if err := s.drawBody(r, ws, v); err != nil {
			s.failPage(w, err)
			return
		}
	}
	page := &view{Title: v.Title, CSRF: r.sess.csrf, Data: v}
	b, err := s.draw("request", page)
	if errors.Is(err, errLongPage) {
		// A body of empty cells is short as stored and long as a page. The
		// request can still be answered, in JSON, its body read as stored.
		v.Long, v.Blocks, v.Cites = true, nil, nil
		if v.Form != nil {
			v.Form = &answerForm{Schema: v.Form.Schema, Text: v.Form.Text, Raw: true, Only: true}
		}
		b, err = s.draw("request", page)
	}
	s.send(w, status, "request", b, err)
}

// drawBody makes the views of a request's blocks. Everything in them is an
// agent's: the templates escape it.
func (s *server) drawBody(r *request, ws *standalone.Workspace, v *requestView) error {
	st, err := ws.Status(r.Context(), v.Run)
	if err != nil {
		return err //nolint:wrapcheck // failure maps it
	}
	names := map[string]string{}
	for _, a := range st.Artifacts {
		if _, ok := names[a.Digest]; !ok {
			names[a.Digest] = a.Name
		}
	}
	link := func(digest string) *artifactLink {
		if digest == "" {
			return nil
		}
		return &artifactLink{Run: v.Run, Digest: digest, Name: names[digest]}
	}
	numbers := v.drawCites(link)
	inline := maxInline
	for i := range v.Body {
		b := &v.Body[i]
		bv := blockView{Block: *b, Code: b.Text}
		switch b.Type {
		case blocks.TypeCitation:
			continue
		case blocks.TypeTable:
			bv.Rows = tableRows(b, numbers, v.Form)
		case blocks.TypeCode:
			if b.Artifact != "" {
				bv.Artifact = link(b.Artifact)
				if bv.Code, err = s.inlineText(r, ws, &st, b.Artifact, inline); err != nil {
					// The request can be answered without it, and the person
					// told: the rest of the page stands.
					s.h.logger.Warn("apphost: an artifact cannot be shown", "run", v.Run, "digest", b.Artifact, "error", err)
					bv.Unread = true
				}
				inline -= len(bv.Code)
			}
		}
		v.Blocks = append(v.Blocks, bv)
	}
	return nil
}

// drawCites numbers the body's citations, by ID.
func (v *requestView) drawCites(link func(digest string) *artifactLink) map[string]int {
	numbers := map[string]int{}
	for i := range v.Body {
		b := &v.Body[i]
		if b.Type != blocks.TypeCitation {
			continue
		}
		c := citeView{N: len(v.Cites) + 1, Label: b.Label, Document: b.Source.Document, Artifact: link(b.Source.Artifact), Page: b.Source.Page}
		if u, err := url.Parse(b.Source.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			c.URL, c.Host = b.Source.URL, u.Host
		}
		numbers[b.ID] = c.N
		v.Cites = append(v.Cites, c)
	}
	return numbers
}

func tableRows(b *blocks.Block, numbers map[string]int, f *answerForm) []*rowView {
	out := make([]*rowView, 0, len(b.Rows))
	for i := range b.Rows {
		row := &b.Rows[i]
		rv := &rowView{row: row}
		for _, c := range row.Citations {
			rv.Cites = append(rv.Cites, numbers[c])
		}
		if f != nil && b.AnswerPerRow {
			rv.Controls = f.Rows[b.ID][row.ID]
		}
		out = append(out, rv)
	}
	return out
}

// inlineText is an artifact's text if it is text of at most limit bytes,
// and empty otherwise, for a link to be shown instead.
func (s *server) inlineText(r *request, ws *standalone.Workspace, st *standalone.RunStatus, digest string, limit int) (string, error) {
	a, rc, err := published(r.Context(), ws, st, digest, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	if a.Size > int64(limit) {
		return "", nil
	}
	// The size is the record's word; the read keeps to the limit itself.
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return "", err //nolint:wrapcheck // failure logs it
	}
	if len(data) > limit || !utf8.Valid(data) {
		return "", nil
	}
	return string(data), nil
}
