package apphost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

const markup = `<script>alert("x")</script>`

// aliasName is a second name for diff.txt's content, with what a query
// must escape.
const aliasName = `a+b & c;d%20#"e".txt`

// askType publishes diff.txt, markup in it and in its requests, and opens
// one whose body has every block; an input that is a JSON schema makes it
// ask for that instead, about nothing.
func askType() *agent.Type[struct{}] {
	return &agent.Type[struct{}]{
		Name: "asker", Version: "1", Triggers: []string{agent.TriggerFolder}, Initial: "read",
		Requests: []agent.RequestKind{{Kind: agent.RequestReview, Handler: "act"}},
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(ctx context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				rc, _, err := env.OpenInput(ctx)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				defer func() { _ = rc.Close() }()
				data, err := io.ReadAll(rc)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				if string(data) == "wait" {
					<-ctx.Done()
					return agent.Transition[struct{}]{}, ctx.Err()
				}
				p, err := agent.PublishBytes("diff.txt", "text/html", []byte("- old\n+ "+markup+"\n"))
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				t := agent.Goto("done", d)
				t.Publish = []agent.Publication{p}
				if string(data) == "twice" {
					again, err := agent.PublishBytes(aliasName, "text/plain", []byte("- old\n+ "+markup+"\n"))
					if err != nil {
						return agent.Transition[struct{}]{}, err
					}
					t.Publish = append(t.Publish, again)
				}
				req := agent.Request{Kind: agent.RequestReview, Handler: "act", Title: "Review " + markup, Prompt: "Check it.\n" + markup}
				switch {
				case data[0] == '{':
					req.ResponseSchema = data
				case string(data) == "long":
					req.Body, req.ResponseSchema = sparseBody(), json.RawMessage(`{"type":"string"}`)
				default:
					req.Body, req.ResponseSchema = fullBody(p.Digest()), json.RawMessage(fullSchema)
				}
				t.Requests = []agent.Request{req}
				return t, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

const fullSchema = `{"type":"object","required":["records","verdict"],"additionalProperties":false,"properties":{
 "verdict":{"enum":["keep","drop <b>"],"title":"Verdict"},
 "records":{"properties":{"r1":{"enum":["approve","reject"]},"r2":{"type":"object","properties":{"ok":{"type":"boolean"},"total":{"type":"number"}}}},"required":["r1"]},
 "note":{"type":"string","maxLength":20}}}`

// sparseBody is short, and very long once drawn: tables of empty cells.
func sparseBody() []blocks.Block {
	var out []blocks.Block
	for i := range 20 {
		b := blocks.Block{Type: blocks.TypeTable, ID: fmt.Sprintf("t%d", i)}
		for c := range blocks.MaxColumns {
			b.Columns = append(b.Columns, blocks.Column{ID: fmt.Sprintf("c%d", c), Label: "c", Align: blocks.AlignCenter})
		}
		for r := range blocks.MaxRows {
			b.Rows = append(b.Rows, blocks.Row{ID: fmt.Sprintf("r%d", r), Cells: map[string]string{}})
		}
		out = append(out, b)
	}
	return out
}

func fullBody(digest string) []blocks.Block {
	table := blocks.Block{
		Type: blocks.TypeTable, ID: "records", AnswerPerRow: true,
		Columns: []blocks.Column{{ID: "who", Label: "Who " + markup}, {ID: "end", Label: "Ending", Align: blocks.AlignRight}},
		Rows: []blocks.Row{
			{ID: "r1", Cells: map[string]string{"who": markup, "end": "1,204.50"}, Citations: []string{"c1", "c2"}},
			{ID: "r2", Cells: map[string]string{"who": "B"}, Citations: []string{"c3"}},
		},
	}
	url, file, doc := blocks.Citation("c1", &blocks.Source{URL: "https://example.com/report?a=1"}), blocks.Citation("c2", &blocks.Source{Artifact: digest, Page: 3}), blocks.Citation("c3", &blocks.Source{Document: "doc " + markup})
	url.Label = "Report " + markup
	return []blocks.Block{
		blocks.Text("Some text " + markup), blocks.Fields(blocks.Field{Label: "Fund", Value: markup}), blocks.List("one", markup),
		blocks.Code("go", "x := 1 // "+markup), blocks.CodeArtifact("diff", digest), table, url, file, doc,
	}
}

// actType publishes the answer it was given.
func actType() *agent.Type[struct{}] {
	return &agent.Type[struct{}]{
		Name: "act", Version: "1", Triggers: []string{standalone.SubmittedKind}, Initial: "act",
		States: []agent.State[struct{}]{
			{Name: "act", Next: []string{"done"}, Code: func(_ context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				r, err := agent.DecodeResponse(env)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				p, err := agent.PublishBytes("answer.txt", "text/plain", []byte(r.Operator+" "+string(r.Value)))
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				t := agent.Goto("done", d)
				t.Publish = []agent.Publication{p}
				return t, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func askProgram() standalone.AppProgram {
	return standalone.AppProgram{Name: "testhost", Version: "v1.2.3", Bundles: []bundle.Bundle{{
		Name: "asks", Version: "1", Agents: []bundle.Agent{{Type: askType(), Title: "Asker"}}, Handlers: []agent.Definition{actType()},
	}}}
}

// live is a server over a running workspace, whose one agent is "asker",
// and a session.
type live struct {
	s    *server
	c    *http.Cookie
	dir  string
	csrf string
}

func newLive(t *testing.T) *live {
	t.Helper()
	return newLiveWith(t, nil)
}

// newLiveWith is newLive with a renderer for the agent's bundle.
func newLiveWith(t *testing.T, renderer func(bundle.RendererEnv) http.Handler) *live {
	t.Helper()
	s := newTestServer(t)
	p := askProgram()
	p.Bundles[0].Renderer = renderer
	s.h.program, s.h.writeTimeout = &p, writeTimeout
	if err := os.MkdirAll(filepath.Join(s.h.dir, ".maestro-agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `{"agents":{"asker":{"agent_type":"asker","trigger":{"kind":"folder","poll_interval":"100ms"}}}}`
	if err := os.WriteFile(filepath.Join(s.h.dir, ".maestro-agents", "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := standalone.OpenWorkspace(s.h.runCtx, p, s.h.dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !s.h.install(ws) {
		t.Fatal("not installed")
	}
	l := &live{s: s, dir: s.h.dir}
	l.c, l.csrf = signedIn(s)
	return l
}

func (l *live) get(path string) *httptest.ResponseRecorder {
	return ask(l.s, "GET", path, "", cookie(l.c))
}

func (l *live) post(path string, form url.Values) *httptest.ResponseRecorder {
	form.Set(fieldCSRF, l.csrf)
	return settled(func() *httptest.ResponseRecorder { return ask(l.s, "POST", path, form.Encode(), cookie(l.c)) })
}

// settled asks again while the answer is that the run which asked is still
// finishing: its request is listed a moment before its instance is free.
func settled(send func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if w := send(); w.Code != http.StatusConflict || time.Since(began) > 10*time.Second {
			return w
		}
	}
}

// drop gives the agent a file and waits for the request it opens.
func (l *live) drop(t *testing.T, name, content string) standalone.OpenRequest {
	t.Helper()
	before := l.open(t).Total
	if err := os.WriteFile(filepath.Join(l.dir, "Asker", "Inbox", name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var page standalone.OpenRequestPage
	eventually(t, "a request", func() bool { page = l.open(t); return page.Total > before })
	return page.Requests[len(page.Requests)-1]
}

func (l *live) open(t *testing.T) standalone.OpenRequestPage {
	t.Helper()
	var page standalone.OpenRequestPage
	w := l.get("/api/requests")
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
		t.Fatalf("/api/requests = %d, %s", w.Code, w.Body)
	}
	return page
}

// field is the name of the control whose label or legend is given.
func field(t *testing.T, page, label string) string {
	t.Helper()
	_, after, ok := strings.Cut(page, ">"+label+"</l")
	m := regexp.MustCompile(`name="(v\d+)"`).FindStringSubmatch(after)
	if !ok || m == nil {
		t.Fatalf("no control %q in %s", label, page)
	}
	return m[1]
}

// Every page shows what an agent wrote as text, never as markup.
func TestPagesShowAgentContentAsText(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a<b>.txt", "go")
	for _, path := range []string{"/", "/requests", "/runs", "/runs?agent=asker&status=succeeded", "/runs/" + req.Run, "/requests/" + req.ID, "/requests/" + req.ID + "?raw=1"} {
		w := l.get(path)
		page := w.Body.String()
		if w.Code != http.StatusOK || strings.Contains(page, "<script") || strings.Contains(page, "<b>") {
			t.Errorf("%s = %d: %s", path, w.Code, page)
		}
	}
	page := l.get("/requests/" + req.ID).Body.String()
	for _, want := range []string{
		"Some text &lt;script", "<dt>Fund</dt>", "x := 1", "&#43; &lt;script", `class="right">1,204.50<`,
		`<a href="https://example.com/report?a=1" rel="noreferrer noopener" target="_blank">example.com</a>`,
		`href="#cite-1">[1]`, `id="cite-3"`, ", page 3", `maxlength="100"`, `value="0" required> <span class="text">approve`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the request's page lacks %s", want)
		}
	}
	if strings.Contains(page, " checked") {
		t.Error("a choice is made already")
	}
	if strings.Count(page, "example.com/report") != 1 {
		t.Error("a citation is drawn more than once")
	}
}

// An answer from the form reaches the handler exactly as given, is asked
// for a name once a session, and closes the request.
func TestAnswerForm(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.txt", "go")
	path := "/requests/" + req.ID
	page := l.get(path).Body.String()
	verdict, note := field(t, page, "Verdict"), field(t, page, "note")
	row1, ok, total := field(t, page, "Answer"), field(t, page, "ok"), field(t, page, "total")
	form := func() url.Values {
		return url.Values{fieldOperator: {" Ann "}, verdict: {"1"}, row1: {"0"}, ok: {""}, total: {"1204.50"}, note: {"two\r\nlines "}}
	}
	for name, c := range map[string]struct {
		change func(v url.Values)
		says   string
		status int
	}{
		"no name":             {func(v url.Values) { v.Set(fieldOperator, " ") }, "say who is answering", 422},
		"a long name":         {func(v url.Values) { v.Set(fieldOperator, strings.Repeat("n", 101)) }, "too long", 422},
		"no name field":       {func(v url.Values) { v.Del(fieldOperator) }, "missing a field", 400},
		"no choice":           {func(v url.Values) { v.Del(verdict) }, "Choose an answer for &#34;Verdict&#34;", 422},
		"an unknown choice":   {func(v url.Values) { v.Set(verdict, "2") }, "unknown choice", 400},
		"an unknown field":    {func(v url.Values) { v.Set("v999", "1") }, "unknown field", 400},
		"a repeated field":    {func(v url.Values) { v.Add(verdict, "0") }, "repeated field", 400},
		"not a number":        {func(v url.Values) { v.Set(total, "1,204") }, "not a number", 422},
		"over the schema":     {func(v url.Values) { v.Set(note, strings.Repeat("n", 21)) }, "not one this request accepts", 422},
		"text and empty":      {func(v url.Values) { v.Set(note+fieldEmpty, "1") }, "choose one", 422},
		"not UTF-8":           {func(v url.Values) { v.Set(note, "a\xffb") }, "not UTF-8", 400},
		"an unseen character": {func(v url.Values) { v.Set(fieldOperator, "a\x00b") }, "cannot be shown", 422},
	} {
		f := form()
		c.change(f)
		w := l.post(path, f)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s = %d: %s", name, w.Code, w.Body)
		}
		if c.status == 422 && c.says != "not a number" && !strings.Contains(w.Body.String(), `value="1204.50"`) {
			t.Errorf("%s: what was typed is gone", name)
		}
	}
	w := l.post(path, form())
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/runs/asker.") {
		t.Fatalf("the answer = %d: %s", w.Code, w.Body)
	}
	run := w.Header().Get("Location")
	const want = `Ann {"note":"two\nlines ","records":{"r1":"approve","r2":{"total":1204.50}},"verdict":"drop \u003cb\u003e"}`
	answer := filepath.Join(l.dir, "Asker", "Outputs", "answer.txt")
	eventually(t, "the handler", func() bool { _, err := os.Stat(answer); return err == nil })
	if got, err := os.ReadFile(answer); err != nil || string(got) != want {
		t.Fatalf("the handler got %s, %v; want %s", got, err, want)
	}
	if w = l.get(path); !strings.Contains(w.Body.String(), "has been answered") || strings.Contains(w.Body.String(), "<form") || !strings.Contains(w.Body.String(), run) {
		t.Fatalf("answered, the page = %s", w.Body)
	}
	if w = l.post(path, form()); w.Code != http.StatusSeeOther || w.Header().Get("Location") != path {
		t.Fatalf("a second answer = %d", w.Code)
	}
	if n := l.open(t).Total; n != 0 {
		t.Fatalf("%d open", n)
	}
	// The name is remembered, for this session alone.
	next := l.drop(t, "b.txt", "go again")
	if page = l.get("/requests/" + next.ID).Body.String(); !strings.Contains(page, `name="operator" value="Ann"`) {
		t.Fatal("the name is asked again")
	}
	other, _ := signedIn(l.s)
	if strings.Contains(ask(l.s, "GET", "/requests/"+next.ID, "", cookie(other)).Body.String(), "Ann") {
		t.Fatal("another session has the name")
	}
}

// The API takes the same answers, with a session or the token.
func TestAnswerAPI(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.json", `{"type":"string"}`)
	path := "/api/requests/" + req.ID + "/response"
	asJSON := header("Content-Type", "application/json")
	bearer := header("Authorization", "Bearer "+testToken)
	send := func(body string, opts ...reqOption) *httptest.ResponseRecorder {
		return settled(func() *httptest.ResponseRecorder {
			return ask(l.s, "POST", path, body, append([]reqOption{asJSON}, opts...)...)
		})
	}
	session := func(r *http.Request) { r.AddCookie(l.c); r.Header["X-Csrf-Token"] = []string{l.csrf} }
	for name, c := range map[string]struct {
		w      *httptest.ResponseRecorder
		status int
	}{
		"a session without a name": {send(`{"value":"x"}`, session), 422},
		"the wrong type":           {send(`{"value":7}`, bearer), 422},
		"no value":                 {send(`{"operator":"Ann"}`, bearer), 400},
		"an unknown key":           {send(`{"value":"x","by":"root"}`, bearer), 400},
		"a repeated key":           {send(`{"value":"x","value":"y"}`, bearer), 400},
		"two values":               {send(`{"value":"x"}{}`, bearer), 400},
		"a form":                   {ask(l.s, "POST", path, "value=x", bearer), 415},
		"too large a value":        {send(`{"value":"`+strings.Repeat("x", maxValue)+`"}`, bearer), 413},
		"too large a body":         {send(strings.Repeat(" ", maxAnswerBody+1), bearer), 413},
		"an unknown request":       {ask(l.s, "POST", "/api/requests/asker.x.1.0/response", `{"value":"x"}`, asJSON, bearer), 404},
	} {
		if c.w.Code != c.status || !strings.Contains(c.w.Body.String(), `"error"`) {
			t.Errorf("%s = %d: %s", name, c.w.Code, c.w.Body)
		}
	}
	var first, again standalone.Accepted
	w := send(`{"value":"x"}`, bearer)
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil || w.Code != http.StatusAccepted || !first.Created {
		t.Fatalf("the answer = %d: %s", w.Code, w.Body)
	}
	w = send(`{"value":"y","operator":"Bob"}`, session)
	if err := json.Unmarshal(w.Body.Bytes(), &again); err != nil || w.Code != http.StatusAccepted || again.Created || again.Run != first.Run {
		t.Fatalf("a repeat = %d: %s", w.Code, w.Body)
	}
	eventually(t, "the handler", fileIs(filepath.Join(l.dir, "Asker", "Outputs", "answer.txt"), ` "x"`))
	if name := l.s.sessions.operator(l.s.sessions.m[l.c.Value]); name != "" {
		t.Fatalf("the session is %q's, who recorded nothing", name)
	}
	w = l.get("/api/requests/" + req.ID)
	if !strings.Contains(w.Body.String(), `"answered_by":"`+first.Run+`"`) || !strings.Contains(w.Body.String(), `"response_schema":{"type":"string"}`) {
		t.Fatalf("the request = %s", w.Body)
	}
	// Once told to stop, nothing more is taken: first the signal, then stop.
	next := l.drop(t, "b.json", `{"type":"boolean"}`)
	path = "/api/requests/" + next.ID + "/response"
	l.s.h.stopRun()
	if w = send(`{"value":true}`, bearer); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("after the signal = %d: %s", w.Code, w.Body)
	}
}

func TestRunsAPI(t *testing.T) {
	l := newLive(t)
	var last standalone.OpenRequest
	for _, f := range []string{"1.txt", "2.txt", "3.txt"} {
		last = l.drop(t, f, "go "+f)
	}
	read := func(path string, v any) {
		t.Helper()
		w := l.get(path)
		if err := json.Unmarshal(w.Body.Bytes(), v); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", path, w.Code, w.Body)
		}
	}
	var page runList
	read("/api/runs?agent=asker&limit=2", &page)
	if len(page.Runs) != 2 || !page.More || page.Next != page.Runs[1].Run || page.Runs[0].Input != "3.txt" || page.Runs[0].Agent != "asker" {
		t.Fatalf("first page = %+v", page)
	}
	next := page.Next
	page = runList{}
	read("/api/runs?agent=asker&limit=2&after="+next, &page)
	if len(page.Runs) != 1 || page.More || page.Next != "" || page.Runs[0].Input != "1.txt" {
		t.Fatalf("second page = %+v", page)
	}
	page = runList{}
	read("/api/runs?agent=asker&status=failed", &page)
	if len(page.Runs) != 0 || page.Runs == nil {
		t.Fatalf("failed = %+v", page)
	}
	var st standalone.RunStatus
	read("/api/runs/"+last.Run, &st)
	if st.Phase != agent.PhaseSucceeded || len(st.Requests) != 1 || len(st.Artifacts) != 1 {
		t.Fatalf("status = %+v", st)
	}
	for path, want := range map[string]int{
		"/api/runs": 400, "/api/runs?agent=nobody": 404, "/api/runs?agent=asker&status=running": 400, "/api/runs?agent=asker&status=waiting": 400, "/api/runs?agent=asker&limit=0": 400,
		"/api/runs?agent=asker&agent=asker": 400, "/api/runs?agent=asker&x=1": 400, "/api/runs?agent=asker&after=asker.none": 404,
		"/api/runs/asker.none": 404, "/api/requests/asker.none.1.0": 404, "/api/requests/x": 404, "/api/requests/" + strings.Repeat("A", 200) + ".1.0": 404, "/api/requests?after=x": 404, "/api/requests?limit=x": 400,
		"/runs?agent=nobody": 404, "/runs/asker.none": 404, "/requests/x": 404, "/requests?x=1": 400,
	} {
		if w := l.get(path); w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}

// An artifact is a download whatever the agent called it, and only of the
// run that published it.
func TestDownload(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.txt", "go")
	st, err := l.s.h.ws.Load().Status(context.Background(), req.Run)
	if err != nil {
		t.Fatal(err)
	}
	digest := st.Artifacts[0].Digest
	for _, prefix := range []string{"/runs/", "/api/runs/"} {
		w := l.get(prefix + req.Run + "/artifacts/" + digest)
		if w.Code != http.StatusOK || w.Body.String() != "- old\n+ "+markup+"\n" {
			t.Fatalf("the download = %d: %s", w.Code, w.Body)
		}
		h := w.Header()
		if h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Disposition") != "attachment; filename=diff.txt" || h.Get("Content-Length") != "36" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("headers = %v", h)
		}
	}
	if w := ask(l.s, "HEAD", "/runs/"+req.Run+"/artifacts/"+digest, "", cookie(l.c)); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("HEAD = %d, %d bytes", w.Code, w.Body.Len())
	}
	for _, bad := range []string{strings.Repeat("0", 64), "x", strings.ToUpper(digest)} {
		if w := l.get("/runs/" + req.Run + "/artifacts/" + bad); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d", bad, w.Code)
		}
	}
}

// Content published under two names downloads under the one followed.
func TestDownloadNames(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.txt", "twice")
	page := l.get("/runs/" + req.Run).Body.String()
	var got []string
	for _, m := range regexp.MustCompile(`href="(/runs/[^"]*/artifacts/[^"]*)"`).FindAllStringSubmatch(page, -1) {
		w := l.get(html.UnescapeString(m[1]))
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s = %d, %v", m[1], w.Code, err)
		}
		got = append(got, params["filename"])
	}
	if want := []string{"diff.txt", aliasName}; !slices.Equal(got, want) {
		t.Errorf("downloaded as %q, want %q", got, want)
	}
	st, err := l.s.h.ws.Load().Status(context.Background(), req.Run)
	if err != nil {
		t.Fatal(err)
	}
	if w := l.get("/api/runs/" + req.Run + "/artifacts/" + st.Artifacts[0].Digest + "?name=other.txt"); w.Code != http.StatusNotFound {
		t.Errorf("a name the run did not publish = %d", w.Code)
	}
	for _, q := range []string{"?nam=diff.txt", "?name=diff.txt&name=x", "?name=%zz"} {
		if w := l.get("/api/runs/" + req.Run + "/artifacts/" + st.Artifacts[0].Digest + q); w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", q, w.Code)
		}
	}
}

// Text is shown in a page up to the limit, whatever size the record says.
func TestInlineTextKeepsItsLimit(t *testing.T) {
	l := newLive(t)
	run := l.drop(t, "a.txt", "go").Run
	ws := l.s.h.ws.Load()
	st, err := ws.Status(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	size := int(st.Artifacts[0].Size)
	st.Artifacts[0].Size = 1
	r := &request{Request: httptest.NewRequest("GET", "/", nil)}
	for limit, want := range map[int]int{size - 1: 0, size: size} {
		if got, err := l.s.inlineText(r, ws, &st, st.Artifacts[0].Digest, limit); err != nil || len(got) != want {
			t.Errorf("limit %d = %d bytes, %v; want %d", limit, len(got), err, want)
		}
	}
}

// working gives the agent a file that keeps it at work, and waits for its
// run to be.
func (l *live) working(t *testing.T, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, "Asker", "Inbox", name), []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Runs []struct{ Run, Phase string }
	}
	eventually(t, "the run at work", func() bool {
		w := l.get("/api/runs?agent=asker&status=runnable")
		return json.Unmarshal(w.Body.Bytes(), &page) == nil && len(page.Runs) == 1 && page.Runs[0].Phase == "running"
	})
	return page.Runs[0].Run
}

// A run is stopped from its page, after a page that asks; once it is, or
// has ended, there is nothing to stop.
func TestStopFromAPage(t *testing.T) {
	l := newLive(t)
	run := l.working(t, "a<b>.txt")
	link := `<a href="/runs/` + run + `/stop">`
	if page := l.get("/runs/" + run).Body.String(); !strings.Contains(page, link) {
		t.Fatalf("no link to stop the run: %s", page)
	}
	w := l.get("/runs/" + run + "/stop")
	if page := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(page, "a&lt;b&gt;.txt") || !strings.Contains(page, "cannot be undone") || strings.Contains(page, "http-equiv") {
		t.Fatalf("the question = %d: %s", w.Code, page)
	}
	if st := l.get("/runs/" + run).Body.String(); !strings.Contains(st, "running") {
		t.Fatal("asking stopped the run")
	}
	w = l.post("/runs/"+run+"/stop", url.Values{})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/runs/"+run {
		t.Fatalf("stopping = %d: %s", w.Code, w.Body)
	}
	eventually(t, "the run stopped", func() bool { return strings.Contains(l.get("/runs/"+run).Body.String(), "cancelled (operator)") })
	if page := l.get("/runs/" + run).Body.String(); strings.Contains(page, link) {
		t.Fatal("a stopped run can still be stopped")
	}
	for _, w := range []*httptest.ResponseRecorder{l.get("/runs/" + run + "/stop"), l.post("/runs/"+run+"/stop", url.Values{})} {
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/runs/"+run {
			t.Errorf("a stopped run's question = %d", w.Code)
		}
	}
	if w := l.post("/runs/nope/stop", url.Values{}); w.Code != http.StatusNotFound {
		t.Errorf("an unknown run = %d", w.Code)
	}
}

