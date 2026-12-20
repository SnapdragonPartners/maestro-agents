package apphost

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// A request closed without an answer is a definite refusal on every
// answer surface, and stays readable as closed (ADR 0034, item 14).
func TestClosedRequest(t *testing.T) {
	var answer bundle.Answer
	var rerr error
	l := rendered(t, func(e *bundle.RendererEnv, _ http.ResponseWriter, r *http.Request) {
		_, rerr = e.Respond(r, answer)
	})
	req := l.drop(t, "a.json", `{"type":"string"}`)
	st, ok := l.s.h.ws.Load().Store().(store.Store)
	if !ok {
		t.Fatal("the workspace's store takes no writes")
	}
	// The asking run may still hold its instance a moment.
	eventually(t, "the request expired", func() bool {
		c, err := agent.ExpireRequest(context.Background(), st, agent.RequestRef{Instance: req.Instance, ID: req.ID}, agent.EndOptions{Owner: "test"})
		return err == nil && !c.Pending
	})

	w := ask(l.s, "POST", "/api/requests/"+req.ID+"/response", `{"value":"x"}`,
		header("Content-Type", "application/json"), header("Authorization", "Bearer "+testToken))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"class":"request_closed"`) {
		t.Fatalf("the API's answer = %d: %s", w.Code, w.Body)
	}
	w = l.get("/api/requests/" + req.ID)
	for _, want := range []string{`"closed_by":"closure-`, `"closed_reason":"expired"`, `"answered_by":""`, `"answerable":false`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("the request lacks %s: %s", want, w.Body)
		}
	}
	w = l.get("/requests/" + req.ID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "the time to answer it ran out") || strings.Contains(w.Body.String(), "<form") {
		t.Fatalf("the request page = %d: %s", w.Code, w.Body)
	}
	form := url.Values{fieldCSRF: {l.csrf}, fieldOperator: {"Ann"}}
	w = ask(l.s, "POST", "/requests/"+req.ID, form.Encode(), cookie(l.c))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/requests/"+req.ID {
		t.Fatalf("the form's answer = %d, %q", w.Code, w.Header().Get("Location"))
	}
	// Closed comes first: nobody is asked for a name, or a smaller value,
	// for an answer that could never be taken.
	for _, a := range []bundle.Answer{
		{Request: req.ID, Operator: "Ann", Value: []byte(`"x"`)},
		{Request: req.ID, Value: []byte(`"x"`)},
		{Request: req.ID, Operator: "Ann", Value: []byte(`"` + strings.Repeat("x", maxValue) + `"`)},
	} {
		answer, rerr = a, nil
		l.send("POST", "/agents/asks/", "", header("X-Csrf-Token", l.csrf))
		if !errors.Is(rerr, bundle.ErrRequestClosed) {
			t.Fatalf("the renderer's answer %.40s = %v, want bundle.ErrRequestClosed", a.Value, rerr)
		}
	}
	// The fallback's read outlives the answer's context.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.s.h.answer(gone, l.s.sessions.m[l.c.Value], standalone.Answer{Request: req.ID, Value: []byte(`"x"`)}); !errors.Is(err, standalone.ErrRequestClosed) {
		t.Fatalf("a nameless answer, its context ended = %v", err)
	}
	w = ask(l.s, "POST", "/api/requests/"+req.ID+"/response", `{"value":"x"}`, header("Content-Type", "application/json"),
		cookie(l.c), header("X-Csrf-Token", l.csrf))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"class":"request_closed"`) {
		t.Fatalf("a session's nameless answer = %d: %s", w.Code, w.Body)
	}
	w = l.get("/api/requests")
	if page := l.open(t); len(page.Requests) != 0 || !strings.Contains(w.Body.String(), `"next":`) {
		t.Fatalf("the open requests = %+v: %s", page, w.Body)
	}
}

// A form sent from a page drawn before an operator's cancel closed the
// request is sent back to the request, which now says it is closed.
func TestFormMeetsAClosure(t *testing.T) {
	l := newLive(t)
	req := l.drop(t, "a.json", `{"type":"string"}`)
	page := l.get("/requests/" + req.ID).Body.String()
	st, _ := l.s.h.ws.Load().Store().(store.Store)
	eventually(t, "the request closed", func() bool {
		c, err := agent.CloseRequest(context.Background(), st, agent.RequestRef{Instance: req.Instance, ID: req.ID}, store.CancelOperator, agent.EndOptions{Owner: "test"})
		return err == nil && !c.Pending
	})
	form := url.Values{fieldCSRF: {l.csrf}, fieldOperator: {"Ann"}, field(t, page, "Answer"): {"x"}}
	w := ask(l.s, "POST", "/requests/"+req.ID, form.Encode(), cookie(l.c))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/requests/"+req.ID {
		t.Fatalf("the form's answer = %d, %q: %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	if body := l.get("/requests/" + req.ID).Body.String(); !strings.Contains(body, "it was cancelled") {
		t.Fatalf("the request page: %s", body)
	}
}
