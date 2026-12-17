package apphost

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

const (
	testToken = "a-token-of-the-launcher"
	testHost  = "127.0.0.1:4321"
)

// newTestServer is a server in setup, with a workspace folder but none of
// the process around it.
func newTestServer(t *testing.T) *server {
	t.Helper()
	p := testProgram()
	options, err := p.Setup()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &process{program: &p, dir: t.TempDir(), runCtx: ctx, stopRun: cancel, ran: make(chan error, 1), logger: slog.New(slog.DiscardHandler), stderr: io.Discard}
	t.Cleanup(func() {
		cancel()
		h.work.Wait()
		if ws := h.ws.Load(); ws != nil {
			_ = ws.Close()
		}
	})
	if h.srv, err = newServer(h, testToken, testHost); err != nil {
		t.Fatal(err)
	}
	h.srv.options = options
	return h.srv
}

// signedIn opens a session.
func signedIn(s *server) (*http.Cookie, string) {
	c := s.sessions.open()
	return c, s.sessions.m[c.Value].csrf
}

type reqOption func(r *http.Request)

func header(name string, values ...string) reqOption {
	return func(r *http.Request) { r.Header[name] = values }
}

func cookie(c *http.Cookie) reqOption { return func(r *http.Request) { r.AddCookie(c) } }

func ask(s *server, method, target, body string, opts ...reqOption) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = testHost
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// Routes are tried in no order, so no path may match two patterns: some
// segment must be a different literal in each.
func TestNoPathHasTwoRoutes(t *testing.T) {
	var patterns []string
	for p, rt := range newTestServer(t).routes {
		if rt.mount == nil && strings.Contains(p, "{") {
			patterns = append(patterns, p)
		}
	}
	for i, p := range patterns {
		for _, q := range patterns[i+1:] {
			a, b := strings.Split(p, "/"), strings.Split(q, "/")
			apart := len(a) != len(b)
			for j := range min(len(a), len(b)) {
				apart = apart || a[j] != b[j] && !strings.HasPrefix(a[j], "{") && !strings.HasPrefix(b[j], "{")
			}
			if !apart {
				t.Errorf("%s and %s match one path", p, q)
			}
		}
	}
}

