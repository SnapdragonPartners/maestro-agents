package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/internal/jsonschema"
	"github.com/SnapdragonPartners/maestro-agents/internal/storecore"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/strictjson"
)

// The kinds of request (ADR 0024, item 11): a closed set.
const (
	// RequestApproval asks for yes or no on a stated action.
	RequestApproval = "approval"
	// RequestChoice asks for one or more of the stated options.
	RequestChoice = "choice"
	// RequestInput asks the responder to supply a value.
	RequestInput = "input"
	// RequestReview asks for a judgement on presented content, possibly
	// with corrections.
	RequestReview = "review"
)

var requestKinds = map[string]bool{ //nolint:gochecknoglobals // a fixed set
	RequestApproval: true, RequestChoice: true, RequestInput: true, RequestReview: true,
}

// Limits on requests (ADR 0030).
const (
	// MaxRequests is the most requests one run may open.
	MaxRequests = 100
	// MaxRequestBytes is the longest a request may be, JSON-encoded.
	MaxRequestBytes = 1 << 20
	// MaxRequestTitle is the longest title, in bytes.
	MaxRequestTitle = 200
	// MaxRequestPrompt is the longest prompt, in bytes.
	MaxRequestPrompt = 4096
	// MaxRequestExpiry is the longest period a request kind may ask for
	// (ADR 0034, item 3).
	MaxRequestExpiry = 365 * 24 * time.Hour
	// MaxReasonCode is the longest request reason code, in bytes (ADR
	// 0034, item 1).
	MaxReasonCode = 64
	// MaxReasonDescription is the longest request reason description, in
	// bytes.
	MaxReasonDescription = 200
)

var (
	// ErrInvalidRequest reports a request ADR 0030 refuses, or an ID
	// that names no request.
	ErrInvalidRequest = errors.New("agent: invalid request")
	// ErrInvalidResponse reports a response value its request's schema
	// refuses.
	ErrInvalidResponse = errors.New("agent: invalid response")
)

// RequestKind is one kind of request an agent type may open, and the
// submitted agent type that handles its responses (ADR 0030). Expiry is the
// period a request of the kind asks to stay open for, in whole seconds,
// zero for none: the host's policy (RequestExpiry) decides whether it gets
// a deadline at all, and caps it (ADR 0034, item 3). The manifest lists it
// as expiry_seconds, omitted when zero.
type RequestKind struct {
	Kind    string        `json:"kind"`
	Handler string        `json:"handler"`
	Expiry  time.Duration `json:"-"`
}

// requestKindJSON is RequestKind as a manifest encodes it.
type requestKindJSON struct {
	Kind          string `json:"kind"`
	Handler       string `json:"handler"`
	ExpirySeconds int64  `json:"expiry_seconds,omitempty"`
}

// MarshalJSON encodes the kind with its expiry in seconds.
func (k RequestKind) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(requestKindJSON{Kind: k.Kind, Handler: k.Handler, ExpirySeconds: int64(k.Expiry / time.Second)})
	if err != nil {
		return nil, fmt.Errorf("agent: encode request kind %q: %w", k.Kind, err)
	}
	return b, nil
}

// UnmarshalJSON decodes what MarshalJSON writes.
func (k *RequestKind) UnmarshalJSON(b []byte) error {
	var j requestKindJSON
	if err := strictjson.Decode(b, &j); err != nil {
		return fmt.Errorf("agent: decode request kind: %w", err)
	}
	if j.ExpirySeconds < 0 || j.ExpirySeconds > int64(MaxRequestExpiry/time.Second) {
		return fmt.Errorf("agent: request kind %q: expiry_seconds %d out of range", j.Kind, j.ExpirySeconds)
	}
	*k = RequestKind{Kind: j.Kind, Handler: j.Handler, Expiry: time.Duration(j.ExpirySeconds) * time.Second}
	return nil
}

// RequestReason is a reason an agent type's requests may give for asking
// (ADR 0034, item 1): a code a request names, and a short description, free
// of any run's content, that a host shows in place of the request.
type RequestReason struct {
	Code        string `json:"code"`
	Description string `json:"description"`
}