func TestStopByAPI(t *testing.T) {
	l := newLive(t)
	run := l.working(t, "a.txt")
	stop := func(run string) *httptest.ResponseRecorder {
		return ask(l.s, "POST", "/api/runs/"+run+"/stop", "", header("Authorization", "Bearer "+l.s.token))
	}
	if w := stop(run); w.Code != http.StatusAccepted || strings.TrimSpace(w.Body.String()) != `{"run":"`+run+`","ended":false}` {
		t.Fatalf("stopping = %d: %s", w.Code, w.Body)
	}
	eventually(t, "the run stopped", func() bool { return strings.Contains(l.get("/api/runs/"+run).Body.String(), `"cancelled"`) })
	if w := stop(run); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("asked again once stopped = %d: %s", w.Code, w.Body)
	}
	ended := l.drop(t, "b.txt", "go").Run
	eventually(t, "the other run over", func() bool { return strings.Contains(l.get("/api/runs/"+ended).Body.String(), `"succeeded"`) })
	if w := stop(ended); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended":true`) {
		t.Fatalf("an ended run = %d: %s", w.Code, w.Body)
	}
	if w := stop("nope"); w.Code != http.StatusNotFound {
		t.Fatalf("an unknown run = %d", w.Code)
	}
	// Told to stop, the process takes no more.
	l.s.h.mu.Lock()
	l.s.h.state = stateStopping
	l.s.h.mu.Unlock()
	if w := stop(ended); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("while closing = %d", w.Code)
	}
}

