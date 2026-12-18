# 0033. Model errors in records and logs

- **Status:** Proposed
- **Date:** 2026-12-17

## Context

When a model call fails, the runtime saves the error's text word for
word in durable records (#65):

- `recordFailure` (`agent/modelstate.go`) sets the `model_failure`
  entry's `Message` to `err.Error()` (ADR 0008, ADR 0014);
- the model loop's endings put the same error in the run's outcome
  `detail` (`ReasonModelError`), which the run's status shows
  (ADR 0024, item 7).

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
records, and the full message only in the host's log, through the host's
redactor.

## Decision

1. **A model error is recorded as what the runtime knows of it, never as
   its text.** One function, `modelErrorSummary`, makes the text that
   the `model_failure` entry's `message` and a `model_error` outcome's
   `detail` carry for an error that came from the model client:
   - a `maestro-llms` provider error (`*llms.ProviderError` anywhere in
     the chain): the provider and model it names, its kind and its HTTP
     status, written by the runtime (`anthropic/claude-x:
     rate_limited (status 429)`); the entry's `kind` and `status` keep
     the same values as now;
   - a cancelled or timed-out context: `canceled` or `deadline`;
   - a network error (`net.Error`, `*url.Error`): `network`;
   - anything else: `other`.

   The class comes first (provider, then context, then network), so a
   provider error wrapping a timeout reads as the provider's.
2. **Text the runtime writes itself keeps its words.** A runtime error
   that wraps an outside one (`cut off at the wrap-up point`, `response
   cannot be recorded`) keeps its own prefix, followed by the outside
   error's summary. Errors made entirely by the runtime (a layer that
   changed the request, a client that sent no attempt) are unchanged.
3. **The full text goes only to the host's log, through its
   redactor.** For each model error it records, the runtime logs one
   warning, `agent: model call failed`, with run, instance, state, the
   class and, as `detail`, the error's text as the host's `Redactor`
   leaves it: the runtime builds the `model_failure` event the entry
   projects to, puts the full text in its `Detail`, and passes it to
   the redactor; what is left of `Detail` is logged. Without a
   redactor, or if it panics, nothing of the text is logged. This
   amends ADR 0016 item 10, whose log lines carry no error text, for
   this one case and only through the redactor.
4. **Telemetry projects the record, as before.** A `model_failure`
   event's `Detail` is the entry's message, so it now carries the
   summary rather than the text; the host's redactor still sees it
   (ADR 0016, items 1 and 3).
5. **Records already written are not changed.** Nothing rereads a
   failure's message to decide anything: recovery charges a
   `model_failure`'s usage (ADR 0009) and ignores its message.

## Consequences

- A key a provider echoes, or a URL carrying one, never reaches a store,
  a run's status or the telemetry sink, whichever host runs the agent.
- Whoever debugs a failed run finds the provider, kind and status in the
  record, and the provider's explanation in the host's log if the host's
  redactor keeps it. A host with no redactor sees classes only.
- Stores written before this keep whatever text they hold.

## Rejected alternatives

- **Stripping keys from the text** (here or in `maestro-llms`): it
  depends on recognising every form a key takes, and a key in a URL or a
  partial key would pass. It may still be added in `maestro-llms` as a
  second safeguard.
- **Keeping the text of errors that are not provider errors**: a
  network error can quote the request URL, which can carry the key.
- **Logging the text without the redactor**: the log is as durable as
  the store on many hosts, and ADR 0016 keeps free text behind the
  redactor everywhere else.

## References

- [ADR 0008](0008-model-states.md), [ADR 0014](0014-model-client-and-attempt-admission.md),
  [ADR 0016](0016-telemetry-logging-and-credentials.md) (items 3 and 10),
  [ADR 0024](0024-the-external-contract.md) (item 7); issue #65.