// RequestExpiry is a host's deadline policy for the requests an activation
// opens (ADR 0034, item 3). Its zero value sets no deadline. Otherwise a
// request's period is its kind's Expiry, or Default when the kind sets
// none, capped at Max when Max is not zero; a period of zero sets none.
type RequestExpiry struct {
	Default time.Duration
	Max     time.Duration
}

// period is the period a request of a kind asking for asked gets.
func (p RequestExpiry) period(asked time.Duration) time.Duration {
	if p == (RequestExpiry{}) {
		return 0
	}
	d := asked
	if d == 0 {
		d = p.Default
	}
	if p.Max > 0 && d > p.Max {
		d = p.Max
	}
	return d
}

// Request is a run's request for something from a person or an agent (ADR
// 0024 item 11, ADR 0030; docs/contract.md section 4). The agent sets
// Kind, Title, Prompt, Body, ResponseSchema and Handler; the runtime sets
// ID, Run, Instance and BlocksVersion when it opens the request,
// replacing whatever they held, and a read fills OpenedAt from the
// request_opened entry's commit time.
type Request struct {
	// OpenedAt is when the request's entry was committed, by the store's
	// clock; zero in the entry itself.
	OpenedAt time.Time `json:"opened_at,omitzero"`
	// ExpiresAt is the request's deadline, set by the runtime when it
	// opens the request from the activation's clock and the period the
	// host's policy gives it, replacing whatever the agent set; zero for
	// none (ADR 0034, item 4). The host expires it; the runtime enforces
	// nothing.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// ID is "<run>.<step>.<n>", n the request's position among those its
	// step opened: unique in the store and stable across recovery. It is
	// also the handler's run's trigger ID.
	ID       string `json:"id"`
	Run      string `json:"run"`
	Instance string `json:"instance"`
	// Kind is RequestApproval, RequestChoice, RequestInput or
	// RequestReview.
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
	// Handler is the submitted agent type that runs on the response.
	Handler string `json:"handler"`
	// Reason is one of the codes the agent type declares
	// (Type.RequestReasons), or empty; nothing else is accepted, so it
	// never carries content (ADR 0034, item 2).
	Reason string `json:"reason,omitempty"`
	// ResponseSchema is the authority on what may be answered: a JSON
	// Schema in the subset ADR 0011 item 6 lists. No renderer may offer
	// more than it accepts.
	ResponseSchema json.RawMessage `json:"response_schema"`
	// Body is the request's display blocks, version BlocksVersion.
	Body          []blocks.Block `json:"body"`
	BlocksVersion int            `json:"blocks_version"`
}

// RequestOpened is the payload of a request_opened entry (ADR 0030),
// committed with the step that asks, after the transition or result entry
// and any publications that carried it.
type RequestOpened struct {
	Request Request `json:"request"`
	Clock
}

// Response is the trigger payload of a request's handler run (ADR 0030):
// the request as it was opened, the value its schema accepted, who
// answered (the principal the host authenticated, never a client's claim)
// and when. Operator is a name the responder typed, attribution only, for
// a host that authenticates a session rather than people (ADR 0024, item
// 11).
type Response struct {
	At       time.Time       `json:"at"`
	By       string          `json:"by"`
	Operator string          `json:"operator,omitempty"`
	Value    json.RawMessage `json:"value"`
	Request  Request         `json:"request"`
}

// DecodeResponse reads the response a handler's run was submitted with,
// from Env.Trigger.
func DecodeResponse(env *Env) (Response, error) {
	var r Response
	if err := strictjson.Decode(env.Trigger(), &r); err != nil {
		return Response{}, fmt.Errorf("agent: decode response: %w", err)
	}
	return r, nil
}

// maxResponseMistakes is how many bytes of mistakes CheckResponse looks
// for: a response comes from outside, and a schema can find one, as long
// as its list of allowed values, in every row.
const maxResponseMistakes = 16 << 10

