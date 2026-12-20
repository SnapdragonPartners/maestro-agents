package apphost

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/style.css
var styleCSS []byte

// maxBody bounds a request's body, and maxAnswerBody one that carries an
// answer: URL encoding can triple a value, so whatever fits maxValue fits.
const (
	maxBody       = 64 << 10
	maxAnswerBody = 4 << 20
)

// maxPage bounds a page made in memory, whatever made it long: what it
// shows is an agent's.
const maxPage = 16 << 20

// policy is who a route answers.
type policy int

const (
	// policyPublic answers anyone who passes the Host check.
	policyPublic policy = iota + 1
	// policyPage answers a session.
	policyPage
	// policyAPI answers the bearer token, or a session.
	policyAPI
)

// route is one path of the server: who it answers and how. A path's
// segments in braces are parameters (idSegment). GET also serves HEAD
// unless noHead. The table is the only way to register a
// handler, so none exists without a policy.
type route struct {
	get, post handler
	// mount is a bundle's renderer's: every method, and every path under it.
	mount handler
	// form is what a page's POST body must hold, beside its CSRF token.
	form formSpec
	// body bounds the request's body: maxBody for zero.
	body   int64
	policy policy
	noHead bool
}

// handler answers a request that passed its route's checks.
type handler func(w http.ResponseWriter, r *request)

// request is a request that passed its route's checks: its session, nil
// for a public route or a bearer token's, and a page's parsed POST form.
type request struct {
	*http.Request
	sess *session
	form url.Values
	// ids are the path's parameters.
	ids map[string]string
}

// server answers the process's HTTP requests.
type server struct {
	h      *process
	pages  *template.Template
	routes map[string]route
	// mounts are the bundles' renderers, by bundle, once there is a
	// workspace.
	mounts atomic.Pointer[map[string]*renderer]
	token  string
	hosts  []string
	// options are what setup offers, in a process that started in setup.
	options  standalone.SetupOptions
	sessions sessions
	setup    setupGate
}

func newServer(h *process, token, addr string) (*server, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("the address %q: %w", addr, err)
	}
	pages, err := template.New("pages").Funcs(template.FuncMap{"stamp": stamp, "size": sizeOf, "noAnswer": func() string { return noAnswer }}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("templates: %w", err)
	}
	hosts := []string{addr, net.JoinHostPort("localhost", port)}
	if port == "80" {
		// HTTP's own port, which a browser leaves out of Host and Origin.
		hosts = append(hosts, strings.TrimSuffix(addr, ":80"), "localhost")
	}
	s := &server{
		h: h, token: token, pages: pages, hosts: hosts,
		sessions: sessions{m: map[string]*session{}, cookie: cookiePrefix + port},
	}
	s.routes = map[string]route{
		"/healthz":          {policy: policyPublic, get: s.healthz},
		"/static/style.css": {policy: policyPublic, get: s.style},
		mountPath:           {policy: policyPage, mount: s.renderBundle, body: maxAnswerBody},
		// A sign-in opens a session, so a HEAD must not.
		"/auth/session": {policy: policyPublic, get: s.signIn, noHead: true},
		"/":             {policy: policyPage, get: s.home},
		"/setup":        {policy: policyPage, get: s.setupPage, post: s.setupSubmit, form: formSpec{one: []string{fieldProvider, fieldModel, fieldKey}, many: []string{fieldAgent}}},
		"/requests":     {policy: policyPage, get: s.requestsPage},
		"/requests/{request}": {
			policy: policyPage, get: s.requestPage, post: s.requestSubmit, body: maxAnswerBody,
			form: formSpec{one: []string{fieldOperator}, prefix: fieldValue},
		},
		"/runs":                          {policy: policyPage, get: s.runsPage},
		"/runs/{run}":                    {policy: policyPage, get: s.runPage},
		"/runs/{run}/stop":               {policy: policyPage, get: s.stopPage, post: s.stopSubmit},
		"/runs/{run}/artifacts/{digest}": {policy: policyPage, get: s.download},

		"/api/agents":                        {policy: policyAPI, get: s.apiAgents},
		"/api/requests":                      {policy: policyAPI, get: s.apiRequests},
		"/api/requests/{request}":            {policy: policyAPI, get: s.apiRequest},
		"/api/requests/{request}/response":   {policy: policyAPI, post: s.apiRespond, body: maxAnswerBody},
		"/api/runs":                          {policy: policyAPI, get: s.apiRuns},
		"/api/runs/{run}":                    {policy: policyAPI, get: s.apiRun},
		"/api/runs/{run}/stop":               {policy: policyAPI, post: s.apiStop},
		"/api/runs/{run}/artifacts/{digest}": {policy: policyAPI, get: s.download},
	}
	return s, nil
}

