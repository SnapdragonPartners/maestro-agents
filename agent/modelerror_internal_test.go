package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/SnapdragonPartners/maestro-llms/llms"
)

// nilUnwrap is an error whose Unwrap dereferences a nil receiver.
type nilUnwrap struct{ inner error }

func (e *nilUnwrap) Error() string { return "nil unwrap" }
func (e *nilUnwrap) Unwrap() error { return e.inner }

func TestModelErrorSummary(t *testing.T) {
	var typedNil *llms.ProviderError
	var nilWrapper *nilUnwrap
	pe := &llms.ProviderError{Provider: "p", Model: "m", Kind: llms.ErrorKindRateLimited, StatusCode: 429, Message: "slow down"}
	for name, tc := range map[string]struct {
		err        error
		summary    string
		class      string
		kind       string
		wantStatus int
	}{
		"provider":          {pe, "rate_limited (status 429)", modelErrorProvider, "rate_limited", 429},
		"provider wrapped":  {fmt.Errorf("x: %w", pe), "rate_limited (status 429)", modelErrorProvider, "rate_limited", 429},
		"no status":         {&llms.ProviderError{Kind: llms.ErrorKindAuth}, "auth", modelErrorProvider, "auth", 0},
		"outside kind":      {&llms.ProviderError{Kind: "custom", StatusCode: 500}, "unknown (status 500)", modelErrorProvider, "unknown", 500},
		"typed nil":         {typedNil, "unknown", modelErrorProvider, "unknown", 0},
		"canceled":          {fmt.Errorf("x: %w", context.Canceled), modelErrorCanceled, modelErrorCanceled, "", 0},
		"deadline":          {context.DeadlineExceeded, modelErrorDeadline, modelErrorDeadline, "", 0},
		"network":           {&url.Error{Op: "Get", URL: "https://x?key=k", Err: errors.New("refused")}, modelErrorNetwork, modelErrorNetwork, "", 0},
		"provider over ctx": {&llms.ProviderError{Kind: llms.ErrorKindTimeout, Cause: context.DeadlineExceeded}, "timeout", modelErrorProvider, "timeout", 0},
		"other":             {errors.New("whatever"), modelErrorOther, modelErrorOther, "", 0},
		"nil":               {nil, modelErrorOther, modelErrorOther, "", 0},
		"panicking unwrap":  {fmt.Errorf("x: %w", nilWrapper), modelErrorOther, modelErrorOther, "", 0},
		"runtime prefix":    {&runtimeError{err: pe, prefix: "cut off"}, "cut off: rate_limited (status 429)", modelErrorProvider, "rate_limited", 429},
		"runtime text":      {&runtimeError{err: &runtimeText{err: errors.New("tool call 0 is bad")}, prefix: "response cannot be recorded"}, "response cannot be recorded: tool call 0 is bad", modelErrorOther, "", 0},
	} {
		if got := modelErrorSummary(tc.err); got != tc.summary {
			t.Errorf("%s: summary %q, want %q", name, got, tc.summary)
		}
		if got := modelErrorClass(tc.err); got != tc.class {
			t.Errorf("%s: class %q, want %q", name, got, tc.class)
		}
		if got := modelErrorKind(tc.err); got != tc.kind {
			t.Errorf("%s: kind %q, want %q", name, got, tc.kind)
		}
		if got := providerStatus(tc.err); got != tc.wantStatus {
			t.Errorf("%s: status %d, want %d", name, got, tc.wantStatus)
		}
	}
}

func TestModelErrorDetail(t *testing.T) {
	var typedNil *llms.ProviderError
	c := &Controller{}
	if _, ok := c.modelErrorDetail(errors.New("x")); ok {
		t.Fatal("detail without a log function")
	}
	c.errorLog = func(s string) string { return "<" + s + ">" }
	if d, ok := c.modelErrorDetail(errors.New("x")); !ok || d != "<x>" {
		t.Fatalf("detail = %q, %v", d, ok)
	}
	// Error() on a typed-nil provider error panics: no detail, no panic.
	if _, ok := c.modelErrorDetail(typedNil); ok {
		t.Fatal("detail for a typed-nil error")
	}
}