// CheckResponse checks a response value against its request's schema, the
// authority on what may be answered. A host checks every response with it
// before it submits the handler's run. The error names a response's first
// mistakes, not all of them when there are very many.
func CheckResponse(req *Request, value json.RawMessage) error {
	s, err := jsonschema.Compile(req.ResponseSchema)
	if err != nil {
		return fmt.Errorf("%w: request %q: schema: %w", ErrInvalidRequest, req.ID, err)
	}
	// The handler reads the value with DecodeResponse, which refuses a
	// repeated key; a value it could not read is no answer.
	if err := checkStrictJSON(value); err != nil {
		return fmt.Errorf("%w: request %q: %w", ErrInvalidResponse, req.ID, err)
	}
	if err := s.ValidateUpTo(value, maxResponseMistakes); err != nil {
		return fmt.Errorf("%w: request %q: %w", ErrInvalidResponse, req.ID, err)
	}
	return nil
}

// checkResponseSchema checks a request's response schema: present,
// within ADR 0011's subset, and readable by DecodeResponse, which refuses
// a repeated key anywhere in the payload that embeds it.
func checkResponseSchema(schema json.RawMessage) error {
	if len(schema) == 0 {
		return fmt.Errorf("%w: no response schema", ErrInvalidRequest)
	}
	if err := checkStrictJSON(schema); err != nil {
		return fmt.Errorf("%w: response schema: %w", ErrInvalidRequest, err)
	}
	if _, err := jsonschema.Compile(schema); err != nil {
		return fmt.Errorf("%w: response schema: %w", ErrInvalidRequest, err)
	}
	return nil
}

// checkStrictJSON refuses raw JSON that strictjson.Decode, and so
// DecodeResponse, would refuse: a key repeated in any object.
func checkStrictJSON(raw json.RawMessage) error {
	var v json.RawMessage
	if err := strictjson.Decode(raw, &v); err != nil {
		return fmt.Errorf("%w", err)
	}
	return nil
}

// status is the request as a status lists it.
func (r *Request) status() RequestStatus {
	return RequestStatus{ID: r.ID, Kind: r.Kind, Title: r.Title, Handler: r.Handler, Reason: r.Reason, ExpiresAt: r.ExpiresAt}
}

// requestRun returns the run a request ID names: everything before its
// last two dot-separated fields, which are decimal numbers as the runtime
// writes them.
func requestRun(id string) (string, bool) {
	i := strings.LastIndexByte(id, '.')
	if i <= 0 {
		return "", false
	}
	j := strings.LastIndexByte(id[:i], '.')
	if j <= 0 || !decimal(id[j+1:i]) || !decimal(id[i+1:]) {
		return "", false
	}
	return id[:j], true
}