// Choices that differ only in their spaces are shown with all of them.
func TestChoicesKeepTheirSpaces(t *testing.T) {
	l := newLive(t)
	page := l.get("/requests/" + l.drop(t, "a.txt", `{"enum":["a ","a  "]}`).ID).Body.String()
	for _, want := range []string{`<span class="text">&#34;a &#34;</span>`, `<span class="text">&#34;a  &#34;</span>`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %s in the page", want)
		}
	}
	if css := l.get("/static/style.css").Body.String(); !strings.Contains(css, ".text { white-space: pre-wrap;") {
		t.Error("the text class does not keep spaces")
	}
}

// failingReader gives its content and then fails.
type failingReader struct {
	r   io.Reader
	err error
}

func (f *failingReader) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	if errors.Is(err, io.EOF) {
		err = f.err
	}
	return n, err
}

// The client never has a wrong artifact's last bytes, nor a 200 for one
// known wrong before it was sent.
func TestCopyVerified(t *testing.T) {
	s := newTestServer(t)
	s.h.writeTimeout = writeTimeout
	for _, size := range []int{0, 1, 64 << 10, 64<<10 + 1, 200_000} {
		content := bytes.Repeat([]byte("x"), size)
		for _, bad := range []error{nil, errors.New("wrong digest"), io.ErrUnexpectedEOF} {
			var r io.Reader = bytes.NewReader(content)
			if bad != nil {
				r = &failingReader{r, bad}
			}
			w := httptest.NewRecorder()
			committed := false
			sent, err := s.copyVerified(context.Background(), w, r, func() { committed = true })
			switch {
			case !errors.Is(err, bad) || sent != committed:
				t.Errorf("%d bytes, %v: err %v, sent %v", size, bad, err, sent)
			case bad == nil && (w.Body.Len() != size || !committed):
				t.Errorf("%d bytes: %d sent", size, w.Body.Len())
			case bad != nil && size > 0 && w.Body.Len() >= size, bad != nil && size <= 64<<10 && committed:
				t.Errorf("%d bytes, %v: %d sent, committed %v", size, bad, w.Body.Len(), committed)
			}
		}
	}
}

