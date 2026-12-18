package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

// activateExpiry activates r1 with a request deadline policy.
func activateExpiry(ctx context.Context, c *agent.Controller, f store.Fence, p agent.RequestExpiry) (agent.Outcome, error) {
	return c.Activate(ctx, agent.ActivationInput{
		Fence: f, Scope: store.Scope{Kind: store.ScopeRun, ID: "r1"}, Namespace: ns, RequestExpiry: p,
	})
}

// reasonAsker is askerType declaring two reasons and review requests
// asking for expiry, its requests built by build.
func reasonAsker(expiry time.Duration, build func(*agent.Env, int) ([]agent.Request, []agent.Publication, error)) *agent.Type[askData] {
	at := askerType(build)
	at.Requests[0].Expiry = expiry
	at.RequestReasons = []agent.RequestReason{
		{Code: "unmatched_account", Description: "A counterparty did not match any account"},
		{Code: "low_confidence", Description: "The extraction was not confident"},
	}
	return at
}

func withReason(reason string, f func(r *agent.Request)) func(*agent.Env, int) ([]agent.Request, []agent.Publication, error) {
	return func(_ *agent.Env, _ int) ([]agent.Request, []agent.Publication, error) {
		r := review(0)
		r.Reason = reason
		if f != nil {
			f(&r)
		}
		return []agent.Request{r}, nil, nil
	}
}

// A type's reasons and its kinds' expiry are checked at registration (ADR
// 0034, items 1 and 3), and the reserved prefix is refused in a type's
// name and trigger kinds (item 9).
func TestRequestReasonsAndExpiryRegistration(t *testing.T) {
	cases := map[string]func(at *agent.Type[askData]){
		"empty code":        func(at *agent.Type[askData]) { at.RequestReasons[0].Code = "" },
		"upper-case code":   func(at *agent.Type[askData]) { at.RequestReasons[0].Code = "Unmatched" },
		"code with a space": func(at *agent.Type[askData]) { at.RequestReasons[0].Code = "no match" },
		"long code":         func(at *agent.Type[askData]) { at.RequestReasons[0].Code = strings.Repeat("a", agent.MaxReasonCode+1) },
		"repeated code":     func(at *agent.Type[askData]) { at.RequestReasons[1].Code = at.RequestReasons[0].Code },
		"empty description": func(at *agent.Type[askData]) { at.RequestReasons[0].Description = "" },
		"long description": func(at *agent.Type[askData]) {
			at.RequestReasons[0].Description = strings.Repeat("d", agent.MaxReasonDescription+1)
		},
		"control description": func(at *agent.Type[askData]) { at.RequestReasons[0].Description = "a\nb" },
		"invalid UTF-8":       func(at *agent.Type[askData]) { at.RequestReasons[0].Description = "\xff" },
		"negative expiry":     func(at *agent.Type[askData]) { at.Requests[0].Expiry = -time.Second },
		"fractional expiry":   func(at *agent.Type[askData]) { at.Requests[0].Expiry = 1500 * time.Millisecond },
		"expiry over a year":  func(at *agent.Type[askData]) { at.Requests[0].Expiry = agent.MaxRequestExpiry + time.Second },
		"reserved name":       func(at *agent.Type[askData]) { at.Name = agent.ReservedPrefix + "request-closed" },
		"reserved trigger":    func(at *agent.Type[askData]) { at.Triggers = append(at.Triggers, agent.ReservedPrefix+"x") },
	}
	for name, f := range cases {
		at := reasonAsker(time.Hour, nil)
		f(at)
		if err := agent.NewRegistry().Register(at); !errors.Is(err, agent.ErrInvalidType) {
			t.Errorf("%s: Register = %v, want ErrInvalidType", name, err)
		}
	}
	if err := agent.NewRegistry().Register(reasonAsker(agent.MaxRequestExpiry, nil)); err != nil {
		t.Fatalf("a year's expiry: %v", err)
	}
}

