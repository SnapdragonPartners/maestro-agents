package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The errors RendererEnv.Respond returns, for a renderer to tell its user.
// Any other is the host's own trouble.
var (
	// ErrNotAllowed: the call is not from a request that may change
	// something. See RendererEnv.Respond.
	ErrNotAllowed = errors.New("bundle: answers are given only while handling a POST, PUT, PATCH or DELETE")
	// ErrNoOperator: nobody is named as answering, or the name cannot be
	// recorded: ask for one and pass it as Answer.Operator.
	ErrNoOperator = errors.New("bundle: the answer needs the name of who gives it")
	// ErrNoRequest: no such request of this bundle's agents.
	ErrNoRequest = errors.New("bundle: no such request")
	// ErrBusy: the request's agent is still at work on the item. The
	// request stays open: try again in a moment.
	ErrBusy = errors.New("bundle: the agent is busy with this item")
	// ErrRequestClosed: the request was closed without an answer, by an
	// expiry or an operator's cancel (ADR 0034, item 14). It can no longer
	// be answered: do not retry.
	ErrRequestClosed = errors.New("bundle: the request is closed")
	// ErrInvalidAnswer: the request's response schema, or the host, does
	// not accept the answer.
	ErrInvalidAnswer = errors.New("bundle: the answer is not accepted")
	// ErrStopping: the host is closing and takes no more answers.
	ErrStopping = errors.New("bundle: the host is stopping")
	// ErrUnknownOutcome: the answer may or may not have been recorded: read
	// the request again before answering again.
	ErrUnknownOutcome = errors.New("bundle: the answer may or may not have been recorded")
)

// RendererEnv is what a host gives a bundle's Renderer (ADR 0032, items 2
// and 16). It names no directory, and nothing in it is a credential.
type RendererEnv struct {
	// Store reads what the runs wrote: every agent's, not this bundle's
	// alone.
	Store store.Reader
	// Respond answers a request of this bundle's agents, for r, the request the
	// renderer is handling, and returns the run that acts on the answer, which
	// has yet to. A request answered before returns the run that answered it,
	// while the program still has its handler; one whose handler it no longer
	// has, or whose ID a run of another type took, is ErrInvalidAnswer,
	// answered or not. A request closed without an answer is ErrRequestClosed.
	// It works only while the handler given r runs, and only if r's method is
	// neither GET nor HEAD: otherwise ErrNotAllowed, and nothing is recorded.
	Respond func(r *http.Request, a Answer) (run string, err error)
	// Operator is the name the session of a request's context last answered
	// under, empty if none.
	Operator func(ctx context.Context) string
	// CSRF is what every request of that session but a GET or HEAD must
	// carry, as a urlencoded form's field "csrf" or the header X-CSRF-Token.
	CSRF func(ctx context.Context) string
	// Base is the path the renderer is mounted at, with its final slash:
	// "/agents/<bundle>/". Requests carry their whole path.
	Base string
	// Agents are the bundle's configured agents.
	Agents []ConfiguredAgent
}

// ConfiguredAgent is an agent a host runs.
type ConfiguredAgent struct {
	// Name is its name in the host's configuration: its instances' IDs
	// start with it and a '.'.
	Name string
	// Title is its display name, and Type its agent type.
	Title, Type string
}

// Answer is an answer to a request (ADR 0030).
type Answer struct {
	// Request is the request's ID.
	Request string
	// Operator is the name of who answers, recorded as attribution; empty
	// for the session's (RendererEnv.Operator).
	Operator string
	// Value is the answer, which the request's response schema must accept.
	Value json.RawMessage
}
