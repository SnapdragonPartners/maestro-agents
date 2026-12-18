# 0034. Request deadlines, reasons and expiry

- **Status:** Proposed
- **Date:** 2026-12-18

## Context

ADR 0024 item 11 described two ways for a run to wait for an answer:
*between runs*, built by ADR 0030 (the run ends with its request open,
and the answer starts the handler's run, keyed by the request's ID), and
*in the run* (STM-8: the run's status becomes `waiting`, and the answer is
delivered back into it). It also planned that a host with nobody to
answer would declare itself headless, so that a run that would wait
there ends instead, with its requests kept. #34 was opened for the in-run
wait and headless hosts.

Morris has since decided how it handles a run that needs an answer
(Morris ADR 0069, amendments of 2026-12-04 and 2026-12-16, and one in
progress):

- **A run owned by a group** posts its question to the group's channel,
  any current member answers, and whoever clicks becomes that step's
  principal. These requests have no deadline: a review can take days.
- **A run acting as the system principal** (a scheduled job, which only a
  type flagged for it can be) has nobody in a channel. Morris sends the
  admins a notice without content (the job, when it stopped, and a
  reason code the type declares), offering Cancel or a recorded
  "glass-break" that shows the question to that admin. The first admin to
  act settles it. A request left unanswered expires after a period (a
  day by default, or what the type's manifest sets, within a bound), and
  the notice then says it expired. While a scheduled job's run has an open
  request, its later slots are skipped (#33).

The human operator and Morris agreed (2026-12-18):

- The wait is built on the between-runs request flow, which already holds
  no worker. "Waiting", for Morris, means "the job's last run has an open
  request". The true in-run pause (the stored `waiting` status, delivered
  input) moves to its own issue, #71: only holding a tool call for
  approval mid-conversation (TOOL-4) needs it, and nothing does yet.
- An expiry is the request's handler run, created by the host with an
  `expired` cancel request and ended without an activation (#63). The
  store's one run per (instance, trigger ID) decides whether the answer or
  the expiry came first.
- The runtime records the deadline, the manifest's period capped by the
  host; the host may set none. The host ends the run when it passes.
- `expired` is a cause of its own on the run's outcome, so Morris can tell
  an expiry from a cancel.
- A request's reason is a code the type declares, checked against that
  set so it never carries content, each with a short description in the
  manifest for the notice.

#63, a host ending a run that has a cancel request without activating it,
is needed beside this: a waiting run's handler type may not be loadable
where the expiry is written (Morris's web service registers no agent
types), and it is what Morris needs anyway to clear a run stuck
`stopping` when its type is gone.

## Decision

### Reasons

1. **A type declares the reasons its requests give.** `Type.RequestReasons`
   is a list of `RequestReason{Code, Description}`. A code is
   `[a-z0-9_]{1,64}` and declared once. A description is 1 to 200 bytes
   of UTF-8 without control characters, and says why a run of the type
   stops to ask, without any run's content ("A counterparty did not match
   any account"). Registration refuses anything else. The manifest lists
   them (`request_reasons`, omitted when empty, so existing manifests'
   digests do not change).
2. **A request may name one of them.** `Request.Reason` is optional. When
   set, it must be a code the type declares, else the run fails
   (`state_error` from a code state, `tool_error` from a tool), as an
   undeclared (kind, handler) pair does (ADR 0030 item 4). The runtime
   accepts no other text for it, so a reason never carries content. A
   host that shows only reasons shows the code's description from the
   manifest, and a request with none as having no stated reason.

### Deadlines

3. **The host sets the policy; the type may ask for a period.**
   - `RequestKind` gains `Expiry`, a duration, zero for none, at most
     `MaxRequestExpiry` (one year); registration refuses a negative one
     or more. The manifest lists it as `expiry_seconds`, omitted when
     zero.
   - `ActivationInput.RequestExpiry` is the host's policy:
     `{Default, Max time.Duration}`. Its zero value sets no deadline on
     any request, whatever the type asks: a host with someone to answer
     (Morris's group runs, the app host) passes none. Otherwise a
     request's period is its kind's `Expiry`, or `Default` when the kind
     sets none, capped at `Max` when `Max` is not zero. A negative field
     is refused before the activation writes anything
     (`ErrNotActivatable`).
4. **The runtime records the period, and the deadline is computed from
   the record.** The `request_opened` entry carries the request with
   `expires_after_seconds`, the period it got, omitted when none. A
   request's deadline is the entry's commit time (the store's clock,
   `store.Entry.At`) plus that period, so every host and every later
   read agrees on it, whatever policy a later activation passes. A read
   fills `Request.ExpiresAt` beside `OpenedAt`; neither is in the entry
   itself.
5. **The runtime enforces nothing.** An open request holds no worker and
   no activation, so nothing in the runtime is running when a deadline
   passes. The host watches deadlines (it already lists open requests,
   ADR 0030 items 15 to 17) and expires each one it finds past its
   deadline (item 8).

### Listing

6. **Statuses carry what a notice needs.** A run's and an instance's
   open requests (`RequestStatus`, ADR 0030 items 15 and 16) gain
   `reason` (omitted when none), `opened_at` and `expires_at` (omitted
   when none). The checkpoint's request summaries gain the reason, the
   period and the opening time, so a status computes `expires_at`
   without reading the requests' entries. A summary from a checkpoint
   written before this has none of them, and its request has no
   deadline: it was opened under no policy.

### Expiry

7. **`expired` is a cancellation cause.** `store.CancelExpired`
   (`expired`) joins `operator`, `superseded` and `unauthorized`
   (ADR 0024 item 6), with `agent.ErrExpired` and the reason
   `ReasonExpired` (`expired`): a run cancelled with it commits
   `cancelled` with that reason, never `operator`. The Postgres store's
   check on the cause widens in migration 000003 (`SchemaVersion` 3,
   expand-only: the constraint is replaced by one that admits the four
   causes); the memory and file stores and the wire form accept it;
   `storetest` checks it.
8. **An expiry is the request's handler run, ended without an
   activation.** `agent.ExpireRequest(ctx, s, req, opts)` does it for a
   host, in three steps, each safe to repeat:
   1. `CreateRun` for the request's instance with the request's ID as
      the trigger ID, the handler as the agent type, trigger kind
      `agent.ExpiredKind` (`expired`), and the payload `agent.Expiry`
      (`{"request": <the request as opened>, "at": <host's time>}`). If
      a run already exists for that trigger, it is the answer's (or an
      earlier expiry's) and is returned unchanged: the store's one run
      per (instance, trigger ID) decides which came first (ADR 0030
      item 10). `ErrInstanceBusy` (another run is unfinished on the
      instance) leaves the request open, and the host tries again, as
      for an answer.
   2. `RequestCancel(run, expired)`. A cancel request already recorded
      stands (its first cause wins, ADR 0024 item 6).
   3. `agent.EndCancelled` (item 10).
   A host that writes its own run record first (Morris) does steps 1
   and 2 itself, with its own principal and record, and calls
   `EndCancelled`. `ExpireRequest` does not check the deadline: when to
   expire is the host's decision (item 5), and an expiry before the
   deadline is the host's to make, as a cancel is.
9. **A run of trigger kind `expired` is never activated as its handler.**
   Between steps 1 and 2 a worker may claim the run. An activation whose
   run has trigger kind `expired` ends it as `EndCancelled` does,
   `cancelled` with reason `expired`, before loading its type or checking
   its trigger kind against the type's manifest, whether or not the
   cancel request has landed. So the handler never sees an `Expiry`
   payload, and a handler type need not declare the kind.

### Ending a cancelled run without an activation (#63)

10. **`agent.EndCancelled(ctx, s, run, owner)` ends a run that has a
    cancel request, or has trigger kind `expired`, without loading its
    type or reading its checkpoint.** It takes only a `store.Store`, so a
    service with no registry (Morris's web service, over the wire
    client or its own store) can call it.
    - It reads the run. A terminal run is returned as it is. A run with
      neither a cancel request nor trigger kind `expired` is refused
      (`ErrNoCancelRequest`), and so is a `waiting` run (none exists
      before #71).
    - It claims the instance with a short lease, under the usual
      fencing: a live lease is refused as a claim is
      (`store.ErrNotClaimable`), and the host tries again later or lets the
      lease's holder end the run, which reads the same request.
    - In one commit it appends an `activation_started` entry and an
      `outcome` entry (`cancelled`, the cause's reason, detail
      `ended without an activation`), sets the run's outcome and
      releases the instance (ADR 0003 item 10). It writes no
      `run_started` and no checkpoint. Reason: `expired` for trigger
      kind `expired` without a request, else the request's cause.
    - It is safe to repeat: a commit whose result is unknown is
      followed by a read of the run, and a run already terminal is
      returned.
11. **A record without `run_started` is valid.** A run ended by item 10
    before it ever started has no `run_started` entry, and its status
    reports the reason with no state, step or budgets. Everything that
    reads records (`Status`, `RunRequests`, `ArtifactReferences`, the
    app host's pages) already handles a run with no checkpoint; it is
    checked for one with no `run_started` too.

### What does not change

12. **The request flow is ADR 0030's.** A request is open until a run
    exists for its ID as trigger ID; an answer that comes after an expiry
    finds the expiry's run and is refused as a repeated answer is (the
    standalone host's `Respond` reports that run; a host checks its
    trigger kind to tell the responder it expired). A run that asks still
    finishes; the expiry is never written to it.
13. **No host here sets a deadline yet.** The standalone host and the app
    host pass no policy, so their requests have none, as before. A host
    with nobody to answer passes one; "headless" is that policy, not a
    separate declaration.

### Amendments

- **ADR 0003, item 10:** a run's ending may be committed by
  `EndCancelled`, which claims and releases like an activation but runs
  no step (item 10).
- **ADR 0004, items 2 and 3:** a run's record may end with no
  `run_started` (item 11); a `request_opened` entry's request may carry
  `reason` and `expires_after_seconds`; the checkpoint's request
  summaries gain the reason, period and opening time (items 2, 4 and 6).
- **ADR 0011:** a manifest lists `request_reasons` and each request
  kind's `expiry_seconds` (items 1 and 3).
- **ADR 0024, item 6:** a fourth cancellation cause, `expired` (item 7).
  **Item 11:** headless is a deadline policy, not a declaration, and a
  run in such a host does not end in a special way; the in-run wait is
  #71 (item 13). **Item 18:** #34 is built as decided here.
- **ADR 0027:** migration 000003 (item 7).
- **ADR 0030, items 4, 7 and 15 to 17:** reasons, deadlines and the
  status's new fields (items 1 to 6).

## Consequences

- Morris writes a deadline policy for system-principal runs and none for
  group runs, lists open requests with their deadlines, shows a
  notice from `reason` and the manifest's description, expires with
  `EndCancelled` after writing its own run, and tells an expiry
  (`expired`) from a cancel (`operator`) by the outcome's reason.
- A release with this opens its notes with "Database migration
  required" (`SchemaVersion` 3).
- Existing agents and manifests are unchanged: reasons and periods are
  optional, and the manifest omits them when empty.
- A host that never expires requests sees no change.

## Rejected alternatives

- **The runtime enforcing deadlines.** Nothing runs for an open request,
  so the runtime could only check one at an activation that an
  unanswered request never gets.
- **Writing the expiry onto the run that asked.** That run has finished;
  a second outcome would contradict ADR 0003's one ending per run.
- **A deadline as an absolute time chosen at open.** The opening's
  commit time is the store's, unknown until it lands; a period recorded
  with the request and added to `Entry.At` needs no clock but the
  store's.
- **A reason as free text, or a code without a declared set.** Either
  could carry content into a notice that must have none.
- **An `expired` trigger kind without a cancel request** (no migration).
  Morris confirmed the cancel request, which makes `EndCancelled` one
  path for every cause and shows the run as `stopping` until it lands.

## Not decided here

- The true in-run pause (#71).
- Schedule triggers and slot skipping (#33): it reads open requests with
  `OpenRequests` to skip a slot.
- What the app host shows for an expired request; it sets no deadline.

## References

- ADRs [0003](0003-run-model-identities-and-activation-results.md) item
  10, [0004](0004-execution-record-and-recovery.md),
  [0011](0011-manifests.md), [0024](0024-the-external-contract.md) items
  6, 11 and 18, [0027](0027-the-postgres-store.md),
  [0030](0030-requests-responses-and-display-blocks.md)
- Issues [#34](https://github.com/SnapdragonPartners/maestro-agents/issues/34),
  [#63](https://github.com/SnapdragonPartners/maestro-agents/issues/63),
  [#71](https://github.com/SnapdragonPartners/maestro-agents/issues/71),
  [#33](https://github.com/SnapdragonPartners/maestro-agents/issues/33)
- Morris ADR 0069 and its amendments of 2026-12-04 and 2026-12-16, and
  the one in progress on hosts with nobody to answer