// A page past the bound is refused, not built.
func TestLongPage(t *testing.T) {
	b := pageBuffer{max: 10}
	if _, err := b.Write(make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("x")); !errors.Is(err, errLongPage) {
		t.Fatalf("Write = %v", err)
	}
	s := newTestServer(t)
	w := httptest.NewRecorder()
	s.render(w, http.StatusOK, "error", &view{Data: strings.Repeat("<", maxPage/2)})
	if w.Code != http.StatusInternalServerError || w.Body.Len() > 1000 {
		t.Fatalf("a long page = %d, %d bytes", w.Code, w.Body.Len())
	}
}

// An answer held at the store when the process is told to stop is
// finished, and the workspace closes after it.
func TestStopWaitsForAnswers(t *testing.T) {
	l := newLive(t)
	ws := l.s.h.admit()
	if ws == nil {
		t.Fatal("not admitted")
	}
	stopped := make(chan struct{})
	go func() {
		l.s.h.stop(context.Background(), &http.Server{ReadHeaderTimeout: time.Second}, func() {}, newGate())
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stopped with an answer being recorded")
	case <-time.After(200 * time.Millisecond):
	}
	if l.s.h.admit() != nil {
		t.Fatal("admitted while stopping")
	}
	l.s.h.writes.Done()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
}

