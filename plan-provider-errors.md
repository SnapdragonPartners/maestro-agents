# Plan: model errors in records and logs (#65, ADR 0033)

Review-only file, deleted before the push.

## Code

1. `agent/modelerror.go` (new):
   - `modelErrorSummary(err error) string` and `modelErrorClass(err error) string`
     (`provider`, `canceled`, `deadline`, `network`, `other`), ADR 0033 item 1.
     Provider: `errors.As(err, *llms.ProviderError)`, text
     `fmt.Sprintf("%s/%s: %s (status %d)", Provider, Model, Kind, StatusCode)`
     (status omitted when zero). Context: `errors.Is(err, context.Canceled)`,
     `context.DeadlineExceeded`. Network: `errors.As` for `net.Error` or
     `*url.Error`.
   - `runtimeError{prefix string; err error}` with `Error()` =
     `prefix + ": " + err.Error()` and `Unwrap`, used where the runtime wraps
     an outside error (item 2). `modelErrorSummary` of a `runtimeError` is
     `prefix + ": " + modelErrorSummary(inner)`.
   - `(a *activation) logModelError(state string, err error)`: one Warn line
     with run, instance, state, `error_class`, and `detail` from
     `a.redactText(EntryModelFailure, err.Error())`, which builds an `Event`
     like the entry's projection, sets `Detail`, calls `a.c.redact` under
     `recover`, and returns what is left ("" for none or a panic).
2. `agent/modelstate.go`:
   - `recordFailure`: `Message: modelErrorSummary(err)`; logs the error once.
   - The two wrap sites (`cut off at the wrap-up point`, `response cannot be
     recorded`) use `runtimeError`.
   - The loop endings (`OutcomeCanceled`/`Deadline`, `LLMError`/
     `ContextExceeded`, the fallback) and `noAttempt`'s ending use
     `modelErrorSummary(out.Err)` in the detail. An error reaching an ending
     without a recorded attempt (`noAttempt`: validation, an open circuit, the
     limiter) is logged there; one already logged by `recordFailure` is not
     logged twice (the run remembers the last error it logged).
   - The `response cannot be recorded` ending uses the summary too.
3. Telemetry: unchanged code; the event projects the entry, so it carries
   the summary.

## Docs

- ADR 0033 (this PR); ADR 0016's and ADR 0008's status lines name it; the
  ADR index; `docs/contract.md` where it describes `model_failure` and the
  outcome's detail; CLAUDE.md's load-bearing list and current state.

## Tests

- A provider error quoting a credential (in its Message and in a wrapped
  `*url.Error` whose URL has `?key=`), on an attempt that is retried and on
  one that ends the run: the credential appears in no entry, run record,
  status, checkpoint or telemetry event; the entry has kind and status.
- Each class's summary (provider with and without status, canceled,
  deadline, network, other, a runtime wrapper around each).
- The log line: with a redactor that keeps Detail, the full text is logged
  once per failure; with none, or one that panics, no text; never twice for
  one error.
- Existing modelstate and telemetry tests updated where they asserted the
  old message.

## Verification

`make lint`, `make test` (Postgres DSN set and required), `make
test-integration`, `make vuln`.
