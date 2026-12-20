package apphost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

// mountPath is the route of the bundles' renderers: its pattern takes any
// path under a bundle's name (ADR 0032, item 16).
const mountPath = "/agents/{bundle}/"

// renderer is a bundle's own pages.
type renderer struct {
	handler http.Handler
	name    string
	agents  []bundle.ConfiguredAgent
}

// rendering is the request a renderer is handling, in its context.
type rendering struct {
	sess *session
	of   *renderer
	// unsafe says its method may change something, so it passed the checks
	// that asks for; done, that its handler has returned.
	unsafe bool
	done   atomic.Bool
}

type renderingKey struct{}

func renderingOf(ctx context.Context) *rendering {
	rd, _ := ctx.Value(renderingKey{}).(*rendering)
	return rd
}

// renderers builds the bundles' renderers over an open workspace. One that
// cannot be built is logged and left out: the generic pages answer every
// request without it.
func (s *server) renderers(ws *standalone.Workspace) map[string]*renderer {
	out := map[string]*renderer{}
	for i := range s.h.program.Bundles {
		b := &s.h.program.Bundles[i]
		if b.Renderer == nil {
			continue
		}
		r := &renderer{name: b.Name}
		for _, a := range ws.Agents() {
			if a.Bundle == b.Name {
				r.agents = append(r.agents, bundle.ConfiguredAgent{Name: a.Name, Title: a.DisplayName, Type: a.AgentType})
			}
		}
		if len(r.agents) == 0 {
			continue // linked, not configured
		}
		if err := r.build(b.Renderer, s.env(ws, r)); err != nil {
			s.h.logger.Error("apphost: a bundle's pages are unavailable", "bundle", b.Name, "error", err)
			continue
		}
		out[b.Name] = r
	}
	return out
}

func (r *renderer) build(from func(bundle.RendererEnv) http.Handler, env bundle.RendererEnv) (err error) { //nolint:gocritic // hugeParam: called once per bundle
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("its renderer panicked: %T", v)
		}
	}()
	if r.handler = from(env); r.handler == nil {
		return errors.New("its renderer is nil")
	}
	return nil
}

func (s *server) env(ws *standalone.Workspace, of *renderer) bundle.RendererEnv {
	return bundle.RendererEnv{
		Store: ws.Store(), Base: "/agents/" + of.name + "/", Agents: slices.Clone(of.agents),
		Respond: func(r *http.Request, a bundle.Answer) (string, error) { return s.respondFor(r, of, ws, a) },
		Operator: func(ctx context.Context) string {
			if rd := renderingOf(ctx); rd != nil {
				return s.sessions.operator(rd.sess)
			}
			return ""
		},
		CSRF: func(ctx context.Context) string {
			if rd := renderingOf(ctx); rd != nil {
				return rd.sess.csrf
			}
			return ""
		},
	}
}

// respondFor answers for a renderer, through the one way in.
func (s *server) respondFor(r *http.Request, of *renderer, ws *standalone.Workspace, a bundle.Answer) (string, error) {
	rd := renderingOf(r.Context())
	if rd == nil || rd.of != of || !rd.unsafe || rd.done.Load() {
		return "", bundle.ErrNotAllowed
	}
	req, err := ws.Request(r.Context(), a.Request)
	if err != nil {
		return "", s.forRenderer(err)
	}
	if !slices.ContainsFunc(of.agents, func(c bundle.ConfiguredAgent) bool { return c.Name == req.Agent }) {
		return "", bundle.ErrNoRequest
	}
	if req.ClosedBy != "" {
		// Known closed: no other read decides it (ADR 0034, item 14).
		return "", fmt.Errorf("%w: closed by run %s", bundle.ErrRequestClosed, req.ClosedBy)
	}
	acc, err := s.h.answer(r.Context(), rd.sess, standalone.Answer{Request: a.Request, Operator: a.Operator, Value: a.Value})
	if err != nil {
		return "", s.forRenderer(err)
	}
	return acc.Run, nil
}

// forRenderer is an error in the bundle package's terms, with nothing of
// the store's in it.
func (s *server) forRenderer(err error) error {
	_, msg := s.failure(err)
	for _, e := range []struct{ is, as error }{
		{errNoOperator, bundle.ErrNoOperator}, {errOperator, bundle.ErrNoOperator}, {errStopping, bundle.ErrStopping},
		{errValueSize, bundle.ErrInvalidAnswer}, {standalone.ErrNoRequest, bundle.ErrNoRequest},
		{standalone.ErrUnknownOutcome, bundle.ErrUnknownOutcome}, {standalone.ErrRequestClosed, bundle.ErrRequestClosed},
		{standalone.ErrBusy, bundle.ErrBusy},
		{agent.ErrInvalidResponse, bundle.ErrInvalidAnswer}, {standalone.ErrInvalid, bundle.ErrInvalidAnswer},
	} {
		if errors.Is(err, e.is) {
			return fmt.Errorf("%w: %s", e.as, msg)
		}
	}
	return errors.New(msg)
}

