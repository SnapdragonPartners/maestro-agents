package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
	"github.com/SnapdragonPartners/maestro-llms/llms/ratelimit"
	"github.com/SnapdragonPartners/maestro-llms/llms/testllm"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// secret stands for an API key a provider or a URL repeats.
const secret = "sk-SECRET-7f3a"

// leakyProviderError is a provider error whose every string an adapter
// filled from upstream text, the key in each.
func leakyProviderError(kind llms.ErrorKind) *llms.ProviderError {
	return &llms.ProviderError{
		Provider: llms.ProviderID("evil " + secret), Model: "m " + secret, Kind: kind,
		StatusCode: 401, Message: "bad key " + secret,
	}
}

// eventSink keeps every event, Detail included: its redactor keeps all.
type eventSink struct {
	events []agent.Event
	mu     sync.Mutex
}

func (s *eventSink) Emit(_ context.Context, evs []agent.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, evs...)
	return nil
}

// errorWorld is a controller over a memory store with a ledger run, its
// telemetry kept whole and its log in logs.
type errorWorld struct {
	s    store.Store
	c    *agent.Controller
	sink *eventSink
	logs *bytes.Buffer
}

func newErrorWorld(t *testing.T, opts ...agent.Option) *errorWorld {
	t.Helper()
	s := newBackend(t, "memstore").open()
	createLedgerRun(t, s)
	w := &errorWorld{s: s, sink: &eventSink{}, logs: &bytes.Buffer{}}
	opts = append([]agent.Option{
		agent.WithTelemetry(w.sink), agent.WithRedactor(func(*agent.Event) {}),
		agent.WithLogger(slog.New(slog.NewTextHandler(w.logs, nil))),
	}, opts...)
	w.c = agent.NewController(s, registry(t, ledgerType(&execLog{})), opts...)
	return w
}

// noLeak fails if the key is anywhere durable or emitted: the entries, the
// run record, the checkpoint, the run's status or the telemetry.
func (w *errorWorld) noLeak(t *testing.T, out agent.Outcome) {
	t.Helper()
	ctx := context.Background()
	check := func(what string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte("evil")) {
			t.Errorf("%s holds outside text: %s", what, b)
		}
	}
	check("the outcome", out)
	for _, e := range entries(t, w.s, "r1") {
		check("entry "+e.Kind, e)
	}
	run, err := w.s.Run(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	check("the run record", run)
	if cp, ok, cerr := w.s.LatestCheckpoint(ctx, run.Instance); cerr != nil {
		t.Fatal(cerr)
	} else if ok {
		check("the checkpoint", cp)
	}
	st, err := agent.Status(ctx, w.s, "r1")
	if err != nil {
		t.Fatal(err)
	}
	check("the status", st)
	w.sink.mu.Lock()
	defer w.sink.mu.Unlock()
	check("the telemetry", w.sink.events)
}

// modelErrorLine is the one "agent: model call failed" line in the log,
// failing unless there is exactly one and it names the run, the instance,
// the state and the class.
func (w *errorWorld) modelErrorLine(t *testing.T, class string) string {
	t.Helper()
	logs := w.logs.String()
	var lines []string
	for l := range strings.Lines(logs) {
		if strings.Contains(l, `msg="agent: model call failed"`) {
			lines = append(lines, l)
		}
	}
	want := " run=r1 instance=" + inst + " state=work error_class=" + class
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Fatalf("want one line with %q, logs:\n%s", want, logs)
	}
	return lines[0]
}

// failureEntries are the run's model_failure entries.
func failureEntries(t *testing.T, s store.Store) []agent.ModelFailureEntry {
	t.Helper()
	var out []agent.ModelFailureEntry
	for _, e := range entries(t, s, "r1") {
		if e.Kind == agent.EntryModelFailure {
			out = append(out, payload[agent.ModelFailureEntry](t, e))
		}
	}
	return out
}

func keepAll(text string) string { return text }

// A provider error that ends the run is recorded as its kind and status: no
// text of its own, not even its provider or model, which an adapter can
// fill from upstream. Its text reaches the log only through the host's log
// function, once.
func TestProviderErrorTextNotRecorded(t *testing.T) {
	for name, kind := range map[string]llms.ErrorKind{"known kind": llms.ErrorKindAuth, "outside kind": llms.ErrorKind("weird " + secret)} {
		t.Run(name, func(t *testing.T) {
			w := newErrorWorld(t, agent.WithModelErrorLog(keepAll))
			out, err := activateWith(context.Background(), w.c, claim(t, w.s), &testllm.FakeChatClient{Err: leakyProviderError(kind)}, 0)
			if err != nil {
				t.Fatal(err)
			}
			want := "auth"
			if kind != llms.ErrorKindAuth {
				want = "unknown"
			}
			if out.Reason.Code != agent.ReasonModelError || out.Detail != `state "work": `+want+" (status 401)" {
				t.Fatalf("outcome = %+v", out)
			}
			fs := failureEntries(t, w.s)
			if len(fs) != 1 || fs[0].Kind != want || fs[0].Status != 401 || fs[0].Message != want+" (status 401)" {
				t.Fatalf("failures = %+v", fs)
			}
			w.noLeak(t, out)
			if line := w.modelErrorLine(t, "provider"); !strings.Contains(line, "bad key "+secret) {
				t.Fatalf("line: %s", line)
			}
		})
	}
}

