# Plan: model errors in records and logs (#65, ADR 0033)

Review-only file, deleted before the push.

## Code

1. `agent/modelerror.go` (new):
   - `modelErrorKind(err) string`: for a `*llms.ProviderError` in the chain,
     its `Kind` if it is one of `maestro-llms`' `ErrorKind` constants, else
     `unknown`; empty for no provider error.
   - `modelErrorClass(err) string`: `provider`, `canceled`, `deadline`,
     `network` (`net.Error` or `*url.Error`), `other`, in that order. A
     typed-nil `*llms.ProviderError` is `unknown`; the classification runs
     under `recover`, a panic (a nil receiver's `Unwrap`) giving `other`.
   - `modelErrorSummary(err) string`: a provider error is its normalized
     kind plus ` (status N)` when N is not zero, with no route (neither the
     error's strings nor `ModelClient.Model()`, which an outer layer
     answers); otherwise the class.
   - `runtimeError{prefix string; err error}` (`Error`, `Unwrap`): the runtime
     wrapping an outside error; summarized as `prefix + ": " + summary(err)`.
   - `runtimeText{err error}`: an error the runtime made entirely (its
     response checks); summarized as its whole text.
   - `(c *Controller) logModelError(...)`: one Warn, `agent: model call
     failed`, with run, instance, state, `error_class`, and `detail` only if
     `WithModelErrorLog(func(string) string)` was given. Both getting the
     error's text (`err.Error()`, which a typed-nil error's method can
     panic in) and calling the function run under one `recover`; a panic in
     either logs the line without detail. It only queues the line on the
     activation; `Activate` writes the queue as it returns, after the
     activation's last durable decision, on every return path.
2. `agent/controller.go`/`telemetry.go`: the `WithModelErrorLog` option and
   field.
3. `agent/modelstate.go`:
   - `recordFailure(ctx, err, usage)`: `Message` the summary, `Kind` the
     normalized kind, `Status` the provider's status; queues the warning
     after the entry lands, and sets `modelRun.failureLogged` (reset when
     each model call begins).
   - `cut off at the wrap-up point` uses `runtimeError`; `response cannot be
     recorded` wraps `runtimeText(checkResponse's error)`, both at the entry
     and at the ending.
   - The loop's endings and `noAttempt`'s use the summary; an error not yet
     logged (`noAttempt`: validation, an open circuit, the limiter, or an
     error ending the loop that `recordFailure` did not see) is logged after
     the outcome commits (queued as above), unless `failureLogged` says this call's error was
     logged already; no error values are compared.
4. `agent/budget.go`: `bound`'s refusal carries the safe detail (`bound the
   request: ` plus the summary) and, separately, the raw error;
   `refuseBudget` commits the outcome, then queues the raw error's
   warning.
5. Telemetry: no code change; events project the entry.

## Docs

ADR 0033; ADR 0008's, 0014's and 0016's status lines; the ADR index;
`docs/contract.md` where it describes `model_failure`, the outcome's detail
and the host's options; CLAUDE.md (load-bearing list, current state); the
`standalone` host passes no `WithModelErrorLog` (its log keeps classes).

## Tests

- A provider error quoting a credential in its Message, with a `Provider`,
  `Model` and `Kind` set from outside text, and one wrapping a `*url.Error`
  whose URL has `?key=`:
  - on an attempt that fails and is retried successfully: no `model_failure`
    entry (ADR 0014), and the credential and outside strings appear in no
    entry, run record, checkpoint or telemetry event;
  - on a logical call that fails for good and ends the run: its
    `model_failure` entry has the normalized kind, the status and a message
    of only those (no route), the outcome's detail the same summary, and the
    credential and outside strings appear nowhere above.
- A hard token budget whose estimator's `BoundChat` fails with a credential:
  the refusal's detail is `bound the request: other`, no credential; one
  returning a typed-nil `*llms.ProviderError` commits `bound the request:
  unknown` without panicking, and with `WithModelErrorLog` set `Activate`
  still returns that outcome and the warning has no detail.
- A response the runtime's checks refuse keeps its diagnostic text.
- A client error before any attempt (an outer layer returning a
  credential-bearing error before admission, the `noAttempt` path): no attempt
  recorded; `Activate`'s outcome, its outcome entry and the standalone report
  carry only the summary, `RunStatus` only the reason `model_error`; the
  warning is logged once, with detail only under `WithModelErrorLog`.
- A log function that sleeps past the activation's deadline does not change
  the recorded reason, for a provider failure that ends the run and for an
  estimator refusal; the queued lines are written after `Activate`'s outcome.
- Each class's summary, and the kind normalization.
- The log: with `WithModelErrorLog` the full text is logged once per error;
  without it, or with a panicking one, no text; never twice for one error.
- Existing tests that asserted the old message updated.

## Verification

`make lint`, `make test` (Postgres DSN set and required), `make
test-integration`, `make vuln`.