// decimal reports whether s is a decimal number with no leading zero.
func decimal(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// prepareRequests checks a step's requests (ADR 0030) and returns them as
// the runtime opens them, IDs and all. pubs are the step's publications,
// which a request's blocks may name.
func (a *activation) prepareRequests(step uint64, reqs []Request, pubs []Publication) ([]Request, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if len(a.requests)+len(reqs) > MaxRequests {
		return nil, fmt.Errorf("opening %d more requests passes the run's limit of %d (ADR 0030)", len(reqs), MaxRequests)
	}
	prefix := fmt.Sprintf("%s.%d.", a.run.ID, step)
	n := 0
	for i := range a.requests {
		if strings.HasPrefix(a.requests[i].ID, prefix) && !strings.Contains(a.requests[i].ID[len(prefix):], ".") {
			n++
		}
	}
	out := make([]Request, len(reqs))
	now := time.Now()
	for i := range reqs {
		r := reqs[i]
		r.ID, r.Run, r.Instance, r.BlocksVersion, r.OpenedAt = prefix+strconv.Itoa(n+i), a.run.ID, a.run.Instance, blocks.Version, time.Time{}
		r.ExpiresAt = time.Time{}
		if d := a.expiry.period(a.m.expiry[r.Kind]); d > 0 {
			r.ExpiresAt = now.Add(d).UTC().Truncate(time.Second)
		}
		r.Body = slices.Clone(r.Body)
		if r.Body == nil {
			r.Body = []blocks.Block{}
		}
		if err := a.checkRequest(&r, pubs); err != nil {
			return nil, fmt.Errorf("request %d: %w", i, err)
		}
		out[i] = r
	}
	return out, nil
}

// checkDeclared checks that the type declares a request's kind with its
// handler (ADR 0030) and its reason, if any (ADR 0034, item 2).
func (m *machine) checkDeclared(r *Request) error {
	if h, ok := m.requests[r.Kind]; !ok || h != r.Handler {
		return fmt.Errorf("%w: kind %q with handler %q is not one the agent type declares", ErrInvalidRequest, r.Kind, r.Handler)
	}
	if r.Reason != "" && !m.reasons[r.Reason] {
		return fmt.Errorf("%w: reason %q is not one the agent type declares (ADR 0034)", ErrInvalidRequest, r.Reason)
	}
	return nil
}

// checkRequest checks one request as ADR 0030 lists.
func (a *activation) checkRequest(r *Request, pubs []Publication) error {
	if err := a.m.checkDeclared(r); err != nil {
		return err
	}
	if err := checkRequestText("title", r.Title, MaxRequestTitle, false); err != nil {
		return err
	}
	if err := checkRequestText("prompt", r.Prompt, MaxRequestPrompt, true); err != nil {
		return err
	}
	if err := checkResponseSchema(r.ResponseSchema); err != nil {
		return err
	}
	r.ResponseSchema = compactJSON(r.ResponseSchema)
	artifacts, perRow, err := blocks.Validate(r.Body)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	for _, d := range artifacts {
		ok := slices.ContainsFunc(a.published, func(s ArtifactStatus) bool { return s.Digest == d }) ||
			slices.ContainsFunc(pubs, func(p Publication) bool { return p.digest == d })
		if !ok {
			return fmt.Errorf("%w: the body names artifact %s, which the run has not published (ADR 0030)", ErrInvalidRequest, d)
		}
	}
	if err = checkPerRow(r.ResponseSchema, perRow); err != nil {
		return err
	}
	if err = storecore.CheckID("request ID", r.ID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("%w: encode: %w", ErrInvalidRequest, err)
	}
	if len(raw) > MaxRequestBytes {
		return fmt.Errorf("%w: %d bytes encoded, over the limit of %d", ErrInvalidRequest, len(raw), MaxRequestBytes)
	}
	return nil
}

// checkRequestText checks a title or prompt: valid UTF-8 of at most max
// bytes with no control characters, except newline and tab in a prompt;
// a title is required.
func checkRequestText(what, s string, limit int, multiline bool) error {
	switch {
	case !multiline && s == "":
		return fmt.Errorf("%w: empty %s", ErrInvalidRequest, what)
	case len(s) > limit:
		return fmt.Errorf("%w: %s of %d bytes, over the limit of %d", ErrInvalidRequest, what, len(s), limit)
	case !utf8.ValidString(s):
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidRequest, what)
	}
	for _, c := range s {
		if unicode.IsControl(c) && !(multiline && (c == '\n' || c == '\t')) {
			return fmt.Errorf("%w: %s holds control character %q", ErrInvalidRequest, what, c)
		}
	}
	return nil
}