// A network error quoting a URL that carries the key is recorded as its
// class.
func TestNetworkErrorTextNotRecorded(t *testing.T) {
	w := newErrorWorld(t)
	netErr := &url.Error{Op: "Post", URL: "https://api.example/v1?key=" + secret, Err: errors.New("connection refused")}
	out, err := activateWith(context.Background(), w.c, claim(t, w.s), &testllm.FakeChatClient{Err: netErr}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.Detail != `state "work": network` {
		t.Fatalf("outcome = %+v", out)
	}
	w.noLeak(t, out)
	// No log function: the class alone.
	if line := w.modelErrorLine(t, "network"); strings.Contains(w.logs.String(), secret) || strings.Contains(line, "detail=") {
		t.Fatalf("logs:\n%s", w.logs.String())
	}
}

// An attempt that fails and is retried successfully records no failure,
// and none of its text.
func TestRetriedProviderErrorNotRecorded(t *testing.T) {
	w := newErrorWorld(t, agent.WithModelErrorLog(keepAll))
	inner := scripted(ledgerScript)
	first := true
	base := &testllm.FakeChatClient{Func: func(ctx context.Context, req llms.ChatRequest) (llms.ChatResponse, error) {
		if first {
			first = false
			return llms.ChatResponse{}, leakyProviderError(llms.ErrorKindUnavailable)
		}
		return inner.Complete(ctx, req)
	}}
	mc := newModelClient(t, base, agent.ModelClientConfig{Retry: &middleware.RetryConfig{MaxAttempts: 2, InitialDelay: time.Millisecond}})
	out, err := activateClient(context.Background(), w.c, claim(t, w.s), mc, 0, agent.Budgets{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.StatusSucceeded || len(failureEntries(t, w.s)) != 0 {
		t.Fatalf("outcome = %+v, failures %+v", out, failureEntries(t, w.s))
	}
	w.noLeak(t, out)
}

// leakyLimiter refuses every request with the key in its reason, before any
// attempt.
type leakyLimiter struct{}

func (*leakyLimiter) Reserve(context.Context, ratelimit.ReservationRequest) (ratelimit.Reservation, error) {
	return nil, &llms.LimitError{Reason: "over quota for " + secret, Permanent: true}
}

// An error before any attempt (the noAttempt path) ends the run with its
// summary and is logged once.
func TestErrorBeforeAnAttemptNotRecorded(t *testing.T) {
	w := newErrorWorld(t, agent.WithModelErrorLog(keepAll))
	mc := newModelClient(t, scripted(ledgerScript), agent.ModelClientConfig{Limiter: &leakyLimiter{}})
	out, err := activateClient(context.Background(), w.c, claim(t, w.s), mc, 0, agent.Budgets{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Reason.Code != agent.ReasonModelError || out.Detail != `state "work": other` || len(attempts(t, entries(t, w.s, "r1"))) != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	st, err := agent.Status(context.Background(), w.s, "r1")
	if err != nil || st.Reason.Code != agent.ReasonModelError {
		t.Fatalf("status = %+v, %v", st, err)
	}
	w.noLeak(t, out)
	if line := w.modelErrorLine(t, "other"); !strings.Contains(line, secret) {
		t.Fatalf("line: %s", line)
	}
}

// failingBounder is an estimator whose bound fails with err.
type failingBounder struct {
	middleware.DefaultEstimator
	err error
}

func (b failingBounder) BoundChat(llms.ModelRef, llms.ChatRequest) (ratelimit.UsageUnits, bool, error) {
	return ratelimit.UsageUnits{}, false, b.err
}

// A hard token budget's estimator error is recorded as its summary, a
// typed-nil provider error included, and logged once Activate's outcome is
// decided.
func TestEstimatorErrorNotRecorded(t *testing.T) {
	var typedNil *llms.ProviderError
	for name, tc := range map[string]struct {
		err    error
		detail string
		class  string
		logged string
	}{
		"text":      {errors.New("estimator saw " + secret), "bound the request: other", "other", secret},
		"typed nil": {typedNil, "bound the request: unknown", "provider", ""},
		// fmt writes the typed nil as <nil> when it wraps it: a detail, no text.
		"wrapped typed nil": {fmt.Errorf("estimate: %w", typedNil), "bound the request: unknown", "provider", "estimate: <nil>"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newErrorWorld(t, agent.WithModelErrorLog(keepAll))
			base := scripted(ledgerScript)
			base.ModelRef = llms.ModelRef{Provider: llms.ProviderAnthropic, Name: "scripted"}
			mc := newModelClient(t, base, agent.ModelClientConfig{Estimator: failingBounder{err: tc.err}})
			out, err := activateClient(context.Background(), w.c, claim(t, w.s), mc, 0, agent.Budgets{Tokens: agent.TokenBudget{Limit: 1_000_000}})
			if err != nil {
				t.Fatal(err)
			}
			if out.Reason.Code != agent.ReasonModelError || out.Detail != tc.detail {
				t.Fatalf("outcome = %+v", out)
			}
			w.noLeak(t, out)
			line := w.modelErrorLine(t, tc.class)
			if tc.logged != "" && !strings.Contains(line, tc.logged) || tc.logged == "" && strings.Contains(line, "detail=") {
				t.Fatalf("line: %s", line)
			}
		})
	}
}

// A log function slower than the run's time does not change what is
// recorded: it runs once the activation has decided.
func TestSlowModelErrorLog(t *testing.T) {
	slow := func(text string) string { time.Sleep(300 * time.Millisecond); return text }
	w := newErrorWorld(t, agent.WithModelErrorLog(slow))
	mc := modelClient(&testllm.FakeChatClient{Err: leakyProviderError(llms.ErrorKindAuth)})
	out, err := activateClient(context.Background(), w.c, claim(t, w.s), mc, 0, agent.Budgets{ActiveTime: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if out.Reason.Code != agent.ReasonModelError {
		t.Fatalf("outcome = %+v; want model_error, whatever the log function's time", out)
	}
}

// A panicking log function logs the line without detail.
func TestPanickingModelErrorLog(t *testing.T) {
	w := newErrorWorld(t, agent.WithModelErrorLog(func(string) string { panic("no") }))
	out, err := activateWith(context.Background(), w.c, claim(t, w.s), &testllm.FakeChatClient{Err: leakyProviderError(llms.ErrorKindAuth)}, 0)
	if err != nil || out.Reason.Code != agent.ReasonModelError {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	if line := w.modelErrorLine(t, "provider"); strings.Contains(line, "detail=") {
		t.Fatalf("line: %s", line)
	}
}

// outcomeRefusing is a store that refuses every commit holding an outcome.
type outcomeRefusing struct{ store.Store }

func (s outcomeRefusing) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	for _, op := range ops {
		if op.Kind == store.OpAppendEntry && op.AppendEntry != nil && op.AppendEntry.Kind == agent.EntryOutcome {
			return errors.New("the disk is full")
		}
	}
	return s.Store.Commit(ctx, f, ops) //nolint:wrapcheck // a test double
}

// A model error whose outcome the store refused was never recorded: the log
// function never sees its text, before an attempt or from the estimator.
func TestModelErrorNotLoggedWhenItsOutcomeIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg agent.ModelClientConfig
		b   agent.Budgets
	}{
		"before an attempt": {agent.ModelClientConfig{Limiter: &leakyLimiter{}}, agent.Budgets{}},
		"estimator":         {agent.ModelClientConfig{Estimator: failingBounder{err: errors.New("saw " + secret)}}, agent.Budgets{Tokens: agent.TokenBudget{Limit: 1_000_000}}},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			logFn := func(text string) string { seen = append(seen, text); return text }
			base := newBackend(t, "memstore").open()
			createLedgerRun(t, base)
			var logs bytes.Buffer
			c := agent.NewController(outcomeRefusing{base}, registry(t, ledgerType(&execLog{})),
				agent.WithModelErrorLog(logFn), agent.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
			client := scripted(ledgerScript)
			client.ModelRef = llms.ModelRef{Provider: llms.ProviderAnthropic, Name: "scripted"}
			mc := newModelClient(t, client, tc.cfg)
			if _, err := activateClient(context.Background(), c, claim(t, base), mc, 0, tc.b); !errors.Is(err, agent.ErrStoreFailure) {
				t.Fatalf("Activate = %v, want ErrStoreFailure", err)
			}
			if len(seen) != 0 || strings.Contains(logs.String(), "agent: model call failed") {
				t.Fatalf("logged %q:\n%s", seen, logs.String())
			}
		})
	}
}
