# Plan: ADR 0034 (review-only; deleted before the first PR is opened)

Two PRs, in this order (the human operator: #34's work first, #63 next).

## PR 1: reasons, deadlines and the `expired` cause (#34)

- `agent/type.go`, `agent/manifest.go`, `agent/request.go`:
  - `RequestReason{Code, Description}`, `Type.RequestReasons`, registration checks (item 1); manifest `request_reasons`, omitted when empty.
  - `RequestKind.Expiry` (`expiry_seconds` in the manifest, omitted when zero; registration refuses negative or above `MaxRequestExpiry`).
  - `Request.Reason` (checked against the type's set at open, item 2); `Request.ExpiresAfterSeconds` written by the runtime (replacing what the agent set, like ID); `Request.ExpiresAt` filled on read beside `OpenedAt`.
- `agent/controller.go`: `ActivationInput.RequestExpiry{Default, Max}`; negative fields refused in `begin` (`ErrNotActivatable`); the period computed when a request opens (item 3).
- Checkpoint request summaries (`RequestStatus` in the checkpoint) gain `reason`, `expires_after_seconds`, `opened_at`; the tail fold fills `opened_at` from `Entry.At`; status computes `expires_at` (item 6). Old checkpoints decode with none.
- `store/records.go`: `CancelExpired`; `Valid` admits it. `agent/outcome.go`: `ErrExpired`, `ReasonExpired`, `CancelCause` maps it.
- `store/pgstore`: migration 000003 replacing the cause check (up and down), `SchemaVersion` 3, schema test updated, `sqlc diff` clean.
- `store/storehttp`: accepts `expired` (it validates with `Valid`); `storetest` adds a case recording and reading an `expired` request.
- Docs: `docs/contract.md` sections 2 (status fields), 4 (reasons, deadlines, expiry; the headless paragraph replaced), the cancel causes table; `CLAUDE.md` current state and a load-bearing bullet.
- Tests: registration refusals; a request with an undeclared reason fails the run (code state and tool); period computation table (none, default, kind's, capped, zero policy); `expires_at` in run and instance status from the checkpoint and from the tail; an old checkpoint without the fields; a heartbeat-delivered `expired` cancel commits `cancelled`/`expired`; Postgres accepts `expired` after 000003.

## PR 2: ending without an activation and `ExpireRequest` (#63, ADR 0034 items 8 to 11)

- `agent/endcancel.go`: `EndCancelled(ctx, s, run, owner)` (item 10), `ErrNoCancelRequest`; `ExpiredKind`, `Expiry`, `ExpireRequest` (item 8).
- `agent/controller.go`: a run of trigger kind `expired` ends `cancelled`/`expired` at `begin`, before the type is loaded (item 9), through the same commit as `EndCancelled`.
- Readers tolerate a record with no `run_started` (item 11): `Status`, `RunRequests`, `ScanRequests`, `ArtifactReferences`, the app host's run page and Outputs copy; tests for each.
- `standalone`: `Respond` after an expiry reports the expiry's run (existing behaviour; a test).
- Tests over memory, file and Postgres stores and the wire client: a run with a cancel request whose type is not registered ends `cancelled`; a live lease is refused; repeat after an unknown commit; the answer-versus-expiry race (both orders); a worker claiming an `expired` run between `CreateRun` and `RequestCancel`.