// Every route in the table refuses what its policy says it must, so one
// added later is covered by being there.
func TestEveryRoutesChecks(t *testing.T) {
	s := newTestServer(t)
	for pattern, rt := range s.routes {
		path := strings.NewReplacer("{run}", "a.run", "{request}", "a.run.1.0", "{digest}", strings.Repeat("0", 64), "{bundle}", "asks").Replace(pattern)
		read := "GET"
		if rt.get == nil {
			read = "POST"
		}
		c, csrf := signedIn(s)
		want := func(what string, w *httptest.ResponseRecorder, status int) {
			t.Helper()
			if w.Code != status {
				t.Errorf("%s: %s = %d, want %d", path, what, w.Code, status)
			}
			if w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s: %s lacks the security headers", path, what)
			}
		}
		for _, host := range []string{"", "evil.example", "evil.example:4321", "127.0.0.1", "127.0.0.1:1", "localhost"} {
			want("host "+host, ask(s, read, path, "", cookie(c), func(r *http.Request) { r.Host = host }), http.StatusMisdirectedRequest)
		}
		for _, m := range []string{"PUT", "DELETE", "PATCH", "OPTIONS", "TRACE", "PROPFIND", "CONNECT", "get"} {
			if rt.mount != nil && slices.Contains(mountMethods(), m) {
				want(m+" without its token", ask(s, m, path, "", cookie(c)), http.StatusForbidden)
				continue
			}
			want(m, ask(s, m, path, "", cookie(c)), http.StatusMethodNotAllowed)
		}
		if rt.mount != nil {
			read = "GET"
		} else {
			want("a method override", ask(s, "PUT", path, "", cookie(c), header("X-Http-Method-Override", "GET")), http.StatusMethodNotAllowed)
		}
		if rt.get == nil && rt.mount == nil {
			want("GET", ask(s, "GET", path, "", cookie(c)), http.StatusMethodNotAllowed)
		}
		if rt.post == nil && rt.mount == nil {
			want("POST", ask(s, "POST", path, "", cookie(c)), http.StatusMethodNotAllowed)
		}
		if rt.policy == policyPublic {
			if rt.post != nil {
				t.Errorf("%s: a public route takes a POST", path)
			}
			continue
		}
		want("no session", ask(s, read, path, ""), http.StatusUnauthorized)
		want("an unknown session", ask(s, read, path, "", cookie(&http.Cookie{Name: c.Name, Value: "x"})), http.StatusUnauthorized)
		want("two cookies", ask(s, read, path, "", cookie(c), cookie(c)), http.StatusUnauthorized)
		for _, second := range []string{c.Name + "=a b\"", c.Name, " " + c.Name + " =x", c.Name + "="} {
			want("a second, malformed cookie "+second, ask(s, read, path, "", header("Cookie", c.Name+"="+c.Value+"; "+second)), http.StatusUnauthorized)
			want("one on its own line "+second, ask(s, read, path, "", header("Cookie", c.Name+"="+c.Value, second)), http.StatusUnauthorized)
		}
		want("the token in the URL", ask(s, read, path+"?token="+testToken, ""), http.StatusUnauthorized)
		if rt.policy == policyAPI {
			for _, bad := range [][]string{{""}, {"Bearer"}, {"Bearer "}, {"bearer " + testToken}, {"Bearer " + testToken + " "}, {"Bearer  " + testToken}, {"Basic " + testToken}, {"Bearer x"}, {"Bearer " + testToken, "Bearer " + testToken}} {
				want(fmt.Sprintf("authorization %q beside a session", bad), ask(s, read, path, "", cookie(c), header("Authorization", bad...)), http.StatusUnauthorized)
			}
			if w := ask(s, read, path, "", header("Authorization", "Bearer "+testToken)); w.Code == http.StatusUnauthorized {
				t.Errorf("%s: the bearer token was refused", path)
			}
		} else {
			want("a bearer token", ask(s, read, path, "", header("Authorization", "Bearer "+testToken)), http.StatusUnauthorized)
		}
		if rt.post == nil && rt.mount == nil {
			continue
		}
		form := url.Values{fieldCSRF: {csrf}}
		for _, f := range rt.form.one {
			form.Set(f, "x")
		}
		good := form.Encode()
		want("POST without a session", ask(s, "POST", path, good), http.StatusUnauthorized)
		for _, o := range [][]string{{"null"}, {"http://evil.example"}, {"https://" + testHost}, {"http://localhost:4321"}, {""}, {"http://" + testHost, "http://" + testHost}} {
			want(fmt.Sprintf("origin %q", o), ask(s, "POST", path, good, cookie(c), header("Origin", o...)), http.StatusForbidden)
		}
		_, other := signedIn(s)
		if rt.policy == policyAPI {
			for _, bad := range [][]string{nil, {""}, {"x"}, {other}, {csrf, csrf}} {
				want(fmt.Sprintf("X-CSRF-Token %q", bad), ask(s, "POST", path, good, cookie(c), header("X-Csrf-Token", bad...)), http.StatusForbidden)
			}
			if w := ask(s, "POST", path, good, cookie(c), header("X-Csrf-Token", csrf)); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
				t.Errorf("%s: a good POST = %d", path, w.Code)
			}
			continue
		}
		for _, bad := range []string{"", "x", other} {
			form.Set(fieldCSRF, bad)
			want("csrf "+bad, ask(s, "POST", path, form.Encode(), cookie(c)), http.StatusForbidden)
		}
		for _, o := range [][]reqOption{{}, {header("Origin", "http://"+testHost)}} {
			if w := ask(s, "POST", path, good, append(o, cookie(c))...); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
				t.Errorf("%s: a good POST = %d", path, w.Code)
			}
		}
	}
}

// Only a path spelled exactly as in the table is served, and none is
// redirected to a cleaned one.
func TestPathsAreExact(t *testing.T) {
	s := newTestServer(t)
	c, _ := signedIn(s)
	for _, p := range []string{
		"//", "/./", "/setup/", "//setup", "/./setup", "/x/../setup", "/%73etup", "/setup%2f", "/setup%00", "/SETUP", "/api/agents/",
		"/api//agents", "/api/../setup", "/static/", "/static/../setup", "/static/%2e%2e/setup", "/static/setup.html", "/healthz/", "/nothing",
		"/runs/", "/runs/.", "/runs/..", "/runs/{run}", "/runs/a%2eb", "/runs/a/", "/runs/a b", "/runs/a/artifacts", "/runs/a/artifacts/", "/runs/a/artifacts/../x",
		"/requests/a/b", "/api/requests/{request}", "/api/requests/a/response/", "/runs/" + strings.Repeat("a", 256),
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RequestURI, r.Host = p, testHost
		r.AddCookie(c)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s = %d", p, w.Code)
		}
	}
}

