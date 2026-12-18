# 0033. Model errors in records and logs

- **Status:** Proposed
- **Date:** 2026-12-17

## Context

When a model call fails, the runtime saves the error's text word for
word in durable records (#65):

- `recordFailure` (`agent/modelstate.go`) sets the `model_failure`
  entry's `Message` to `err.Error()` (ADR 0008, ADR 0014);
- the model loop's endings put the same error in the run's outcome
  `detail` (`ReasonModelError`), which `Activate` returns and the
  standalone host's report shows (a run's status shows only the
  reason's code, ADR 0024, item 7).

A provider that repeats the API key, or part of it, in an error would
leave the key in every store, for every host. No provider has been seen
doing so, but the text is not the runtime's to vouch for. Nor is a
provider's own message the only route: an error from the network library
or a client layer can quote the request URL, and some providers pass the
key in it (`?key=`). Recognising keys in text is therefore not enough.

Telemetry already keeps free text away from the host unless its
`Redactor` keeps it (ADR 0016, item 3), and the runtime's log carries an
error's class, never its text (ADR 0016, item 10). The records had no
such rule.

The human operator decided on 2026-12-17: no outside error text in run
records, and the full message only in the host's log, through a redactor
the host supplies.

## Decision

1. **A model error is recorded as what the runtime knows of it, never as
   its text.** One function, `modelErrorSummary`, makes the text that
   the `model_failure` entry's `message` and a `model_error` outcome's
   `detail` carry for an error that came from the model client or its
   estimator:
   - a `maestro-llms` provider error (`*llms.ProviderError` anywhere in
     the chain): its kind and its HTTP status (`rate_limited (status
     429)`), with no model route: the error's own `Provider` and `Model`
     strings can be filled from upstream text by an adapter or an outer
     layer, and so can what the client chain reports as its model (the
     attempt's entry already records that, as before). The kind is one
     of `maestro-llms`' `ErrorKind` constants, and any other value is
     recorded as `unknown`; the entry's `kind` holds the same normalized
     value, so telemetry's `ErrorKind` carries no outside text either;
   - a cancelled or timed-out context: `canceled` or `deadline`;
   - a network error (`net.Error`, `*url.Error`): `network`;
   - anything else: `other`.

   The class comes first (provider, then context, then network), so a
   provider error wrapping a timeout reads as the provider's. The runtime's
   own classifying never fails: a typed-nil `*llms.ProviderError` is
   `unknown`, and a panic while walking the chain (a nil receiver's
   `Unwrap`, say) makes the class `other`, so an error that reaches it
   (an estimator's, or a client's that the tool loop returned) is still
   recorded. What `maestro-llms`' tool loop does with a malformed error
   from a host's `Outer` layer before it returns is that library's and
   the host's layer's; this ADR does not change it.
2. **Text the runtime writes itself keeps its words.** A runtime error
   that wraps an outside one (`cut off at the wrap-up point`, `bound the
   request`) keeps its own prefix, followed by the outside error's
   summary. Errors made entirely by the runtime keep all their text: a
   layer that changed the request, a client that sent no attempt, and
   the runtime's own checks of a response (`response cannot be
   recorded: tool call 0 has an ID or name that is not valid UTF-8`).
   The paths are every place a model client's or estimator's error
   reaches a record: the attempt's failure, the model loop's endings,
   a call that reached no attempt, and a hard token budget's bound
   (`activation.bound`).
3. **The full text goes only to the host's log, and only through a
   redactor the host gives for the log.** For each model error it
   records, the runtime logs one warning, `agent: model call failed`,
   with run, instance, state and the class, and, if the host passed
   `WithModelErrorLog(func(text string) string)`, a `detail` that is
   what that function returns for the error's full text. It is not the
   telemetry `Redactor`: that one decides what reaches the host's sink,
   which may be more restricted than its log, and keeping an event's
   `Detail` for the sink must not let it into the log. Without the
   option, or if getting the error's text or
   the function panics, nothing of the text is logged.
   The lines are queued as the errors are recorded and written only when
   the activation has made its last durable decision (as `Activate`
   returns, whatever it returns), so neither the log function's time
   nor its panic can change what is recorded, a deadline included; and
   once per model call, tracked by a flag on the call, never by
   comparing error values. This amends ADR 0016 item 10, whose log lines carry no
   error text, for this one case, opt-in.
4. **Telemetry projects the record, as before.** A `model_failure`
   event's `Detail` is the entry's message, so it now carries the
   summary rather than the text; the host's redactor still sees it
   (ADR 0016, items 1 and 3).
5. **Records already written are not changed.** Nothing rereads a
   failure's message to decide anything: recovery charges a
   `model_failure`'s usage (ADR 0009) and ignores its message.

6. **A host's own hooks are outside this.** A `ModelClientConfig.Observer`
   (`maestro-llms`' metrics middleware) receives the client's errors as
   they happen, retried ones included, and a host's `Outer` layers see
   them too. They are the host's code, as its log handler is: what they
   keep is the host's to decide.

7. **The guarantee is about error text.** Model routes are recorded as
   before: the attempt's entry and its telemetry event carry what the
   host's model client reports as its model, metadata the host
   configures and vouches for, as it does its `Outer` layers.

8. **What this amends.** ADR 0004 item 2 describes a `model_failure` as
   the attempt's observed error, "its `maestro-llms` error kind, status
   and message": it now holds item 1's summary as its message and the
   normalized kind and status. ADR 0004 item 14's replay returns the
   recorded provider errors: what it can return is an error of the
   recorded kind and status, without the provider's text. ADR 0008 item
   12 speaks of "an error's text in a `model_failure` entry or an
   outcome's detail": for a model error, that text is now item 1's
   summary, encoded as before. ADR 0016 item 10 is amended by item 3.

## Consequences

- A key a provider echoes, or a URL carrying one, never reaches a store
  or the telemetry sink through a model error's text, whichever host runs
  the agent (item 7 says what else the host vouches for).
- Whoever debugs a failed run finds the kind and status in the record,
  and the model route in the attempt's entry when an attempt was
  recorded (a failure before any attempt has none), and the provider's explanation in the host's log if the host
  passed a log redactor that keeps it. Any other host's log has classes
  only.
- Stores written before this keep whatever text they hold.

## Rejected alternatives

- **Stripping keys from the text** (here or in `maestro-llms`): it
  depends on recognising every form a key takes, and a key in a URL or a
  partial key would pass. It may still be added in `maestro-llms` as a
  second safeguard.
- **Keeping the text of errors that are not provider errors**: a
  network error can quote the request URL, which can carry the key.
- **Logging the text without a redactor**: the log is as durable as
  the store on many hosts, and ADR 0016 keeps free text behind a
  redactor everywhere else.
- **Reusing the telemetry `Redactor` for the log**: a host may keep an
  event's detail for a restricted sink and send its log somewhere
  broader; the same callback would extend one permission to the other,
  telemetry off or not.
- **Trusting `ProviderError`'s strings**: they are set by whoever built
  the error, an adapter or an outer layer included.

## References

- [ADR 0004](0004-execution-record-and-recovery.md) (items 2 and 14),
  [ADR 0008](0008-model-states.md) (item 12), [ADR 0014](0014-model-client-and-attempt-admission.md),
  [ADR 0016](0016-telemetry-logging-and-credentials.md) (items 3 and 10),
  [ADR 0024](0024-the-external-contract.md) (item 7); issue #65.
