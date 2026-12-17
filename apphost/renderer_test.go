package apphost

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/bundle"
)

// rendered is a live server whose agent's bundle has pages: h, given the
// environment.
func rendered(t *testing.T, h func(env *bundle.RendererEnv, w http.ResponseWriter, r *http.Request)) *live {
	t.Helper()
	return newLiveWith(t, func(env bundle.RendererEnv) http.Handler { //nolint:gocritic // hugeParam: the field's signature
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(&env, w, r) })
	})
}

func (l *live) send(method, path, body string, opts ...reqOption) *httptest.ResponseRecorder {
	return ask(l.s, method, path, body, append(opts, cookie(l.c))...)
}

// A renderer's requests are the session's, checked, without its
// credentials, and its body is whole.
func TestRendererRequests(t *testing.T) {
	var got *http.Request
	var body string
	var env *bundle.RendererEnv
	l := rendered(t, func(e *bundle.RendererEnv, w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		env, got, body = e, r, string(data)
		_, _ = io.WriteString(w, e.CSRF(r.Context()))
	})
	w := l.send("GET", "/agents/asks/a/b.html?x=1", "")
	if w.Code != http.StatusOK || w.Body.String() != l.csrf || got.URL.Path != "/agents/asks/a/b.html" || got.URL.RawQuery != "x=1" {
		t.Fatalf("GET = %d, %v", w.Code, got.URL)
	}
	if len(got.Header["Cookie"]) != 0 || len(got.Header["Authorization"]) != 0 {
		t.Fatalf("credentials were passed on: %v", got.Header)
	}
	if env.Base != "/agents/asks/" || len(env.Agents) != 1 || env.Agents[0] != (bundle.ConfiguredAgent{Name: "asker", Title: "Asker", Type: "asker"}) {
		t.Fatalf("env = %+v", env)
	}
	if env.CSRF(t.Context()) != "" || env.Operator(t.Context()) != "" {
		t.Fatal("a context of no request has a session")
	}

	form := url.Values{fieldCSRF: {l.csrf}, "x": {"a b"}}.Encode()
	if w = l.send("POST", "/agents/asks/", form); w.Code != http.StatusOK || body != form {
		t.Fatalf("a form = %d, %q", w.Code, body)
	}
	json := []reqOption{header("Content-Type", "application/json"), header("X-Csrf-Token", l.csrf)}
	if w = l.send("PUT", "/agents/asks/", `{"a":1}`, json...); w.Code != http.StatusOK || body != `{"a":1}` {
		t.Fatalf("with the header = %d, %q", w.Code, body)
	}
	got = nil
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no token":           l.send("POST", "/agents/asks/", "x=1"),
		"in the URL":         l.send("POST", "/agents/asks/?csrf="+l.csrf, "x=1"),
		"twice":              l.send("POST", "/agents/asks/", form+"&csrf="+l.csrf),
		"another type":       l.send("POST", "/agents/asks/", form, header("Content-Type", "text/plain")),
		"a wrong header":     l.send("POST", "/agents/asks/", form, header("X-Csrf-Token", "x")),
		"two headers":        l.send("POST", "/agents/asks/", form, header("X-Csrf-Token", l.csrf, l.csrf)),
		"another origin":     l.send("POST", "/agents/asks/", form, header("Origin", "http://evil.example")),
		"a delete, no token": l.send("DELETE", "/agents/asks/", ""),
	} {
		if w.Code != http.StatusForbidden || got != nil {
			t.Errorf("%s = %d", name, w.Code)
		}
	}
	if w = l.send("POST", "/agents/asks/", "csrf="+l.csrf+"&x="+strings.Repeat("x", maxAnswerBody)); w.Code != http.StatusRequestEntityTooLarge || got != nil {
		t.Errorf("too large = %d", w.Code)
	}
	for _, p := range []string{
		"/agents/", "/agents/asks", "/agents/none/", "/agents//", "/agents/asks//", "/agents/asks/a//b", "/agents/asks/./x", "/agents/asks/../x", "/agents/asks/..",
		"/agents/asks/%2e%2e/x", "/agents/asks/a%2fb", "/agents/asks/a%5cb", "/agents/asks/%00", "/agents/asks/%zz", "/agents/{bundle}/", "/agents/as%6bs/",
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RequestURI, r.Host = p, testHost
		r.AddCookie(l.c)
		w := httptest.NewRecorder()
		l.s.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound || got != nil {
			t.Errorf("%s = %d", p, w.Code)
		}
	}
	if page := l.get("/").Body.String(); !strings.Contains(page, `href="/agents/asks/"`) {
		t.Error("the home page does not lead there")
	}
}