// refusal is a request refused by a check.
type refusal struct {
	msg    string
	status int
}

func (e *refusal) Error() string { return e.msg }

// ServeHTTP makes every check there is before a route's handler runs (ADR
// 0022, items 6 and 8): the Host, against DNS rebinding; the path, exactly
// as sent, so no spelling of it picks another policy; the method; then the
// route's policy.
func (s *server) ServeHTTP(w http.ResponseWriter, hr *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	hd.Set("X-Content-Type-Options", "nosniff")
	// Not no-referrer, under which a browser sends "Origin: null" on this
	// server's own forms.
	hd.Set("Referrer-Policy", "same-origin")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Cache-Control", "no-store")
	if !slices.Contains(s.hosts, hr.Host) {
		http.Error(w, "unknown host", http.StatusMisdirectedRequest)
		return
	}
	path, _, _ := strings.Cut(hr.RequestURI, "?")
	rt, ids, ok := s.route(path)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	handle := rt.forMethod(hr.Method)
	if handle == nil {
		hd.Set("Allow", rt.allow())
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	hr.Body = http.MaxBytesReader(w, hr.Body, cmp.Or(rt.body, maxBody))
	r := &request{Request: hr, ids: ids}
	if err := s.check(&rt, r); err != nil {
		s.refuse(w, rt.policy, err)
		return
	}
	handle(w, r)
}

// route finds a path's route and the path's parameters. A path is matched
// as it was sent, segment by segment and never decoded, so no spelling of
// one is another.
func (s *server) route(path string) (route, map[string]string, bool) {
	if strings.Contains(path, "{") {
		return route{}, nil, false // a pattern is no path
	}
	if rt, ok := s.routes[path]; ok {
		return rt, nil, true
	}
	if name, ok := mounted(path); ok {
		return s.routes[mountPath], map[string]string{"bundle": name}, true
	}
	segs := strings.Split(path, "/")
	for pattern, rt := range s.routes {
		if rt.mount != nil {
			continue // matched above, or refused
		}
		if ids, ok := matchPath(strings.Split(pattern, "/"), segs); ok {
			return rt, ids, true
		}
	}
	return route{}, nil, false
}

// matchPath matches a path's segments against a pattern's. No two patterns
// match one path.
func matchPath(pattern, path []string) (map[string]string, bool) {
	if len(pattern) != len(path) {
		return nil, false
	}
	ids := map[string]string{}
	for i, p := range pattern {
		name, param := strings.CutPrefix(p, "{")
		switch {
		case !param && p != path[i]:
			return nil, false
		case param:
			if !idSegment(path[i]) {
				return nil, false
			}
			ids[strings.TrimSuffix(name, "}")] = path[i]
		}
	}
	return ids, true
}

// idSegment reports whether a path segment can be an ID the app host makes:
// 1 to 255 bytes of letters, digits, '.', '_' and '-', and not a dot
// segment.
func idSegment(s string) bool {
	if s == "" || len(s) > 255 || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func (rt *route) forMethod(m string) handler {
	switch {
	case rt.mount != nil:
		if slices.Contains(mountMethods(), m) {
			return rt.mount
		}
		return nil
	case m == http.MethodGet, m == http.MethodHead && !rt.noHead:
		return rt.get
	case m == http.MethodPost:
		return rt.post
	}
	return nil
}

// mountMethods are the methods a renderer may be asked.
func mountMethods() []string {
	return []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
}

func unsafeMethod(m string) bool { return m != http.MethodGet && m != http.MethodHead }

func (rt *route) allow() string {
	if rt.mount != nil {
		return strings.Join(mountMethods(), ", ")
	}
	var m []string
	if rt.get != nil {
		m = append(m, http.MethodGet)
		if !rt.noHead {
			m = append(m, http.MethodHead)
		}
	}
	if rt.post != nil {
		m = append(m, http.MethodPost)
	}
	return strings.Join(m, ", ")
}

// check applies a route's policy.
func (s *server) check(rt *route, r *request) error {
	unsafe := unsafeMethod(r.Method)
	switch rt.policy {
	case policyPublic:
		if unsafe {
			return &refusal{"not allowed", http.StatusForbidden}
		}
		return nil
	case policyAPI:
		// A header that is there decides, right or wrong: never the
		// cookie beside it. The token is no browser's to send unasked, so
		// it needs no Origin or CSRF check.
		if auth, ok := r.Header["Authorization"]; ok {
			return s.checkBearer(auth)
		}
	case policyPage:
	default:
		return &refusal{"not allowed", http.StatusForbidden}
	}
	if r.sess = s.sessions.of(r.Request); r.sess == nil {
		return &refusal{"unauthorized", http.StatusUnauthorized}
	}
	if !unsafe {
		return nil
	}
	return rt.checkUnsafe(r)
}

func (s *server) checkBearer(auth []string) error {
	if len(auth) == 1 {
		if token, ok := strings.CutPrefix(auth[0], "Bearer "); ok && same(token, s.token) {
			return nil
		}
	}
	return &refusal{"unauthorized", http.StatusUnauthorized}
}

// checkUnsafe checks a session's request that may change something: it
// came from this server's own pages, and carries the session's CSRF token,
// in a page's form (which it parses) or the API's header.
func (rt *route) checkUnsafe(r *request) error {
	if o, ok := r.Header["Origin"]; ok && (len(o) != 1 || o[0] != "http://"+r.Host) {
		return &refusal{"cross-origin request refused", http.StatusForbidden}
	}
	if rt.policy == policyAPI {
		if t := r.Header.Values("X-CSRF-Token"); len(t) != 1 || !same(t[0], r.sess.csrf) {
			return &refusal{"missing or wrong X-CSRF-Token", http.StatusForbidden}
		}
		return nil
	}
	if rt.mount != nil {
		t, err := formToken(r.Request)
		if err == nil && !same(t, r.sess.csrf) {
			err = &refusal{"the form has expired: reload the page", http.StatusForbidden}
		}
		return err
	}
	var err error
	if r.form, err = rt.form.read(r.Request); err != nil {
		return err
	}
	if !same(r.form.Get(fieldCSRF), r.sess.csrf) {
		return &refusal{"the form has expired: reload the page", http.StatusForbidden}
	}
	return nil
}

func (s *server) refuse(w http.ResponseWriter, p policy, err error) {
	status := http.StatusInternalServerError
	var rf *refusal
	if errors.As(err, &rf) {
		status = rf.status
	}
	switch {
	case p == policyAPI:
		s.json(w, status, apiError{Error: err.Error()})
	case status == http.StatusUnauthorized:
		s.render(w, status, "signin", &view{Title: "Sign in"})
	default:
		http.Error(w, err.Error(), status)
	}
}

// fieldCSRF is the form field of a session's CSRF token.
const fieldCSRF = "csrf"

// formSpec names a form's fields: those given exactly once, those that may
// repeat, and the prefix of those given once or not at all, which the
// handler judges.
type formSpec struct {
	prefix    string
	one, many []string
}

// read parses a form from the request's body alone: never the URL's
// query, which FormValue would merge in, so a key or token there counts
// for nothing.
func (f *formSpec) read(r *http.Request) (url.Values, error) {
	ct := r.Header.Values("Content-Type")
	if len(ct) != 1 {
		return nil, &refusal{"a form has one Content-Type", http.StatusUnsupportedMediaType}
	}
	if mt, _, err := mime.ParseMediaType(ct[0]); err != nil || mt != "application/x-www-form-urlencoded" {
		return nil, &refusal{"a form is application/x-www-form-urlencoded", http.StatusUnsupportedMediaType}
	}
	body, err := io.ReadAll(r.Body)
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return nil, &refusal{"the form is too large", http.StatusRequestEntityTooLarge}
	}
	if err != nil {
		return nil, &refusal{"the form did not arrive whole", http.StatusBadRequest}
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, &refusal{"the form does not parse", http.StatusBadRequest}
	}
	if err = f.check(form); err != nil {
		return nil, err
	}
	return form, nil
}

func (f *formSpec) check(form url.Values) error {
	for name, values := range form {
		once := name == fieldCSRF || slices.Contains(f.one, name) || f.prefix != "" && strings.HasPrefix(name, f.prefix)
		// json.Marshal would replace what is not UTF-8 and change an answer.
		if !utf8.ValidString(name) || slices.ContainsFunc(values, func(v string) bool { return !utf8.ValidString(v) }) {
			return &refusal{"the form is not UTF-8", http.StatusBadRequest}
		}
		if !once && !slices.Contains(f.many, name) || once && len(values) != 1 {
			return &refusal{"the form has an unknown or repeated field", http.StatusBadRequest}
		}
	}
	for _, name := range append([]string{fieldCSRF}, f.one...) {
		if !form.Has(name) {
			return &refusal{"the form is missing a field", http.StatusBadRequest}
		}
	}
	return nil
}

// view is a page's data.
type view struct {
	Data  any
	Title string
	CSRF  string
	// Refresh reloads the page every few seconds: never one with a form.
	Refresh bool
}

func (s *server) render(w http.ResponseWriter, status int, name string, v *view) {
	b, err := s.draw(name, v)
	s.send(w, status, name, b, err)
}

// send answers with a page draw made, or with why it could not.
func (s *server) send(w http.ResponseWriter, status int, name string, b *pageBuffer, err error) {
	if errors.Is(err, errLongPage) {
		http.Error(w, "this page is too long to show; the same content is served under /api/", http.StatusInternalServerError)
		return
	}
	if err != nil {
		s.h.logger.Error("apphost: a page does not render", "page", name, "error", err)
		http.Error(w, "the page could not be made", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

// draw makes a page in memory; errLongPage is one past maxPage.
func (s *server) draw(name string, v *view) (*pageBuffer, error) {
	b := &pageBuffer{max: maxPage}
	return b, s.pages.ExecuteTemplate(b, name, v) //nolint:wrapcheck // render logs it
}

var errLongPage = errors.New("the page is too long")

// pageBuffer is a page being made, of at most max bytes.
type pageBuffer struct {
	bytes.Buffer
	max int
}

func (b *pageBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errLongPage
	}
	return b.Buffer.Write(p) //nolint:wrapcheck // never fails
}

type apiError struct {
	Error string `json:"error"`
	// Class names the refusal when its status is not enough to tell it
	// apart: request_closed.
	Class string `json:"class,omitempty"`
}

func (s *server) json(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.h.logger.Error("apphost: an answer does not encode", "error", err)
		status, b = http.StatusInternalServerError, []byte(`{"error":"the answer could not be made"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func (s *server) healthz(w http.ResponseWriter, _ *request) {
	s.json(w, http.StatusOK, struct {
		Version string `json:"version"`
		Store   string `json:"store"`
	}{s.h.program.Version, s.h.storeHealth()})
}

func (s *server) style(w http.ResponseWriter, _ *request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(styleCSS)
}

// signIn exchanges the session token for a session cookie. The token
// stays valid for the life of the process, so the link reopens the pages.
func (s *server) signIn(w http.ResponseWriter, r *request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["token"]) != 1 || !same(q["token"][0], s.token) {
		s.render(w, http.StatusUnauthorized, "signin", &view{Title: "Sign in"})
		return
	}
	http.SetCookie(w, s.sessions.open())
	redirect(w, "/")
}

// redirect sends the browser to a path of this server.
func redirect(w http.ResponseWriter, path string) {
	w.Header().Set("Location", path)
	w.WriteHeader(http.StatusSeeOther)
}

// agentView is an agent as the home page and /api/agents show it.
type agentView struct {
	standalone.AgentInfo
	Inbox   string `json:"inbox"`
	Outputs string `json:"outputs"`
	// Pages is the path of its bundle's own pages, if it has any.
	Pages string `json:"pages,omitempty"`
}

func (s *server) agents(ws *standalone.Workspace) []agentView {
	infos := ws.Agents()
	var mounts map[string]*renderer
	if m := s.mounts.Load(); m != nil {
		mounts = *m
	}
	out := make([]agentView, 0, len(infos))
	for _, a := range infos {
		dir := filepath.Join(s.h.dir, a.DisplayName)
		v := agentView{AgentInfo: a, Inbox: filepath.Join(dir, "Inbox"), Outputs: filepath.Join(dir, "Outputs")}
		if mounts[a.Bundle] != nil {
			v.Pages = "/agents/" + a.Bundle + "/"
		}
		out = append(out, v)
	}
	return out
}

func (s *server) apiAgents(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	s.json(w, http.StatusOK, struct {
		Agents []agentView `json:"agents"`
	}{s.agents(ws)})
}