// The sign-in takes one token, and opens a session that signs in.
func TestSignIn(t *testing.T) {
	s := newTestServer(t)
	for _, q := range []string{"", "?token=", "?token=x", "?token=" + testToken + "x", "?token=" + testToken + "&token=" + testToken, "?token=" + testToken + "&x=1", "?token=" + testToken + "&%zz", "?Token=" + testToken} {
		if w := ask(s, "GET", "/auth/session"+q, ""); w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
			t.Errorf("%q = %d", q, w.Code)
		}
	}
	for range 2 { // the link stays good
		w := ask(s, "GET", "/auth/session?token="+testToken, "")
		cookies := w.Result().Cookies()
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || len(cookies) != 1 {
			t.Fatalf("sign-in = %d, %v", w.Code, cookies)
		}
		if c := cookies[0]; c.Name != cookiePrefix+"4321" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
			t.Fatalf("cookie = %+v", c)
		}
		if w := ask(s, "GET", "/setup", "", cookie(cookies[0])); w.Code != http.StatusOK {
			t.Fatalf("a page after the sign-in = %d", w.Code)
		}
	}
	first, _ := signedIn(s)
	for range maxSessions {
		signedIn(s)
	}
	if len(s.sessions.m) != maxSessions || len(s.sessions.order) != maxSessions {
		t.Fatalf("%d sessions kept", len(s.sessions.m))
	}
	if w := ask(s, "GET", "/setup", "", cookie(first)); w.Code != http.StatusUnauthorized {
		t.Fatalf("the oldest session = %d", w.Code)
	}
}

// The setup form is read from the body alone, each field as often as it
// may be, and comes back without the key, escaped.
func TestSetupForm(t *testing.T) {
	s := newTestServer(t)
	c, csrf := signedIn(s)
	const key = "sk-secret-key"
	base := func() url.Values {
		return url.Values{fieldCSRF: {csrf}, fieldProvider: {"anthropic"}, fieldModel: {"m"}, fieldKey: {key}, fieldAgent: {"nobody"}}
	}
	for name, tc := range map[string]struct {
		change func(v url.Values)
		raw    string
		query  string
		opts   []reqOption
		status int
	}{
		"csrf twice":           {change: func(v url.Values) { v.Add(fieldCSRF, csrf) }, status: 400},
		"key twice":            {change: func(v url.Values) { v.Add(fieldKey, "x") }, status: 400},
		"no key field":         {change: func(v url.Values) { v.Del(fieldKey) }, status: 400},
		"key in the URL":       {change: func(v url.Values) { v.Del(fieldKey) }, query: "?key=" + key, status: 400},
		"csrf in the URL":      {change: func(v url.Values) { v.Del(fieldCSRF) }, query: "?csrf=" + csrf, status: 400},
		"unknown field":        {change: func(v url.Values) { v.Set("x", "1") }, status: 400},
		"bad encoding":         {raw: "csrf=" + csrf + "&key=%zz", status: 400},
		"too large":            {change: func(v url.Values) { v.Set(fieldKey, strings.Repeat("k", maxBody)) }, status: 413},
		"JSON":                 {opts: []reqOption{header("Content-Type", "application/json")}, status: 415},
		"multipart":            {opts: []reqOption{header("Content-Type", "multipart/form-data; boundary=x")}, status: 415},
		"no content type":      {opts: []reqOption{func(r *http.Request) { r.Header.Del("Content-Type") }}, status: 415},
		"two content types":    {opts: []reqOption{header("Content-Type", "application/x-www-form-urlencoded", "text/plain")}, status: 415},
		"an unknown agent":     {status: 422},
		"no agent":             {change: func(v url.Values) { v.Del(fieldAgent) }, status: 422},
		"a repeated agent":     {change: func(v url.Values) { v[fieldAgent] = []string{"echo", "echo"} }, status: 422},
		"a key with a space":   {change: func(v url.Values) { v.Set(fieldKey, key+" "+key); v.Set(fieldAgent, "echo") }, status: 422},
		"the key as the model": {change: func(v url.Values) { v.Set(fieldModel, key); v.Set(fieldAgent, "echo") }, status: 422},
		"markup":               {change: func(v url.Values) { v.Set(fieldModel, `"><script>x</script>`) }, status: 422},
	} {
		v := base()
		if tc.change != nil {
			tc.change(v)
		}
		body := tc.raw
		if body == "" {
			body = v.Encode()
		}
		w := ask(s, "POST", "/setup"+tc.query, body, append(tc.opts, cookie(c))...)
		if w.Code != tc.status {
			t.Errorf("%s = %d, want %d: %s", name, w.Code, tc.status, w.Body)
		}
		if out := w.Body.String(); strings.Contains(out, key) || strings.Contains(out, "<script") {
			t.Errorf("%s: the page reflects the key or markup", name)
		}
	}
	if s.h.ws.Load() != nil {
		t.Fatal("something was configured")
	}
}

