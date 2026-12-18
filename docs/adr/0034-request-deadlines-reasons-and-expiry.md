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
- An expiry is a run for the request's ID, created by the host with an
  `expired` cancel request and ended without an activation (#63). (The
  ADR makes it a run of a reserved type rather than of the handler, item
  9, and uses the same path for an admin's Cancel, cause `operator`.) The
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
4. **The runtime records the deadline.** When a request opens, the
   runtime sets `Request.ExpiresAt` to the activation's clock plus the
   period it got (absent when none) and writes it in the
   `request_opened` entry and in the checkpoint's summary of the
   request, which the same commit may carry (a code state's transition,
   a completing tool's result). Every host and every later read sees the
   same deadline, whatever policy a later activation passes. The clock
   is the runtime's, not the store's: the store stamps `Entry.At` only
   as the commit lands, after the checkpoint that covers the entry has
   been built. Deadlines are coarse (Morris's default is a day), so a
   worker's clock skew is immaterial; a host compares with its own clock.
   `Request.OpenedAt` keeps ADR 0030's meaning (`Entry.At`, filled on a
   full read).
5. **The runtime enforces nothing.** An open request holds no worker and
   no activation, so nothing in the runtime is running when a deadline
   passes. The host watches deadlines (it already lists open requests,
   ADR 0030 items 15 to 17) and expires each one it finds past its
   deadline (item 8).

### Listing

6. **Statuses carry what a notice needs.** A run's and an instance's
   open requests (`RequestStatus`, ADR 0030 items 15 and 16) gain
   `reason` and `expires_at`, each omitted when none, read from the
   checkpoint's summaries (which gain both) and the tail's entries. A
   summary from a checkpoint written before this has neither, and its
   request has no deadline: it was opened under no policy.

### Expiry and cancel

7. **`expired` is a cancellation cause.** `store.CancelExpired`
   (`expired`) joins `operator`, `superseded` and `unauthorized`
   (ADR 0024 item 6), with `agent.ErrExpired` and the reason
   `ReasonExpired` (`expired`): a run cancelled with it commits
   `cancelled` with that reason, never `operator`. The Postgres store's
   check on the cause widens in migration 000003 (`SchemaVersion` 3,
   expand-only: the constraint is replaced by one that admits the four
   causes). Its down migration refuses, with an error naming the rows,
   while any cancel request has the cause `expired`, or any non-terminal
   run names the agent type `maestro-agents.request-closed` (a closure
   left before its cancel request, which no older binary could finish):
   dropping or rewriting them would lose the recorded cause, and an
   unfinished closure would block its instance, so a downgrade first
   needs the host to finish or decide them. Stores without migrations
   (memory, file) have no downgrade; the release notes say to run the
   sweep before going back. The memory and file
   stores and the wire form accept the cause; `storetest` checks it.
8. **Expiring or cancelling a request is a closure run, ended without an
   activation.** An open request is closed by any run for its ID as
   trigger ID on its instance (ADR 0030 item 10), so a host that ends it
   without an answer makes that run itself and ends it at once, with the
   cause recorded from the start: `expired` for an expiry, `operator` for
   an admin's Cancel (the run that asked is terminal, so cancelling it
   would change nothing). `agent.CloseRequest(ctx, s, req, cause, opts)`
   does it, and `agent.ExpireRequest` is `CloseRequest` with `expired`.
   - **It checks before it writes.** The cause must be valid. Then
     `RunByTrigger(instance, request ID)`: a run already there is handled
     as step 1 says (an answer's, or a closure to finish with its
     payload's cause), without verifying the request again. Otherwise
     the request must be open: the asking run (found from the ID, ADR
     0030 item 3) must be on the request's instance and its status must
     list exactly that ID among its open requests (ADR 0030 item 15; a
     run opens at most 100, so the list is whole). The status comes from
     the store's own `Status` when it has one (`agent.StatusReader`,
     which `storehttp.Client` implements: the server computes it, so the
     check is one bounded response however long the record), else from
     `agent.Status`. A status that does not list the ID may mean a run
     was made for it after the first look (a status omits a request
     whose trigger has a run), so `RunByTrigger` is read again, and a run
     found then is handled as step 1 says. Only then is the ID
     `ErrInvalid` (or the read's error), with nothing written, so a bad call, a typo'd ordinal included,
     never closes or consumes a request. The handler and the request's
     content are not used: a closure does not depend on them.
   - Then, each step safe to repeat:
     1. `CreateRun` on the request's instance with the request's ID as
        the trigger ID, **the reserved agent type `agent.ClosureType`
        (`maestro-agents.request-closed`)** as its agent type and trigger
        kind, and the payload `agent.RequestClosure` (`{"request": <the
        request's ID>, "cause": <the cause>, "at": <host's time>}`), so
        the intended cause is durable with the run before any cancel
        request exists. If a run already exists for that trigger, the
        store's one run per (instance, trigger ID) has decided which came
        first: an answer's run, or a terminal closure, is returned
        unchanged; an unfinished closure (an earlier call stopped after
        step 1 or 2) goes on with the cause its payload records.
        `ErrInstanceBusy` (another run is unfinished on the instance)
        leaves the request open, and the host tries again, as for an
        answer.
     2. `RequestCancel(run, cause)`, the payload's cause. If a request
        already stands, its first cause wins (ADR 0024 item 6).
     3. `agent.EndCancelled` (item 10), which commits the standing cause.
   - A host on its own store that writes its own run record first
     builds the run with `agent.NewClosureRun(req, cause, at, runID)`
     which makes the
     agent type, kind, trigger ID and payload and checks the cause (so no
     host hand-rolls a closure), verifies the request as above, creates
     it, and calls `EndCancelled`, which does step 2 when it is missing.
     `CloseRequest` does not check the deadline: when to expire is the
     host's decision (item 5), as a cancel is. The calls need the control
     plane's authority (`RequestCancel`), never a worker's.
   - **It is the control plane's, on the host's own store.** Closing a
     request and ending a run (item 10) are a host's control-plane work,
     done where it holds its store natively: Morris's run service holds
     its Postgres store, and only its workers reach the store over the
     wire, with no cancel authority. Neither has a wire route of its own.
     Over the wire client they still work, through the existing routes,
     with every wire read's limits (a record larger than the client's
     response cap cannot be read), which this ADR neither changes nor
     relies on.
   - **A closure made but not yet ended is reported as such.**
     `CloseRequest` returns `agent.Closed` (the request's run, whether it
     is a closure, and whether this call made it, with the run's status
     and reason). Once the closure's existence is known (`CreateRun`
     confirmed it, or a read found it), every exit returns it, with no
     error: if anything after that did not finish (`RequestCancel`
     failing or losing its answer, a live lease on the instance,
     `store.ErrNotClaimable`, a store failure while ending), the result
     has `Pending` set and `Progress`, the error that stopped it, kept
     for the log. The request is closed and can no longer be answered,
     and the sweep (below) finishes the closure, recording its cancel
     request if it is missing. Only when `CreateRun`'s result is unknown
     is the error indeterminate, and a caller rereads (ADR 0003 item 14). The same
     holds for `EndCancelled` itself: a cancel request it recorded before
     a refused claim is reported (`Ended.Pending`), never as a refusal
     that applied nothing.
   - **Creating a closure is authorized as one.** Any run for a request's
     ID closes the request, so a credential that may create runs on an
     instance can already close its requests by answering them; a
     closure adds a cause a privileged sweep will record. So the wire
     form's `Call` gains `AgentType` and `TriggerKind` for `CreateRun`
     (ADR 0026), and a host's `Authorizer` refuses `ClosureType` to any
     credential not allowed to cancel (`OpRequestCancel`) on the
     instance. A host serving its own store applies the same rule where
     it creates runs.
   - **An unfinished closure is found again from the store.** A request
     whose closure run exists is no longer open, so `OpenRequests` does
     not list it. `agent.UnfinishedClosures(ctx, reader, instance)` lists
     an instance's non-terminal closure runs (`Reader.Runs` with the
     `runnable` filter, authorized on the instance), and
     `agent.UnfinishedClosuresAll(ctx, reader)` lists them store-wide
     through `store.RunLister` where the store has it (every
     non-terminal one, leased or not), else from `Reader.Claimable` (an unfinished closure is runnable with no
     live owner once its caller is gone), for a host on its own store:
     over the wire, `Claimable` is one response of every ready run,
     which a busy store can push past the client's cap. So a host that
     closes requests keeps a durable list of the instances it closes
     them on (Morris's own run records are one), and sweeps those with
     `UnfinishedClosures` at start-up and periodically; only a host on
     its own store may sweep with `UnfinishedClosuresAll` instead. Each
     goes to `EndCancelled`.
9. **No worker runs a closure.**
   - Registration refuses a type whose name, or any of whose trigger
     kinds, begins `maestro-agents.` (the prefix ADR 0032 reserves for
     the host's own records). A closure run names the reserved type, so
     every worker refuses to activate it as it refuses any run of a type
     it lacks (`ErrNotActivatable`, nothing written), whatever its
     record holds; only `EndCancelled`, with the control plane's
     authority, ends it. Nothing has to be looked up to tell a closure
     from an ordinary run, and the handler never sees a
     `RequestClosure` payload.
   - **Upgrade check.** A store written before this could hold a run of a
     type named with the prefix, which `EndCancelled` would take for a
     closure only if its payload also decodes as a `RequestClosure` with
     a valid cause naming the run's own trigger ID. Before upgrading, a
     host confirms that no type it registers has a name or trigger kind
     beginning `maestro-agents.` (registration would now refuse it) and
     that no non-terminal run names such a type; the release notes say
     so. No reference host or known agent module uses the prefix.
### Ending a cancelled run without an activation (#63)

10. **`agent.EndCancelled(ctx, s, run, opts)` ends a run that has a
    cancel request, or is a closure, without loading its type or
    decoding its agent data.** It takes only a `store.Store`, so a
    service with no registry (Morris's run service, on its own store)
    can call it, with the control plane's authority (item 8). A run is a
    closure for it when its agent type and trigger kind are both
    `ClosureType` and its payload
    decodes strictly as a `RequestClosure` with a valid cause naming the
    run's trigger ID. `EndOptions` carries the owner name for the claim,
    and an optional `Sink`, `Redactor` and `*slog.Logger` (item 11). It
    returns `agent.Ended`: the run as it now is, and `Pending` when a
    cancel request it recorded stands but the run could not be ended
    yet (item 8).
    - It reads the run. A terminal run is returned as it is. A run with a
      standing cancel request is ended with that request's cause,
      whatever its payload holds, so a malformed closure (a host's
      hand-written record) is recovered by recording a cancel request
      for it, never by inferring a cause. A closure with no cancel
      request gets one, with its payload's cause; a `ClosureType` run
      whose payload is not such a closure, and any other run, without a
      request is refused (`ErrNoCancelRequest`), and so is a `waiting`
      run (none exists before #71).
    - It claims the instance with a short lease, under the usual
      fencing: a live lease is refused as a claim is
      (`store.ErrNotClaimable`, or `Pending` if this call recorded the
      cancel request), and the host tries again later or lets the
      lease's holder end the run, which reads the same request.
    - **It reads the run again under its claim.** An activation may have
      finished the run between the first read and the claim; then it
      releases the claim (`Release`) without writing and returns the run
      as it now is.
    - **It keeps the run's consumption.** It reads the latest checkpoint
      envelope for the run (the runtime's own fields: consumption,
      budgets, publications, requests; never the agent's data, which
      only the type can decode) and folds the entries after it as an
      activation's recovery does (ADR 0004 items 5 and 13): a turn
      counts, and an attempt left open is charged its reservation. The
      outcome carries that consumption, so the run record and its
      terminal status agree. An envelope this version cannot read
      refuses the call (`ErrNotActivatable`), releasing the claim
      without writing.
    - In one commit it appends an `activation_started` entry (owner,
      epoch, the checkpoint and record positions it read) and an
      `outcome` entry (`cancelled`, the standing cause's reason, detail
      `ended without an activation`), sets the run's outcome and
      consumption and releases the instance (ADR 0003 item 10). It
      writes no `run_started` and no checkpoint.
    - It is safe to repeat: a commit whose result is unknown is
      followed by a read of the run, and a run already terminal is
      returned.
11. **Its entries reach telemetry when the caller asks.** With
    `EndOptions.Sink` set, the two entries are emitted after the commit
    as an activation's are (ADR 0016 items 1 to 3): `Detail` through
    `EndOptions.Redactor`, cleared without one. Without a sink nothing
    is emitted; a host using `agent.StoreSink` passes it.
12. **A record without `run_started` is valid.** A run ended by item 10
    before it ever started has no `run_started` entry, and its status
    reports the reason with no state or step. Everything that reads
    records (`Status`, `RunRequests`, `ScanRequests`,
    `ArtifactReferences`, the app host's pages and Outputs copy) is
    checked for such a record.

### Upgrading

13. **Every store server and worker is upgraded before a host writes the
    new shapes.** A Postgres store accepts a newer schema (ADR 0027), so
    old binaries keep running during a rolling upgrade: an old store
    (or a wire handler over one) refuses the cause `expired` before it
    reaches the database; an old handler's strict `DecodeResponse`
    refuses a request carrying `reason` or `expires_at`. (An old worker
    refuses a closure run as of a type it lacks, as a new one does.) So a host, in this order: migrates (000003); upgrades every
    store server (every process serving `storehttp` or opening the
    store), every worker and every agent module; and only then passes
    `RequestExpiry`, deploys types that declare reasons or periods, or
    closes requests. The fields are written only by a runtime of this
    version and only when a type or the host asks for them, so a host
    that does none of these writes nothing new.

    **Rolling back runs the order backwards,** in four steps:
    1. *Gate.* The host closes every path that admits a new shape: no
       `RequestExpiry`; no types declaring reasons or periods; no new
       closure (no `CreateRun` of `ClosureType`, whichever API built the
       run: `CloseRequest`, `NewClosureRun` or the host's own); no
       `RequestCancel` with `expired` except the drain's (step 2); and no
       answer to a request that carries `reason` or `expires_at` (its
       response would embed them). It lets writes in flight on those
       paths settle. The gate stays closed until step 4 is done.
    2. *Drain.* It finishes what already holds a new shape: every
       non-terminal handler run whose response embeds `reason` or
       `expires_at` (an older worker's strict `DecodeResponse` would
       refuse it, and a resubmission finds the same run); every
       unfinished closure, recording its cancel request with the cause its
       payload holds, never another (the first cause would fix it
       forever); and every run with an `expired` cancel request. It lets
       those writes settle.
    3. *Check.* Without regard to leases (a closer that crashed after its
       claim leaves a closure no ready-run listing shows), it lists every
       non-terminal run naming `maestro-agents.request-closed`, every
       non-terminal run with an `expired` cancel request (item 7 allows
       the cause on any run, and an older worker refuses it), and every
       non-terminal handler run with an extended response, by
       `Reader.Runs` per instance, `store.RunLister` where the store has
       it, or the queries the release notes give for Postgres, and goes
       on only when all three are empty.
    4. *Replace.* It replaces workers, answer writers and store servers
       with the older version; with that, no process can write a new
       shape, and the gate has nothing left to hold. Runs that reached a terminal state are
    kept as they are: an older reader reads only their status. **The schema stays
    at 3 unless no `expired` cancel request was ever recorded.** A
    cancel request outlives its run, so any expiry leaves one; older
    binaries run against schema 3 (a store accepts a newer schema, ADR
    0027), so a rollback replaces binaries only. A host checks before
    migrating down that no `expired` row and no unfinished closure
    exists (the queries are in the release notes); item 7's down
    migration refuses otherwise.

### What does not change

14. **The request flow is ADR 0030's.** A request is open until a run
    exists for its ID as trigger ID; an answer that comes after a
    closure finds the closure's run and is refused as a repeated answer
    is. A host reads the run's agent type and outcome to tell the
    responder the request expired or was cancelled. The standalone
    host's `Respond` does so explicitly: a closure found for the
    request, before it submits or because a closure won the race to
    `CreateRun`, is reported as the request's run (its status and
    reason) with `ErrRequestClosed`, never activated and never taken for
    a handler of the wrong type. Before `Respond` returns `ErrBusy`, it
    reads the request's trigger again: a closure created after its first
    look (one the drain could not run) is reported the same way, so a
    responder is never told to retry a request already closed. Once a
    host has found that it serves the request, it looks for a closure
    before it checks that the handler is still available, so a closed
    request whose handler was since removed is `ErrRequestClosed`, not
    an invalid answer. The app
    host's `Workspace.Accept`, which its pages, API and renderers use,
    applies the same check: a closure found before it creates the run,
    or returned by `CreateRun` because it won, is `ErrRequestClosed`,
    never an `Accepted` answer, since acceptance means the handler's run
    exists (ADR 0032 item 19). Both hosts read the trigger again before
    any exit that would ask the responder to retry or call the outcome
    unknown (`ErrBusy`, `ErrUnknownOutcome`), and whenever a lookup
    confirms a closure they return `ErrRequestClosed` directly. The app
    host maps it to a definite refusal on every answer surface: its
    `/api/` routes answer 409 with the error class `request_closed`, its
    request page says the request is closed (how an expiry is worded is
    the page's), and a bundle renderer's answer call returns
    `ErrRequestClosed` itself, never an untyped failure. **A closed
    request stays readable.** `Workspace.Request` reads a request whose
    run is a closure as closed, not as an error and not as answered:
    `RequestStatus` gains `ClosedBy` (the closure's run) and
    `ClosedReason` (its cause, once the closure has ended), with
    `AnsweredBy` empty and `Answerable` false. The request page and a
    renderer show it as closed, whether the closure came before they
    read it or after. The classification is one function,
    `agent.RequestState(ctx, reader, req)`, over a `store.Reader`, with
    four results: `open` (no run for its ID); `answered` (a run of the
    request's handler, the answer's run); `closed` (a closure, its run
    and, once ended, its cause); and `taken` (a run of another type was
    made under its ID, as `Submission.TriggerID` allows: not open, not
    answerable, and never reported as answered or closed). A run is
    `closed` only by item 10's test (agent type and trigger kind
    `ClosureType`, and a strict `RequestClosure` payload naming its own
    trigger ID); a run that names the type but fails the test, such as
    a terminal run of a retired type with that name, is `taken`; `Workspace.Request` uses it, and so can a bundle
    renderer, which holds a reader (`RendererEnv.Store`) but not the
    workspace. **The app host's open-request index drops a closed
    request without a restart.** A closure runs no activation, so the
    index (ADR 0032 item 19) also drops an entry whenever a read finds a
    run for its trigger (`Request`, `Accept`, `Respond`), and
    `Workspace.OpenRequests` checks each entry it returns with
    `RunByTrigger`, dropping those taken, answered or closed, a pending
    closure included. It refills the page: it reads on past dropped
    entries until the page is full or it has checked four times the
    page's size (a zero limit keeps its meaning, every remaining open
    request, with no bound on the entries checked), and its cursor is the last entry it checked, not the
    last it returned, so a page may come back short, or empty, with more
    to follow; the app host's pages page by that cursor, never by the
    last request shown. The index's `total` counts entries not yet
    checked, so it is an estimate that may include requests closed
    since: the home page shows it as "about N waiting", and the API
    documents it so. `GET /api/requests` gains `next`, that cursor,
    to pass as `after` (an additive field, as `/api/runs` has); a caller
    that derived `after` from the last request returned must move to
    `next`, since a page can now be empty with `more` true, and the
    release notes say so (pre-v1, ADR 0023). A run that asks still
    finishes; the expiry is never written to it.
15. **No host here sets a deadline yet.** The standalone host and the app
    host pass no policy, so their requests have none, as before. A host
    with nobody to answer passes one; "headless" is that policy, not a
    separate declaration.

### Amendments

- **ADR 0003, item 10:** a run's ending may be committed by
  `EndCancelled`, which claims and releases like an activation but runs
  no step (item 10).
- **ADR 0004, items 2, 3 and 5:** a run's record may end with no
  `run_started` (item 12); a `request_opened` entry's request may carry
  `reason` and `expires_at`; the checkpoint's request summaries gain
  both (items 2, 4 and 6); `EndCancelled` folds the tail as recovery
  does, without the type (item 10).
- **ADR 0011:** a manifest lists `request_reasons` and each request
  kind's `expiry_seconds` (items 1 and 3); type names and trigger kinds
  beginning `maestro-agents.` are reserved (item 9).
- **ADR 0016, items 1 to 3:** `EndCancelled`'s entries are emitted only
  through the sink its caller passes (item 11).
- **ADR 0024, item 6:** a fourth cancellation cause, `expired` (item 7).
  **Item 11:** headless is a deadline policy, not a declaration, and a
  run in such a host does not end in a special way; the in-run wait is
  #71 (item 15). **Item 18:** #34 is built as decided here.
- **ADR 0026:** the authorizer's `Call` carries `AgentType` and
  `TriggerKind` for `CreateRun` (item 8). No new route.
- **ADR 0032, items 19 to 22:** `Workspace.Accept` refuses a closed
  request with `ErrRequestClosed`, `Workspace.Request` reads it as
  closed, and the app's answer surfaces map it (item 14).
- **ADR 0021 item 2 / ADR 0030 item 14:** `Respond` reports a closure
  with `ErrRequestClosed` (item 14).
- **ADR 0027:** migration 000003, whose down migration refuses while
  an `expired` cancel request exists (item 7); the rollout order
  (item 13).
- **ADR 0030, items 4, 7 and 15 to 17:** reasons, deadlines and the
  status's new fields (items 1 to 6); a request whose handler run is an
  expiry is closed (item 14).

## Consequences

- Morris writes a deadline policy for system-principal runs and none for
  group runs, lists open requests with their deadlines, shows a
  notice from `reason` and the manifest's description, expires with
  `EndCancelled` after writing its own closure run (cause `expired`, or
  `operator` for an admin's Cancel), sweeps unfinished closures, and
  tells an expiry from a cancel by the outcome's reason.
- A release with this opens its notes with "Database migration
  required" (`SchemaVersion` 3).
- Existing agents and manifests are unchanged: reasons and periods are
  optional, and the manifest omits them when empty. A type declaring a
  trigger kind beginning `maestro-agents.` no longer registers.
- A rolling upgrade follows item 13's order.
- A host that never expires requests sees no change.

## Rejected alternatives

- **The runtime enforcing deadlines.** Nothing runs for an open request,
  so the runtime could only check one at an activation that an
  unanswered request never gets.
- **Writing the expiry onto the run that asked.** That run has finished;
  a second outcome would contradict ADR 0003's one ending per run.
- **A deadline from the store's clock** (`Entry.At` plus a recorded
  period). The checkpoint that covers a request is often built in the
  request's own commit, before the store stamps the entry, so its
  summary could not carry the deadline, and a status would need a
  second read per request to compute it. A coarse deadline from the
  worker's clock costs only its skew.
- **A trigger kind `expired` without a prefix.** Trigger kinds and type
  names are open, so an existing type could use one; the reserved prefix
  and the upgrade check (item 9) close that.
- **A worker recording the cause, or finishing a closure.** Workers may
  hold only the activation's permissions (Morris's may read cancel
  requests, not record them), and recognizing a closure from a worker
  would need the asking run's record, unbounded over the wire. The
  closure names a type no worker has, and its cause is in its payload
  from its creation.
- **The handler as the closure run's type.** Workers would then claim
  it, and telling it from an answer's run would need a lookup.
- **Cancelling the run that asked.** It is terminal, so the store
  ignores the request, and the request stays open.
- **A down migration that drops or rewrites `expired` causes.** It
  would lose what the record says happened.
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
  [0011](0011-manifests.md), [0016](0016-telemetry-logging-and-credentials.md),
  [0032](0032-the-app-host-and-bundles.md), [0026](0026-the-store-wire-form.md),
  [0021](0021-review-writes-approval-and-export.md), [0024](0024-the-external-contract.md) items
  6, 11 and 18, [0027](0027-the-postgres-store.md),
  [0030](0030-requests-responses-and-display-blocks.md)
- Issues [#34](https://github.com/SnapdragonPartners/maestro-agents/issues/34),
  [#63](https://github.com/SnapdragonPartners/maestro-agents/issues/63),
  [#71](https://github.com/SnapdragonPartners/maestro-agents/issues/71),
  [#33](https://github.com/SnapdragonPartners/maestro-agents/issues/33)
- Morris ADR 0069 and its amendments of 2026-12-04 and 2026-12-16, and
  the one in progress on hosts with nobody to answer