// Whatever a renderer does with its headers, the host's stand, and the
// session's cookie is never its to set.
func TestRendererHeaders(t *testing.T) {
	spoil := func(w http.ResponseWriter) {
		h := w.Header()
		for _, k := range securityHeaders() {
			h.Del(k)
		}
		h.Set("Content-Security-Policy", "default-src *")
		h["x-frame-options"] = []string{"ALLOWALL"}
		h["set-cookie"] = []string{cookiePrefix + "4321=y"}
		h.Set("Clear-Site-Data", `"cookies"`)
		h.Add("Set-Cookie", cookiePrefix+"4321=x")
		h.Add("Set-Cookie", "="+cookiePrefix+"4321=x")
		h.Add("Set-Cookie", "mine=1")
		h.Set("X-Mine", "yes")
	}
	for name, respond := range map[string]func(w http.ResponseWriter){
		"headers only": func(w http.ResponseWriter) { spoil(w) },
		"a write":      func(w http.ResponseWriter) { spoil(w); _, _ = io.WriteString(w, "x") },
		"a status":     func(w http.ResponseWriter) { spoil(w); w.WriteHeader(http.StatusTeapot) },
		"a flush":      func(w http.ResponseWriter) { spoil(w); _ = http.NewResponseController(w).Flush() },
		"after a 103":  func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints); spoil(w) },
		"a map of its own": func(w http.ResponseWriter) {
			clear(w.Header())
			spoil(w)
		},
		"a switch": func(w http.ResponseWriter) { spoil(w); w.WriteHeader(http.StatusSwitchingProtocols) },
	} {
		l := rendered(t, func(_ *bundle.RendererEnv, w http.ResponseWriter, _ *http.Request) { respond(w) })
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.Host = testHost; l.s.ServeHTTP(w, r) }))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/agents/asks/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(l.c)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		srv.Close()
		h := resp.Header
		if h.Get("Content-Security-Policy") != "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'" ||
			len(h.Values("X-Frame-Options")) != 1 || h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Clear-Site-Data") != "" || h.Get("X-Mine") != "yes" {
			t.Errorf("%s: headers = %v", name, h)
		}
		if c := h.Values("Set-Cookie"); len(c) != 1 || c[0] != "mine=1" {
			t.Errorf("%s: cookies = %v", name, c)
		}
		if resp.StatusCode < 200 {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
}

// A renderer that panics gives a 500, or a connection cut short, never a
// page that looks whole; and one that cannot be built is only missing.
func TestRendererPanics(t *testing.T) {
	l := rendered(t, func(_ *bundle.RendererEnv, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("late") {
			_, _ = io.WriteString(w, "half")
		}
		panic("secret content")
	})
	if w := l.get("/agents/asks/"); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "secret") || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("an early panic = %d: %s", w.Code, w.Body)
	}
	func() {
		defer func() {
			if err, ok := recover().(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
				t.Errorf("a late panic = %v", err)
			}
		}()
		l.get("/agents/asks/?late")
	}()
	for name, build := range map[string]func(bundle.RendererEnv) http.Handler{
		"nil":    func(bundle.RendererEnv) http.Handler { return nil },
		"panics": func(bundle.RendererEnv) http.Handler { panic("no") },
	} {
		l := newLiveWith(t, build)
		if w := l.get("/agents/asks/"); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d", name, w.Code)
		}
		if w := l.get("/"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "/agents/") {
			t.Errorf("%s: home = %d", name, w.Code)
		}
	}
}

