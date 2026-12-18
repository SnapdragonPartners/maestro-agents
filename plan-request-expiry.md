# Plan: ADR 0034 (review-only; deleted before the first PR is opened)

Two PRs, in this order (the human operator: #34's work first, #63 next).

## PR 1: reasons, deadlines and the `expired` cause (#34)

- `agent/type.go`, `agent/manifest.go`, `agent/request.go`:
  - `RequestReason{Code, Description}`, `Type.RequestReasons`, registration checks (item 1); manifest `request_reasons`, omitted when empty.
  - `RequestKind.Expiry` (`expiry_seconds` in the manifest, omitted when zero; registration refuses negative or above `MaxRequestExpiry`).
  - `Request.Reason` (checked against the type's set at open, item 2); `Request.ExpiresAt` written by the runtime from the activation's clock plus the period (replacing what the agent set, like ID), in the entry and the checkpoint summary (item 4).
- `agent/controller.go`: `ActivationInput.RequestExpiry{Default, Max}`; negative fields refused in `begin` (`ErrNotActivatable`); the period computed when a request opens (item 3).
- Checkpoint request summaries (`RequestStatus` in the checkpoint) gain `reason` and `expires_at`; status reads them from the checkpoint and the tail (item 6). Old checkpoints decode with none.
- Registration refuses trigger kinds beginning `maestro-agents.` (item 9; lands in PR 1 so no type can claim the kind before PR 2).
- `store/records.go`: `CancelExpired`; `Valid` admits it. `agent/outcome.go`: `ErrExpired`, `ReasonExpired`, `CancelCause` maps it.
- `store/pgstore`: migration 000003 replacing the cause check; its down migration raises an error naming the rows while any `expired` cancel request exists (item 7); `SchemaVersion` 3, schema test updated (round trip empty, and down refused with an `expired` row), `sqlc diff` clean.
- `store/storehttp`: accepts `expired` (it validates with `Valid`); `storetest` adds a case recording and reading an `expired` request.
- Docs: `docs/contract.md` sections 2 (status fields), 4 (reasons, deadlines, expiry; the headless paragraph replaced), the cancel causes table; `CLAUDE.md` current state and a load-bearing bullet.
- Tests: registration refusals; a request with an undeclared reason fails the run (code state and tool); period computation table (none, default, kind's, capped, zero policy); `expires_at` in run and instance status from the checkpoint and from the tail; an old checkpoint without the fields; a heartbeat-delivered `expired` cancel commits `cancelled`/`expired`; Postgres accepts `expired` after 000003.

## PR 2: ending without an activation, and closing requests (#63, ADR 0034 items 8 to 12)

- `agent/endcancel.go`: `EndCancelled(ctx, s, run, EndOptions{Owner, Sink, Redactor, Logger})` (items 10 and 11), `ErrNoCancelRequest`: records `RequestCancel(payload cause)` for a closure without one; claims; re-reads the run under the claim and `Release`s without writing if it is terminal; reads the checkpoint envelope without decoding agent data; folds the tail with the existing `tailFold` (consumption, interrupted attempts charged); commits activation_started + outcome with consumption; emits through the optional sink.
- `agent/closure.go`: `ClosedKind` (`maestro-agents.request-closed`), `RequestClosure{Request, Cause, At}`, `CloseRequest(ctx, s, req, cause, opts)` (resumes an unfinished closure with its payload's cause), `ExpireRequest`, `UnfinishedClosures(ctx, reader)` over `Claimable`, and the closure test of item 9 (kind, strict payload, trigger ID, the request held on the instance with this handler).
- `agent/controller.go`: at `begin`, a run that passes the closure test, before its type is loaded: with a standing cancel request, the same commit as `EndCancelled` with that cause, emitted through the controller's sink; without one, refused (`ErrNotActivatable`), nothing written. A run failing the test is ordinary.
- Readers tolerate a record with no `run_started` (item 12): `Status`, `RunRequests`, `ScanRequests`, `ArtifactReferences`, the app host's run page and Outputs copy; tests for each.
- `standalone`: `Respond` after a closure reports the closure's run (existing behaviour; a test).
- Tests over memory, file and Postgres stores and the wire client: a run with a cancel request whose type is not registered ends `cancelled`; a live lease is refused; the run finished between read and claim (released, nothing written); repeat after an unknown commit; the answer-versus-closure race (both orders); `operator` closure vs `expired` closure; a worker claiming a closure before its cancel request (refused, nothing written) and after (committed with the standing cause); `CloseRequest` resuming after step 1 and after step 2 with the payload's cause; `UnfinishedClosures` via `Claimable`; a legacy-shaped run with kind `maestro-agents.request-closed` but no matching request is not treated as a closure; consumption kept when a started run with an open attempt is ended; events emitted with a sink and none without.