// A request too long to draw is still shown, and answered.
func TestLongRequestIsAnswerable(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "long.txt", "long")
	for _, q := range []string{"", "?raw=1"} {
		w := l.get("/requests/" + req.ID + q)
		if page := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(page, "too long to show") || !strings.Contains(page, `name="vjson"`) || len(page) > 100_000 {
			t.Fatalf("%q = %d, %d bytes", q, w.Code, len(page))
		}
	}
	w := l.post("/requests/"+req.ID, url.Values{fieldOperator: {"Ann"}, fieldRaw: {`"ok"`}})
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/runs/") {
		t.Fatalf("the answer = %d: %.500s", w.Code, w.Body)
	}
}

// A file that cannot be read is said to be, and the request is answered all
// the same; its download is refused.
func TestUnreadableArtifact(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.txt", "go")
	st, err := l.s.h.ws.Load().Status(context.Background(), req.Run)
	if err != nil {
		t.Fatal(err)
	}
	digest := st.Artifacts[0].Digest
	file := filepath.Join(l.dir, ".maestro-agents", "store", "artifacts", digest)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 1
	if err = os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", "?raw=1"} {
		w := l.get("/requests/" + req.ID + q)
		if page := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(page, "could not be read") || !strings.Contains(page, "<form") || !strings.Contains(page, "Some text") {
			t.Fatalf("%q = %d: %s", q, w.Code, page)
		}
	}
	if w := l.get("/runs/" + req.Run + "/artifacts/" + digest); w.Code != http.StatusInternalServerError {
		t.Fatalf("the download = %d", w.Code)
	}
}

// An answer wrong in very many places is refused with its draft and some of
// the mistakes, not all.
func TestManyMistakes(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.json", `{"type":"array","items":{"enum":["`+strings.Repeat("allowed", 20)+`"]}}`)
	draft := "[" + strings.Repeat("1,", 200_000) + "1]"
	w := l.post("/requests/"+req.ID, url.Values{fieldOperator: {"Ann"}, fieldRaw: {draft}})
	if page := w.Body.String(); w.Code != http.StatusUnprocessableEntity || !strings.Contains(page, "and more") || !strings.Contains(page, draft) || len(page) > len(draft)+20_000 {
		t.Fatalf("= %d, %d bytes: %.600s", w.Code, w.Body.Len(), w.Body)
	}
}

// A guided answer is measured as it was typed, markup and all.
func TestGuidedAnswerSize(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.json", `{"type":"string"}`)
	w := l.post("/requests/"+req.ID, url.Values{fieldOperator: {"Ann"}, "v1": {strings.Repeat("<&>", 200_000)}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("= %d: %.600s", w.Code, w.Body)
	}
}
