package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"

	"github.com/SnapdragonPartners/maestro-llms/llms"
)

// Model error classes (ADR 0033, item 1): what a record says of an error
// from the model client or its estimator, whose text it never keeps.
const (
	modelErrorProvider = "provider"
	modelErrorCanceled = "canceled"
	modelErrorDeadline = "deadline"
	modelErrorNetwork  = "network"
	modelErrorOther    = "other"
)

// runtimeError is the runtime's own words around an outside error: a
// summary keeps the prefix and summarizes the error (ADR 0033, item 2).
type runtimeError struct {
	err    error
	prefix string
}

func (e *runtimeError) Error() string { return e.prefix + ": " + e.err.Error() }
func (e *runtimeError) Unwrap() error { return e.err }

// runtimeText is an error the runtime made entirely, such as its checks of
// a response: a summary keeps all its text (ADR 0033, item 2).
type runtimeText struct{ err error }

func (e *runtimeText) Error() string { return e.err.Error() }
func (e *runtimeText) Unwrap() error { return e.err }

// knownErrorKind reports whether k is one of maestro-llms' error kinds; any
// other is recorded as unknown, since whoever built the error chose it.
func knownErrorKind(k llms.ErrorKind) bool {
	switch k {
	case llms.ErrorKindConfig, llms.ErrorKindAuth, llms.ErrorKindRateLimited, llms.ErrorKindTimeout,
		llms.ErrorKindUnavailable, llms.ErrorKindBadRequest, llms.ErrorKindContentPolicy,
		llms.ErrorKindContextLength, llms.ErrorKindUnknown:
		return true
	}
	return false
}

// providerError reads a provider error in err's chain: its kind, normalized,
// and its status. ok is false when there is none. A typed-nil one is unknown.
func providerError(err error) (kind string, status int, ok bool) {
	var pe *llms.ProviderError
	if !errors.As(err, &pe) {
		return "", 0, false
	}
	if pe == nil || !knownErrorKind(pe.Kind) {
		kind = string(llms.ErrorKindUnknown)
	} else {
		kind = string(pe.Kind)
	}
	if pe != nil {
		status = pe.StatusCode
	}
	return kind, status, true
}

// providerStatus is a provider error's HTTP status, zero for none. It never
// panics.
func providerStatus(err error) (status int) {
	defer func() {
		if recover() != nil {
			status = 0
		}
	}()
	_, status, _ = providerError(err)
	return status
}

// modelErrorKind is the kind a model_failure entry records: a provider
// error's, normalized, or empty. Reading it never panics.
func modelErrorKind(err error) (kind string) {
	defer func() {
		if recover() != nil {
			kind = ""
		}
	}()
	kind, _, _ = providerError(err)
	return kind
}

// modelErrorClass classifies an error from the model client: provider, then
// a context's end, then the network, else other. A panic while walking the
// chain (a typed-nil error's Unwrap) makes it other.
func modelErrorClass(err error) (class string) {
	defer func() {
		if recover() != nil {
			class = modelErrorOther
		}
	}()
	var ne net.Error
	var ue *url.Error
	switch {
	case err == nil:
		return modelErrorOther
	case func() bool { _, _, ok := providerError(err); return ok }():
		return modelErrorProvider
	case errors.Is(err, context.Canceled):
		return modelErrorCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return modelErrorDeadline
	case errors.As(err, &ne), errors.As(err, &ue):
		return modelErrorNetwork
	}
	return modelErrorOther
}

// modelErrorSummary is what a record keeps of an error from the model
// client or its estimator (ADR 0033, items 1 and 2): a provider error's
// normalized kind and status, else its class; the runtime's own words kept.
// It never panics.
func modelErrorSummary(err error) (s string) {
	defer func() {
		if recover() != nil {
			s = modelErrorOther
		}
	}()
	// The runtime's own wrappers are where it puts them, at the top: found
	// without walking an outside error's chain, which a typed nil's Unwrap
	// could break (ADR 0033, item 2).
	switch e := err.(type) { //nolint:errorlint // the runtime's wrappers are never wrapped
	case *runtimeError:
		if e != nil {
			return e.prefix + ": " + modelErrorSummary(e.err)
		}
	case *runtimeText:
		if e != nil && e.err != nil {
			return e.Error()
		}
	case *llms.ProviderError:
		if e == nil {
			return string(llms.ErrorKindUnknown)
		}
	}
	if kind, status, ok := providerError(err); ok {
		if status != 0 {
			return fmt.Sprintf("%s (status %d)", kind, status)
		}
		return kind
	}
	return modelErrorClass(err)
}

// modelErrorLog is a model error waiting to be logged when its activation
// returns.
type modelErrorLog struct {
	err   error
	state string
}

// queueModelError queues the warning for a model error the activation
// recorded (ADR 0033, item 3). It is written when Activate returns, after
// the activation's last durable decision.
func (a *activation) queueModelError(state string, err error) {
	a.modelErrors = append(a.modelErrors, modelErrorLog{err: err, state: state})
}

// writeModelErrors logs the queued model errors: class always, and detail
// only through the host's WithModelErrorLog.
func (a *activation) writeModelErrors() {
	for _, l := range a.modelErrors {
		args := []any{"run", a.run.ID, "instance", a.run.Instance, "state", l.state, "error_class", modelErrorClass(l.err)}
		if d, ok := a.c.modelErrorDetail(l.err); ok {
			args = append(args, "detail", d)
		}
		a.c.logger.Warn("agent: model call failed", args...)
	}
	a.modelErrors = nil
}

// modelErrorDetail is what the host's log function leaves of an error's
// text. Getting the text and calling the function are guarded together: a
// panic in either gives no detail.
func (c *Controller) modelErrorDetail(err error) (detail string, ok bool) {
	if c.errorLog == nil || err == nil {
		return "", false
	}
	defer func() {
		if recover() != nil {
			detail, ok = "", false
		}
	}()
	return c.errorLog(err.Error()), true
}

// WithModelErrorLog lets a model error's full text into the host's log, as
// the function leaves it (ADR 0033, item 3). Without it the runtime logs a
// model error's class only. It is not the telemetry Redactor: what a host's
// sink may keep is not what its log may. It is called concurrently, from
// every activation, and must be safe for concurrent use.
func WithModelErrorLog(f func(text string) string) Option {
	return func(c *Controller) { c.errorLog = f }
}