// The manifest lists the reasons and each kind's expiry in seconds, and a
// type with neither keeps its manifest's encoding (ADR 0034, items 1 and
// 3).
func TestRequestReasonsAndExpiryInManifest(t *testing.T) {
	m := registryManifest(t, reasonAsker(90*time.Minute, nil))
	if len(m.RequestReasons) != 2 || m.RequestReasons[0].Code != "unmatched_account" || m.Requests[0].Expiry != 90*time.Minute {
		t.Fatalf("manifest = %+v", m)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"requests":[{"kind":"review","handler":"reviewer","expiry_seconds":5400},{"kind":"approval","handler":"reviewer"}]`,
		`"request_reasons":[{"code":"unmatched_account","description":"A counterparty did not match any account"},`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("manifest JSON lacks %s:\n%s", want, raw)
		}
	}
	var back agent.Manifest
	if err := json.Unmarshal(raw, &back); err != nil || back.Requests[0].Expiry != 90*time.Minute {
		t.Fatalf("manifest round trip = %+v, %v", back.Requests, err)
	}
	var k agent.RequestKind
	if err := json.Unmarshal([]byte(`{"kind":"review","handler":"h","expiry_seconds":-1}`), &k); err == nil {
		t.Fatal("a negative expiry_seconds decoded")
	}
	plain, _ := json.Marshal(registryManifest(t, askerType(nil)))
	if strings.Contains(string(plain), "expiry_seconds") || strings.Contains(string(plain), "request_reasons") {
		t.Fatalf("manifest without reasons or expiry = %s", plain)
	}
}

// A request may name a declared reason, which the record and the status
// keep; any other code fails the run from a code state (ADR 0034, item 2).
func TestRequestReason(t *testing.T) {
	s := memstore.New()
	createRun(t, s, "r1", askTrigger(1))
	c := agent.NewController(s, registry(t, reasonAsker(0, withReason("low_confidence", nil))))
	if out, err := activate(context.Background(), c, claim(t, s), "r1", 0); err != nil || out.Status != store.StatusSucceeded {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	st := status(t, s, "r1")
	if len(st.Requests) != 1 || st.Requests[0].Reason != "low_confidence" || !st.Requests[0].ExpiresAt.IsZero() {
		t.Fatalf("requests = %+v", st.Requests)
	}
	req, err := agent.FindRequest(context.Background(), s, st.Requests[0].ID)
	if err != nil || req.Reason != "low_confidence" {
		t.Fatalf("FindRequest = %+v, %v", req, err)
	}

	for name, reason := range map[string]string{"undeclared": "other", "content": "Account 1234 is missing"} {
		s := memstore.New()
		createRun(t, s, "r1", askTrigger(1))
		c := agent.NewController(s, registry(t, reasonAsker(0, withReason(reason, nil))))
		out, err := activate(context.Background(), c, claim(t, s), "r1", 0)
		if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonStateError || !strings.Contains(out.Detail, "reason") {
			t.Fatalf("%s: outcome = %+v, %v; want state_error naming the reason", name, out, err)
		}
	}
}

// An atomic local transaction's request with an undeclared reason fails
// the run with tool_error (ADR 0034, item 2).
func TestRequestReasonRefusedFromTool(t *testing.T) {
	s := memstore.New()
	createLedgerRun(t, s)
	execs := &execLog{}
	tools := requestTools(execs)
	inner := tools[1].Execute
	tools[1].Execute = func(ctx context.Context, c *agent.Call[ledgerData]) (agent.Result[ledgerData], error) {
		res, err := inner(ctx, c)
		for i := range res.Requests {
			res.Requests[i].Reason = "undeclared"
		}
		return res, err
	}
	out, err := activateWith(context.Background(), agent.NewController(s, registry(t, requestLedger(execs, tools))), claim(t, s), scripted(ledgerScript), 0)
	if err != nil || out.Status != store.StatusFailed || out.Reason.Code != agent.ReasonToolError || !strings.Contains(out.Detail, `reason "undeclared"`) {
		t.Fatalf("outcome = %+v, %v; want tool_error naming the reason", out, err)
	}
}

// A request's deadline is the activation's clock plus the period the host's
// policy gives its kind, written into the entry and the status; the agent's
// own ExpiresAt is replaced (ADR 0034, items 3, 4 and 6).
func TestRequestDeadline(t *testing.T) {
	cases := map[string]struct {
		kind   time.Duration
		policy agent.RequestExpiry
		want   time.Duration
	}{
		"no policy, kind asks":     {kind: time.Hour, want: 0},
		"policy default":           {policy: agent.RequestExpiry{Default: 24 * time.Hour}, want: 24 * time.Hour},
		"kind's period":            {kind: 2 * time.Hour, policy: agent.RequestExpiry{Default: 24 * time.Hour}, want: 2 * time.Hour},
		"capped":                   {kind: 72 * time.Hour, policy: agent.RequestExpiry{Default: time.Hour, Max: 48 * time.Hour}, want: 48 * time.Hour},
		"default capped":           {policy: agent.RequestExpiry{Default: 72 * time.Hour, Max: 48 * time.Hour}, want: 48 * time.Hour},
		"max only, kind asks":      {kind: 3 * time.Hour, policy: agent.RequestExpiry{Max: 48 * time.Hour}, want: 3 * time.Hour},
		"max only, kind asks none": {policy: agent.RequestExpiry{Max: 48 * time.Hour}, want: 0},
		"subsecond default":        {policy: agent.RequestExpiry{Default: 300 * time.Millisecond}, want: 300 * time.Millisecond},
	}
	planted := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := memstore.New()
			createRun(t, s, "r1", askTrigger(1))
			c := agent.NewController(s, registry(t, reasonAsker(tc.kind, withReason("", func(r *agent.Request) { r.ExpiresAt = planted }))))
			before := time.Now()
			out, err := activateExpiry(context.Background(), c, claim(t, s), tc.policy)
			after := time.Now()
			if err != nil || out.Status != store.StatusSucceeded {
				t.Fatalf("outcome = %+v, %v", out, err)
			}
			st := status(t, s, "r1")
			if len(st.Requests) != 1 {
				t.Fatalf("requests = %+v", st.Requests)
			}
			req, err := agent.FindRequest(context.Background(), s, st.Requests[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			got := st.Requests[0].ExpiresAt
			if !got.Equal(req.ExpiresAt) {
				t.Fatalf("status deadline %v, entry deadline %v", got, req.ExpiresAt)
			}
			if tc.want == 0 {
				if !got.IsZero() {
					t.Fatalf("deadline = %v; want none", got)
				}
				return
			}
			if got.Before(before.Add(tc.want)) || got.After(after.Add(tc.want)) || got.Location() != time.UTC {
				t.Fatalf("deadline = %v; want %v after a time between %v and %v, in UTC", got, tc.want, before, after)
			}
		})
	}
}

// A run's status lists a request's deadline and reason from its checkpoint
// while the run is in progress, and the instance's status too.
func TestRequestDeadlineInProgress(t *testing.T) {
	s := memstore.New()
	createRun(t, s, "r1", askTrigger(1, 1))
	c := agent.NewController(s, registry(t, reasonAsker(time.Hour, withReason("unmatched_account", nil))))
	out, err := c.Activate(context.Background(), agent.ActivationInput{
		Fence: claim(t, s), Scope: store.Scope{Kind: store.ScopeRun, ID: "r1"}, Namespace: ns, MaxSteps: 1,
		RequestExpiry: agent.RequestExpiry{Default: 24 * time.Hour},
	})
	if err != nil || out.Status != store.StatusRunnable {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	for name, rs := range map[string][]agent.RequestStatus{"run": status(t, s, "r1").Requests, "instance": instanceStatus(t, s).Requests} {
		if len(rs) != 1 || rs[0].Reason != "unmatched_account" || rs[0].ExpiresAt.IsZero() {
			t.Fatalf("%s status requests = %+v", name, rs)
		}
	}
	raw, _ := json.Marshal(status(t, s, "r1").Requests[0])
	if !strings.Contains(string(raw), `"expires_at":`) || !strings.Contains(string(raw), `"reason":"unmatched_account"`) {
		t.Fatalf("status JSON = %s", raw)
	}
}

// A request summary written before ADR 0034 has no reason or deadline,
// and its JSON omits both.
func TestRequestStatusWithoutDeadline(t *testing.T) {
	var rs agent.RequestStatus
	if err := json.Unmarshal([]byte(`{"id":"r1.1.0","kind":"review","title":"q","handler":"h"}`), &rs); err != nil {
		t.Fatal(err)
	}
	if rs.Reason != "" || !rs.ExpiresAt.IsZero() {
		t.Fatalf("old summary = %+v", rs)
	}
	raw, _ := json.Marshal(rs)
	if strings.Contains(string(raw), "expires_at") || strings.Contains(string(raw), "reason") {
		t.Fatalf("encoded = %s", raw)
	}
}

// A negative policy refuses the activation before it writes anything.
func TestRequestExpiryNegative(t *testing.T) {
	for _, p := range []agent.RequestExpiry{{Default: -time.Second}, {Max: -time.Second}} {
		s := memstore.New()
		createRun(t, s, "r1", askTrigger(1))
		c := agent.NewController(s, registry(t, askerType(nil)))
		if _, err := activateExpiry(context.Background(), c, claim(t, s), p); !errors.Is(err, agent.ErrNotActivatable) {
			t.Fatalf("policy %+v: err = %v; want ErrNotActivatable", p, err)
		}
		if es := entries(t, s, "r1"); len(es) != 0 {
			t.Fatalf("policy %+v: wrote %d entries", p, len(es))
		}
	}
}

// A cancel request with the cause expired cancels the run with the reason
// expired, never operator (ADR 0034, item 7), whether found at the start
// or given as the context's cause.
func TestExpiredCause(t *testing.T) {
	if !errors.Is(agent.CancelCause(store.CancelExpired), agent.ErrExpired) {
		t.Fatal("CancelCause(expired) is not ErrExpired")
	}
	s := memstore.New()
	createRun(t, s, "r1", askTrigger(1))
	if _, _, err := s.RequestCancel(context.Background(), "r1", store.CancelExpired); err != nil {
		t.Fatal(err)
	}
	c := agent.NewController(s, registry(t, askerType(nil)))
	out, err := activate(context.Background(), c, claim(t, s), "r1", 0)
	if err != nil || out.Status != store.StatusCancelled || out.Reason.Code != agent.ReasonExpired {
		t.Fatalf("outcome = %+v, %v; want cancelled, expired", out, err)
	}

	s = memstore.New()
	createRun(t, s, "r1", askTrigger(1))
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(agent.ErrExpired)
	out, err = activate(ctx, agent.NewController(s, registry(t, askerType(nil))), claim(t, s), "r1", 0)
	if err != nil || out.Status != store.StatusCancelled || out.Reason.Code != agent.ReasonExpired {
		t.Fatalf("cause outcome = %+v, %v; want cancelled, expired", out, err)
	}
	if st := status(t, s, "r1"); st.Reason.Code != agent.ReasonExpired || st.Phase != agent.PhaseCancelled {
		t.Fatalf("status = %+v", st)
	}
}