// checkPerRow checks that each table answered row by row has its property
// in the response schema: an object schema whose properties are exactly
// the table's row IDs, so a renderer can offer an answer per row and the
// schema still decides what each accepts (ADR 0030). The schema and the
// table's property must both admit an object: a type, if given, that
// includes "object", and no enum or const, which could exclude the answer
// the renderer builds.
func checkPerRow(schema json.RawMessage, perRow []blocks.PerRow) error {
	if len(perRow) == 0 {
		return nil
	}
	var top objectSchema
	if err := json.Unmarshal(schema, &top); err != nil || !top.admitsObject() {
		return fmt.Errorf("%w: a table answered row by row needs a response schema that admits an object", ErrInvalidRequest)
	}
	for _, pr := range perRow {
		raw, ok := top.Properties[pr.Table]
		if !ok {
			return fmt.Errorf("%w: the response schema has no property %q for the table answered row by row", ErrInvalidRequest, pr.Table)
		}
		var prop objectSchema
		if err := json.Unmarshal(raw, &prop); err != nil || prop.Properties == nil || !prop.admitsObject() {
			return fmt.Errorf("%w: the response schema's property %q is not an object schema with a property per row", ErrInvalidRequest, pr.Table)
		}
		if len(prop.Properties) != len(pr.Rows) {
			return fmt.Errorf("%w: the response schema's property %q has %d row properties, the table %d rows", ErrInvalidRequest, pr.Table, len(prop.Properties), len(pr.Rows))
		}
		for _, row := range pr.Rows {
			if _, ok := prop.Properties[row]; !ok {
				return fmt.Errorf("%w: the response schema's property %q has no property for row %q", ErrInvalidRequest, pr.Table, row)
			}
		}
		// The renderer's answer holds the row IDs and nothing else, so a
		// required name outside them could never be met.
		for _, name := range prop.Required {
			if !slices.Contains(pr.Rows, name) {
				return fmt.Errorf("%w: the response schema's property %q requires %q, which is not a row", ErrInvalidRequest, pr.Table, name)
			}
		}
	}
	return nil
}

// objectSchema is what checkPerRow reads of a schema level.
type objectSchema struct {
	Properties map[string]json.RawMessage `json:"properties"`
	Type       json.RawMessage            `json:"type"`
	Required   []string                   `json:"required"`
	Enum       json.RawMessage            `json:"enum"`
	Const      json.RawMessage            `json:"const"`
}

// admitsObject reports whether the level admits an object answer: its
// type, if given, is "object" or a list including it, and it sets no enum
// or const. The schema has already compiled, so type is a string or a
// list of strings.
func (o *objectSchema) admitsObject() bool {
	if o.Enum != nil || o.Const != nil {
		return false
	}
	if o.Type == nil {
		return true
	}
	var one string
	if json.Unmarshal(o.Type, &one) == nil {
		return one == "object"
	}
	var many []string
	return json.Unmarshal(o.Type, &many) == nil && slices.Contains(many, "object")
}

// open adds each request's request_opened entry to b (ADR 0030).
func (b *entries) open(step uint64, reqs []Request) {
	for i := range reqs {
		b.add(step, EntryRequestOpened, &RequestOpened{Request: reqs[i]})
	}
}

// requestsWith returns the run's requests with those the request_opened
// entries in ops add.
func (a *activation) requestsWith(ops []store.Op) []RequestStatus {
	out := slices.Clone(a.requests)
	for i := range ops {
		e := ops[i].AppendEntry
		if e == nil || e.Kind != EntryRequestOpened {
			continue
		}
		var p RequestOpened
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, p.Request.status())
		}
	}
	return out
}

// entryRequest decodes a request_opened entry, its OpenedAt the entry's
// commit time.
func entryRequest(e *store.Entry) (Request, error) {
	var p RequestOpened
	if err := decode(e, &p); err != nil {
		return Request{}, fmt.Errorf("entry %d: %w", e.Seq, err)
	}
	p.Request.OpenedAt = e.At
	return p.Request, nil
}

// FindRequest returns the request with the given ID, from its run's
// execution record. An ID that names no request returns store.ErrNotFound.
func FindRequest(ctx context.Context, r store.Reader, id string) (Request, error) {
	run, ok := requestRun(id)
	if !ok {
		return Request{}, fmt.Errorf("agent: request %q: %w (not a request ID)", id, store.ErrNotFound)
	}
	var found *Request
	err := ScanRequests(ctx, r, run, func(req *Request) error {
		if req.ID == id {
			found = req
		}
		return nil
	})
	switch {
	case err != nil:
		return Request{}, fmt.Errorf("agent: request %q: %w", id, err)
	case found == nil:
		return Request{}, fmt.Errorf("agent: request %q: %w", id, store.ErrNotFound)
	}
	return *found, nil
}