// Before setup every page leads there, and the API says so.
func TestBeforeSetup(t *testing.T) {
	s := newTestServer(t)
	c, _ := signedIn(s)
	if w := ask(s, "GET", "/", "", cookie(c)); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/setup" {
		t.Fatalf("/ = %d", w.Code)
	}
	if w := ask(s, "GET", "/api/agents", "", cookie(c)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/api/agents = %d", w.Code)
	}
	if w := ask(s, "GET", "/healthz", ""); !strings.Contains(w.Body.String(), `"store":"unconfigured"`) {
		t.Fatalf("/healthz = %s", w.Body)
	}
	w := ask(s, "GET", "/setup", "", cookie(c))
	for _, want := range []string{"Anthropic", "OpenAI", `value="echo" checked`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("the setup page lacks %q", want)
		}
	}
}

// A store that stops answering is unavailable, without a request waiting
// on it.
func TestHealthIsASnapshot(t *testing.T) {
	s := newTestServer(t)
	s.h.ws.Store(&standalone.Workspace{}) // reading it would panic
	s.h.healthy.Store(time.Now().UnixNano())
	if w := ask(s, "GET", "/healthz", ""); !strings.Contains(w.Body.String(), `"store":"ok"`) {
		t.Fatalf("/healthz = %s", w.Body)
	}
	s.h.healthy.Store(time.Now().Add(-healthStale - time.Second).UnixNano())
	if w := ask(s, "GET", "/healthz", ""); !strings.Contains(w.Body.String(), `"store":"unavailable"`) {
		t.Fatalf("/healthz = %s", w.Body)
	}
	s.h.ws.Store(nil)
}

// rawRequest sends bytes to a server and returns the response's status.
func rawRequest(t *testing.T, addr, text string) int {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = io.WriteString(conn, text); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// A browser leaves port 80 out of Host and Origin: both are then this
// server's, and only then.
func TestPort80(t *testing.T) {
	for addr, want := range map[string][]string{
		"127.0.0.1:80": {"127.0.0.1", "127.0.0.1:80", "localhost", "localhost:80"},
		"[::1]:80":     {"[::1]", "[::1]:80", "localhost", "localhost:80"},
	} {
		s, err := newServer(newTestServer(t).h, testToken, addr)
		if err != nil {
			t.Fatal(err)
		}
		c, csrf := signedIn(s)
		form := url.Values{fieldCSRF: {csrf}, fieldProvider: {""}, fieldModel: {""}, fieldKey: {""}}.Encode()
		for _, host := range want {
			as := func(r *http.Request) { r.Host = host }
			if w := ask(s, "GET", "/healthz", "", as); w.Code != http.StatusOK {
				t.Errorf("%s: host %s = %d", addr, host, w.Code)
			}
			if w := ask(s, "POST", "/setup", form, as, cookie(c), header("Origin", "http://"+host)); w.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: a form from %s = %d", addr, host, w.Code)
			}
		}
		for _, host := range []string{"", "evil.example", "evil.example:80", "127.0.0.1:81", "::1"} {
			if w := ask(s, "GET", "/healthz", "", func(r *http.Request) { r.Host = host }); w.Code != http.StatusMisdirectedRequest {
				t.Errorf("%s: host %q = %d", addr, host, w.Code)
			}
		}
	}
}

// Two agents with one title are told apart on the setup page.
func TestSetupPageTellsAgentsApart(t *testing.T) {
	s := newTestServer(t)
	s.options.Agents = []standalone.SetupAgent{{Type: "T1", Name: "one", Title: "Reader"}, {Type: "T2", Name: "two", Title: "Reader"}}
	c, _ := signedIn(s)
	page := ask(s, "GET", "/setup", "", cookie(c)).Body.String()
	for _, want := range []string{`Reader <span class="note">(one)</span>`, `Reader <span class="note">(two)</span>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}
