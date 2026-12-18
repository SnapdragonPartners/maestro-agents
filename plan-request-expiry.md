# Plan: ADR 0034 (review-only; deleted before the first PR is opened)

Two PRs, in this order (the human operator: #34's work first, #63 next).

## PR 1: reasons, deadlines and the `expired` cause (#34)

- `agent/type.go`, `agent/manifest.go`, `agent/request.go`:
  - `RequestReason{Code, Description}`, `Type.RequestReasons`, registration checks (item 1); manifest `request_reasons`, omitted when empty.
  - `RequestKind.Expiry` (`expiry_seconds` in the manifest, omitted when zero; registration refuses negative or above `MaxRequestExpiry`).
  - `Request.Reason` (checked against the type's set at open, item 2); `Request.ExpiresAt` written by the runtime from the activation's clock plus the period (replacing what the agent set, like ID), in the entry and the checkpoint summary (item 4).
- `agent/controller.go`: `ActivationInput.RequestExpiry{Default, Max}`; negative fields refused in `begin` (`ErrNotActivatable`); the period computed when a request opens (item 3).
- Checkpoint request summaries (`RequestStatus` in the checkpoint) gain `reason` and `expires_at`; status reads them from the checkpoint and the tail (item 6). Old checkpoints decode with none.
- Registration refuses a type name or trigger kind beginning `maestro-agents.` (item 9; lands in PR 1 so no type can claim the prefix before PR 2).
- `store/records.go`: `CancelExpired`; `Valid` admits it. `agent/outcome.go`: `ErrExpired`, `ReasonExpired`, `CancelCause` maps it.
- `store/pgstore`: migration 000003 replacing the cause check; its down migration raises an error naming the rows while any `expired` cancel request exists (item 7); `SchemaVersion` 3, schema test updated (round trip empty, and down refused with an `expired` row), `sqlc diff` clean.
- `store/storehttp`: accepts `expired` (it validates with `Valid`); `storetest` adds a case recording and reading an `expired` request.
- Docs: `docs/contract.md` sections 2 (status fields), 4 (reasons, deadlines, expiry; the headless paragraph replaced), the cancel causes table; `CLAUDE.md` current state and a load-bearing bullet.
- Tests: registration refusals; a request with an undeclared reason fails the run (code state and tool); period computation table (none, default, kind's, capped, zero policy); `expires_at` in run and instance status from the checkpoint and from the tail; an old checkpoint without the fields; a heartbeat-delivered `expired` cancel commits `cancelled`/`expired`; Postgres accepts `expired` after 000003.

## PR 2: ending without an activation, and closing requests (#63, ADR 0034 items 8 to 12)

- `agent/endcancel.go`: `EndCancelled(ctx, s, run, EndOptions{Owner, Sink, Redactor, Logger})` (items 10 and 11), `ErrNoCancelRequest`: records `RequestCancel(payload cause)` for a closure without one; claims; re-reads the run under the claim and `Release`s without writing if it is terminal; reads the checkpoint envelope without decoding agent data; folds the tail with the existing `tailFold` (consumption, interrupted attempts charged); commits activation_started + outcome with consumption; emits through the optional sink.
- `agent/closure.go`: `ClosureType` (`maestro-agents.request-closed`, the closure run's agent type and trigger kind), `RequestClosure{Request, Cause, At}`, `NewClosureRun(req, cause, at, runID)`, `CloseRequest(ctx, s, req, cause, opts)` (validates the cause; `RunByTrigger` first, resuming an unfinished closure with its payload's cause; else verifies the exact ID among the asking run's open requests through `agent.StatusReader` (the wire client's server-side `Status`) or `agent.Status`, before `CreateRun`); `StatusReader` optional interface, `ExpireRequest`, `UnfinishedClosures(ctx, reader, instance)` over `Runs`, `UnfinishedClosuresAll(ctx, reader)` over `Claimable`.
- `agent/type.go`: registration refuses a type name or trigger kind beginning `maestro-agents.` (lands in PR 1).
- No controller change for closures: a worker refuses a run of an unregistered type already (`ErrNotActivatable`, nothing written).
- Readers tolerate a record with no `run_started` (item 12): `Status`, `RunRequests`, `ScanRequests`, `ArtifactReferences`, the app host's run page and Outputs copy; tests for each.
- `standalone`: `Respond` handles a closure explicitly in `existingRun` and when a closure wins the `CreateRun` race in `makeRun`: reports the closure's run (status, reason) with `ErrRequestClosed`, no activation; and rechecks the trigger before returning `ErrBusy`; tests for the three orders (closure before, during drain, at `CreateRun`).
- `store/storehttp`: `Call.AgentType`, `Call.TriggerKind` for `OpCreateRun`; a test that an authorizer sees them and can refuse a `ClosureType` run.
- Tests over memory, file and Postgres stores and the wire client: a run with a cancel request whose type is not registered ends `cancelled`; a live lease is refused; the run finished between read and claim (released, nothing written); repeat after an unknown commit; the answer-versus-closure race (both orders); `operator` closure vs `expired` closure; a worker refusing a closure run (nothing written); `CloseRequest` refusing an invalid cause, a malformed request ID, a request whose run is not on the instance and an ID with a wrong ordinal (no such request), each leaving the request open; verification over the wire client with an asking run whose record exceeds `MaxResponseBytes` (server-side status); `CloseRequest` resuming after step 1 and after step 2 with the payload's cause; `UnfinishedClosures` and `UnfinishedClosuresAll`; `EndCancelled` refusing a malformed `ClosureType` run without a cancel request and ending it with the cause of one recorded later; consumption kept when a started run with an open attempt is ended; events emitted with a sink and none without.