// RunRequests returns every request a run opened, answered or not, in
// record order, from its whole execution record. An unknown run returns
// store.ErrNotFound.
func RunRequests(ctx context.Context, r store.Reader, runID string) ([]Request, error) {
	out := []Request{}
	if err := ScanRequests(ctx, r, runID, func(req *Request) error {
		out = append(out, *req)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// ScanRequests calls fn with every request a run opened, answered or not,
// in record order, and returns the first error, fn's unchanged. With a
// store.RecordScanner it holds one at a time, for a caller that keeps less
// than RunRequests returns: a run may open 100 of nearly 1 MiB. An unknown
// run returns store.ErrNotFound.
func ScanRequests(ctx context.Context, r store.Reader, runID string, fn func(*Request) error) error {
	if _, err := r.Run(ctx, runID); err != nil {
		return fmt.Errorf("agent: requests of run %q: %w", runID, err)
	}
	var ferr error
	err := scanEntries(ctx, r, runID, 0, func(e store.Entry) error {
		if e.Kind != EntryRequestOpened {
			return nil
		}
		req, err := entryRequest(&e)
		if err == nil {
			ferr = fn(&req)
			err = ferr
		}
		return err
	})
	if err != nil && ferr == nil {
		return fmt.Errorf("agent: requests of run %q: %w", runID, err)
	}
	return ferr
}

// scanEntries calls fn with each entry of a run's record past after, one at a time from
// a store that is a store.RecordScanner, so the record is never held whole.
func scanEntries(ctx context.Context, r store.Reader, run string, after uint64, fn func(store.Entry) error) error {
	if s, ok := r.(store.RecordScanner); ok {
		return s.ScanEntries(ctx, run, after, fn) //nolint:wrapcheck // the caller names the run
	}
	es, err := r.Entries(ctx, run, after)
	if err != nil {
		return err //nolint:wrapcheck // the caller names the run
	}
	for i := range es {
		if err := fn(es[i]); err != nil {
			return err
		}
	}
	return nil
}

// RequestOpen reports whether a request is open: no run exists for its
// instance with its ID as the trigger ID (ADR 0030). A request is closed
// once its handler's run exists, whatever that run's status.
func RequestOpen(ctx context.Context, r store.Reader, req *Request) (bool, error) {
	_, ok, err := r.RunByTrigger(ctx, req.Instance, req.ID)
	if err != nil {
		return false, fmt.Errorf("agent: request %q: %w", req.ID, err)
	}
	return !ok, nil
}

// RequestPage is a page of an instance's open requests, as OpenRequests
// returns it.
type RequestPage struct {
	// Next is the last run the page scanned, the next call's
	// RunQuery.After; empty when the page scanned no run.
	Next string `json:"next"`
	// Requests are the open requests of the page's runs, run by run in
	// the page's order, each run's in record order.
	Requests []Request `json:"requests"`
	// More reports that runs follow the page, as Reader.Runs reports it.
	More bool `json:"more"`
}

// OpenRequests returns the open requests of one page of an instance's runs,
// paged exactly as Reader.Runs pages them (ADR 0030). A host that keeps
// its own index of open requests builds and reconciles it with this,
// walking the instance's history at its own pace (Next into the next
// query's After while More), never from telemetry alone, which is
// best-effort (ADR 0016).
func OpenRequests(ctx context.Context, r store.Reader, instance string, q store.RunQuery) (RequestPage, error) {
	runs, more, err := r.Runs(ctx, instance, q)
	if err != nil {
		return RequestPage{}, fmt.Errorf("agent: open requests of instance %q: %w", instance, err)
	}
	page := RequestPage{Requests: []Request{}, More: more}
	for i := range runs {
		page.Next = runs[i].ID
		reqs, err := RunRequests(ctx, r, runs[i].ID)
		if err != nil {
			return RequestPage{}, err
		}
		for j := range reqs {
			open, err := RequestOpen(ctx, r, &reqs[j])
			if err != nil {
				return RequestPage{}, err
			}
			if open {
				page.Requests = append(page.Requests, reqs[j])
			}
		}
	}
	return page, nil
}
