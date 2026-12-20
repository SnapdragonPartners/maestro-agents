package apphost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The bounds on an answer: its value, as a request itself is bounded, and
// the name typed with it.
const (
	maxValue    = 1 << 20
	maxOperator = 100
)

// The refusals of an answer before the workspace sees it.
var (
	errStopping   = errors.New("the app is closing: open it again first")
	errNoOperator = errors.New("say who is answering")
	errOperator   = errors.New("the name is too long or has a character that cannot be shown")
	errValueSize  = errors.New("the answer is larger than the 1 MiB this app takes")
)

// answer is the one way an answer is given, whatever page, route or
// renderer took it (ADR 0032, item 20). It admits one only while the
// process runs and has not been told to stop; stop waits for those
// admitted, so an answer is refused, or its run is durable. It settles the
// operator's name: the one given, else the session's, which a session must
// have and a bearer token (no session) need not. The name is kept for the
// session once an answer under it is recorded.
func (h *process) answer(ctx context.Context, sess *session, a standalone.Answer) (standalone.Accepted, error) {
	a.Operator = strings.TrimSpace(a.Operator)
	if a.Operator == "" {
		a.Operator = h.srv.sessions.operator(sess)
	}
	if err := checkAnswer(sess, &a); err != nil {
		// No one is asked to fix an answer that could never be taken: a
		// closed request says so first (ADR 0034, item 14).
		if ws := h.ws.Load(); ws != nil {
			if req, rerr := ws.Request(context.WithoutCancel(ctx), a.Request); rerr == nil && req.ClosedBy != "" {
				return standalone.Accepted{}, fmt.Errorf("%w: request %q, by run %s", standalone.ErrRequestClosed, a.Request, req.ClosedBy)
			}
		}
		return standalone.Accepted{}, err
	}
	ws := h.admit()
	if ws == nil {
		return standalone.Accepted{}, errStopping
	}
	defer h.writes.Done()
	acc, err := ws.Accept(ctx, a)
	if err == nil && acc.Created && sess != nil {
		h.srv.sessions.setOperator(sess, a.Operator)
	}
	return acc, err //nolint:wrapcheck // failure maps it
}

// checkAnswer refuses what no answer may hold: no operator's name under a
// session, one that cannot be recorded, or too large a value.
func checkAnswer(sess *session, a *standalone.Answer) error {
	switch {
	case a.Operator == "" && sess != nil:
		return errNoOperator
	case len(a.Operator) > maxOperator || !utf8.ValidString(a.Operator) ||
		strings.ContainsFunc(a.Operator, func(r rune) bool { return !unicode.IsPrint(r) }):
		return errOperator
	case len(a.Value) > maxValue:
		return errValueSize
	}
	return nil
}

// cancelRun asks a run to stop, for a page or the API, admitted as an answer
// is. It needs no name: nothing records who asked.
func (h *process) cancelRun(ctx context.Context, run string) (standalone.Stopped, error) {
	ws := h.admit()
	if ws == nil {
		return standalone.Stopped{}, errStopping
	}
	defer h.writes.Done()
	return ws.Stop(ctx, run) //nolint:wrapcheck // failure maps it
}

// admit counts in an answer or a request to stop a run, or returns nil when
// the process is not running or has been told to stop: the signal ends
// runCtx, and the watch, before stop sets the state.
func (h *process) admit() *standalone.Workspace {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != stateRunning || h.runCtx.Err() != nil {
		return nil
	}
	h.writes.Add(1)
	return h.ws.Load()
}

// failure is what to tell a client of an error: a status and a message
// with nothing of the store's in it.
func (s *server) failure(err error) (int, string) {
	var rf *refusal
	switch {
	case errors.As(err, &rf):
		return rf.status, rf.msg
	case errors.Is(err, standalone.ErrNoRun):
		return http.StatusNotFound, "no such run"
	case errors.Is(err, standalone.ErrNoRequest):
		return http.StatusNotFound, "no such request"
	case errors.Is(err, standalone.ErrNoAgent):
		return http.StatusNotFound, "no such agent"
	case errors.Is(err, errNoOperator), errors.Is(err, errOperator):
		return http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, errValueSize):
		return http.StatusRequestEntityTooLarge, err.Error()
	case errors.Is(err, errStopping):
		return http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, store.ErrUnusable) && errors.Is(err, standalone.ErrUnknownOutcome):
		return http.StatusServiceUnavailable, "it may or may not have been recorded: open the app again to see"
	case errors.Is(err, standalone.ErrUnknownOutcome):
		return http.StatusServiceUnavailable, "it may or may not have been recorded: reload the page to see"
	case errors.Is(err, standalone.ErrRequestClosed):
		return http.StatusConflict, "this request was closed without an answer, so it can no longer be answered"
	case errors.Is(err, standalone.ErrBusy):
		return http.StatusConflict, "the agent is still working on this item: try again in a moment"
	case errors.Is(err, agent.ErrInvalidResponse):
		return http.StatusUnprocessableEntity, invalidAnswer(err)
	case errors.Is(err, standalone.ErrInvalid):
		return http.StatusUnprocessableEntity, "this request cannot be answered here"
	}
	s.h.logger.Error("apphost: a request failed", "error", err)
	return http.StatusInternalServerError, "something went wrong; the app's log says what"
}

// invalidAnswer is what the schema said of an answer, without the errors
// around it.
func invalidAnswer(err error) string {
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, agent.ErrInvalidResponse.Error()+": "); ok {
		msg = after
	}
	return "the answer is not one this request accepts: " + clip(msg)
}

// maxMistakes bounds what is said of an answer's mistakes: a schema can
// find one in every row.
const maxMistakes = 4 << 10

// clip cuts a long message at a character.
func clip(msg string) string {
	if len(msg) <= maxMistakes {
		return msg
	}
	return strings.ToValidUTF8(msg[:maxMistakes], "") + " … and more"
}

// fail answers an API request with an error.
func (s *server) fail(w http.ResponseWriter, err error) {
	status, msg := s.failure(err)
	s.json(w, status, apiError{Error: msg, Class: classOf(err)})
}

// classOf is an API error's class, for a client to tell apart refusals
// that share a status: empty unless one is defined.
func classOf(err error) string {
	if errors.Is(err, standalone.ErrRequestClosed) {
		return classRequestClosed
	}
	return ""
}

// classRequestClosed is the API's class for an answer to a closed request
// (ADR 0034, item 14), a 409 like a busy agent's, but never worth a retry.
const classRequestClosed = "request_closed"

// failPage answers a page's request with an error.
func (s *server) failPage(w http.ResponseWriter, err error) {
	status, msg := s.failure(err)
	s.render(w, status, "error", &view{Title: http.StatusText(status), Data: msg})
}

// workspace is the open workspace. Before setup it answers the request
// itself, a page's with the way to setup, and returns nil.
func (s *server) workspace(w http.ResponseWriter, r *request) *standalone.Workspace {
	ws := s.h.ws.Load()
	if ws != nil {
		return ws
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.json(w, http.StatusServiceUnavailable, apiError{Error: "setup is not finished"})
	} else {
		redirect(w, "/setup")
	}
	return nil
}

// stamp is a time for a person, by this computer's clock.
func stamp(t time.Time) string { return t.Local().Format("2 Jan 2006 15:04:05") }

// sizeOf is a size in bytes for a person.
func sizeOf(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}