// A renderer answers only its own agents' requests, only from a request
// that may change something, while it is handled, and under a name.
func TestRendererAnswers(t *testing.T) {
	var answer bundle.Answer
	var run string
	var err error
	var kept *http.Request
	var env *bundle.RendererEnv
	l := rendered(t, func(e *bundle.RendererEnv, _ http.ResponseWriter, r *http.Request) {
		env, kept = e, r
		run, err = e.Respond(r, answer)
	})
	req := l.drop(t, "a.json", `{"type":"string"}`)
	token := header("X-Csrf-Token", l.csrf)
	answer = bundle.Answer{Request: req.ID, Operator: "Ann", Value: []byte(`"x"`)}
	for _, m := range []string{"GET", "HEAD"} {
		if l.send(m, "/agents/asks/", "", token); !errors.Is(err, bundle.ErrNotAllowed) {
			t.Fatalf("from a %s = %v", m, err)
		}
	}
	if l.send("POST", "/agents/asks/", "", token); err != nil && !errors.Is(err, bundle.ErrBusy) {
		t.Fatalf("a POST = %v", err)
	}
	if _, kerr := env.Respond(kept, answer); !errors.Is(kerr, bundle.ErrNotAllowed) {
		t.Fatalf("after its handler returned = %v", kerr)
	}
	if _, kerr := env.Respond(httptest.NewRequest(http.MethodPost, "/", nil), answer); !errors.Is(kerr, bundle.ErrNotAllowed) {
		t.Fatalf("from a request of its own = %v", kerr)
	}
	for began := time.Now(); errors.Is(err, bundle.ErrBusy) && time.Since(began) < 10*time.Second; {
		l.send("POST", "/agents/asks/", "", token)
	}
	if err != nil || run == "" {
		t.Fatalf("the answer = %q, %v", run, err)
	}
	eventually(t, "the handler", fileIs(filepath.Join(l.dir, "Asker", "Outputs", "answer.txt"), `Ann "x"`))

	next := l.drop(t, "b.json", `{"type":"boolean"}`)
	other, csrf := signedIn(l.s)
	for name, c := range map[string]struct {
		want error
		a    bundle.Answer
	}{
		"without a name":     {bundle.ErrNoOperator, bundle.Answer{Request: next.ID, Value: []byte(`true`)}},
		"a name unprintable": {bundle.ErrNoOperator, bundle.Answer{Request: next.ID, Operator: "a\nb", Value: []byte(`true`)}},
		"the wrong type":     {bundle.ErrInvalidAnswer, bundle.Answer{Request: next.ID, Operator: "Ann", Value: []byte(`7`)}},
		"too large":          {bundle.ErrInvalidAnswer, bundle.Answer{Request: next.ID, Operator: "Ann", Value: []byte(strings.Repeat(" ", maxValue+1))}},
		"no such request":    {bundle.ErrNoRequest, bundle.Answer{Request: "x", Operator: "Ann", Value: []byte(`true`)}},
	} {
		answer = c.a
		ask(l.s, "POST", "/agents/asks/", "", cookie(other), header("X-Csrf-Token", csrf))
		if !errors.Is(err, c.want) {
			t.Errorf("%s = %v, want %v", name, err, c.want)
		}
	}
	// Another bundle's renderer does not answer for this one's agents.
	s := l.s
	foreign := &renderer{name: "other"}
	fenv := s.env(s.h.ws.Load(), foreign)
	foreign.handler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, err = fenv.Respond(r, bundle.Answer{Request: next.ID, Operator: "Ann", Value: []byte(`true`)})
	})
	mounts := map[string]*renderer{"other": foreign}
	s.mounts.Store(&mounts)
	if l.send("POST", "/agents/other/", "", token); !errors.Is(err, bundle.ErrNoRequest) {
		t.Fatalf("another bundle's request = %v", err)
	}
	l.s.h.stopRun()
	answer = bundle.Answer{Request: next.ID, Operator: "Ann", Value: []byte(`true`)}
	mounts = s.renderers(s.h.ws.Load())
	s.mounts.Store(&mounts)
	if l.send("POST", "/agents/asks/", "", token); !errors.Is(err, bundle.ErrStopping) {
		t.Fatalf("while stopping = %v", err)
	}
}