// mounted splits a path under the renderers' mount into its bundle's name,
// or refuses it: a path with an empty or dot segment, spelled plainly or
// escaped, or with an escaped separator, could be read as another by the
// renderer.
func mounted(path string) (name string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/agents/")
	if !ok {
		return "", false
	}
	name, rest, ok = strings.Cut(rest, "/")
	if !ok || !idSegment(name) {
		return "", false
	}
	segs := strings.Split(rest, "/")
	for i, seg := range segs {
		plain, err := url.PathUnescape(seg)
		if err != nil || seg == "" && i < len(segs)-1 || plain == "." || plain == ".." || strings.ContainsAny(plain, "/\\\x00") {
			return "", false
		}
	}
	return name, true
}

// render hands a request that passed the checks to its bundle's renderer.
func (s *server) renderBundle(w http.ResponseWriter, r *request) {
	if s.workspace(w, r) == nil {
		return
	}
	var of *renderer
	if m := s.mounts.Load(); m != nil {
		of = (*m)[r.ids["bundle"]]
	}
	if of == nil {
		s.failPage(w, &refusal{"this agent has no pages of its own", http.StatusNotFound})
		return
	}
	rd := &rendering{sess: r.sess, of: of, unsafe: unsafeMethod(r.Method)}
	defer rd.done.Store(true)
	// The renderer never sees the session's credentials.
	hr := r.Clone(context.WithValue(r.Context(), renderingKey{}, rd))
	hr.Header.Del("Cookie")
	hr.Header.Del("Authorization")
	g := &guardedWriter{w: w, own: w.Header().Clone(), host: w.Header().Clone(), cookie: s.sessions.cookie}
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			s.h.logger.Error("apphost: a bundle's renderer panicked", "bundle", of.name, "panic", fmt.Sprintf("%T", v))
			if !g.final {
				http.Error(w, "this page could not be made", http.StatusInternalServerError)
				return
			}
		}
		panic(http.ErrAbortHandler) // what was sent must not pass for whole
	}()
	of.handler.ServeHTTP(g, hr)
	g.commit()
}

// securityHeaders are the host's, which a renderer does not change.
func securityHeaders() []string {
	return []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options", "Cache-Control"}
}

// guardedWriter is what a renderer writes its response to. Its headers are
// its own map, copied to the response each time headers go out, with the
// host's security headers over them and nothing that touches the session's
// cookie. It offers no way to the writer beneath.
type guardedWriter struct {
	w         http.ResponseWriter
	own, host http.Header
	cookie    string
	// final says a final status went out, not only a 1xx.
	final bool
}

func (g *guardedWriter) Header() http.Header { return g.own }

func (g *guardedWriter) WriteHeader(status int) {
	if g.final {
		return
	}
	if status == http.StatusSwitchingProtocols {
		status = http.StatusInternalServerError // the connection stays the host's
	}
	h := g.w.Header()
	clear(h)
	// By their canonical names: a key put in the map in another case would
	// pass by every rule below.
	for k, v := range g.own {
		k = http.CanonicalHeaderKey(k)
		h[k] = append(h[k], v...)
	}
	for _, k := range securityHeaders() {
		h[k] = slices.Clone(g.host[k])
	}
	h.Del("Clear-Site-Data")
	// By the name anywhere in it: a browser may read a cookie without a name
	// as one whose value names it.
	h["Set-Cookie"] = slices.DeleteFunc(h["Set-Cookie"], func(c string) bool { return strings.Contains(c, g.cookie) })
	if len(h["Set-Cookie"]) == 0 {
		delete(h, "Set-Cookie")
	}
	g.final = status >= http.StatusOK
	g.w.WriteHeader(status)
}

// commit sends the headers of a response that has none yet.
func (g *guardedWriter) commit() {
	if !g.final {
		g.WriteHeader(http.StatusOK)
	}
}

func (g *guardedWriter) Write(b []byte) (int, error) {
	g.commit()
	return g.w.Write(b) //nolint:wrapcheck // the writer's own
}

// FlushError implements what http.ResponseController's Flush looks for.
func (g *guardedWriter) FlushError() error {
	g.commit()
	return http.NewResponseController(g.w).Flush() //nolint:wrapcheck // the writer's own
}

// Flush implements http.Flusher.
func (g *guardedWriter) Flush() { _ = g.FlushError() }

// SetWriteDeadline lets a long download outlive the server's write timeout.
func (g *guardedWriter) SetWriteDeadline(t time.Time) error {
	return http.NewResponseController(g.w).SetWriteDeadline(t) //nolint:wrapcheck // the writer's own
}

// formToken reads the CSRF token of a request to a renderer: the header if
// there is one, else a urlencoded form's field, whose body is then put back
// for the renderer to read.
func formToken(r *http.Request) (string, error) {
	if t, ok := r.Header["X-Csrf-Token"]; ok {
		if len(t) != 1 {
			return "", &refusal{"one X-CSRF-Token", http.StatusForbidden}
		}
		return t[0], nil
	}
	ct := r.Header.Values("Content-Type")
	if len(ct) != 1 {
		return "", nil
	}
	if mt, _, _ := mime.ParseMediaType(ct[0]); mt != "application/x-www-form-urlencoded" {
		return "", nil
	}
	body, err := io.ReadAll(r.Body)
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return "", &refusal{"the form is too large", http.StatusRequestEntityTooLarge}
	}
	if err != nil {
		return "", &refusal{"the form did not arrive whole", http.StatusBadRequest}
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return "", &refusal{"the form does not parse", http.StatusBadRequest}
	}
	if len(form[fieldCSRF]) != 1 {
		return "", nil
	}
	return form.Get(fieldCSRF), nil
}
