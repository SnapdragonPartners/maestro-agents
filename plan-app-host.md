# Plan: #32 PR A, bundles and the multi-agent app host (ADR 0032)

Review-only file: deleted before push. Branch `feat/app-host`, the first
of two PRs for #32 under one ADR, [ADR 0032](docs/adr/0032-the-app-host-and-bundles.md)
(Proposed, in this commit). **PR A** (this plan): the `bundle` package,
the multi-agent host in `standalone`, the workspace configuration and
layout, the Outputs copy. **PR B** (next, own plan): the `apphost`
package (HTTP server, sessions, request checks, setup, generic pages,
renderer mount) and the app process contract's entry point.

The ADR carries the decisions; this file carries how PR A builds them
and what it tests. Please review both: the ADR for design defects and
gaps (it amends ADRs 0024, 0028, 0031 and, with PR B, 0022 items 5 and
6: the inventory is at the top of its Context), the plan for whether
it builds the ADR and tests it adequately.

## Prerequisites already on main

- ADR 0031 (PR #57, 5684b66): input references, `ActivationInput.Inputs`,
  the standalone host's `folder` and `one_shot` sources.
- ADR 0030 (PR #55): requests, `Host.Respond`, `agent.FindRequest`.
- ADR 0021/0022: `Host.Submit`, `Host.Watch`, per-instance locks.

## Steps

### 1. Carried P3s from PR #57 (buggrit pass 6, deferred to this PR)

1. `agent/input.go` `storeInputs.Open`: a key that is not `sha256:<hex>`
   wraps `ErrInvalidInput` (a malformed reference, ADR 0031 item 4), not
   `ErrInputNotFound`. Update `StoreInputSource`'s doc and the
   "malformed key" test.
2. `docs/contract.md` Inputs section: list `ErrNoInput` among the run's
   failures.
3. `agent/env.go`: `Env`'s type doc mentions `OpenInput` (inputs are
   read by reference, never a host path).

### 2. `bundle` package (ADR 0032 items 1 to 3)

- `bundle/bundle.go`: `Bundle{Name, Version, Agents []Agent, Handlers
  []agent.Definition}`, `Agent{Type agent.Definition, Title string,
  Config json.RawMessage}`, `(*Bundle).Check() error` (every problem
  joined), `Register(reg *agent.Registry, bundles ...Bundle) error`.
- Imports `agent`, `encoding/json`, stdlib. No `standalone`, no
  `net/http` yet (PR B adds `Renderer` and `RendererEnv`).
- `ValidFolderName(string) error`, exported from `bundle` because a
  bundle's `Title` must pass it and the host checks `display_name` with
  the same function (ADR 0032 item 7's rule).
- `Title` and `Config` are optional: only a non-empty title and a
  non-nil config are checked (Codex round 1, P2).
- Tests: registration with both omitted; name syntax (empty, 33 bytes, uppercase, leading digit, `_`),
  empty version, no agents, nil type, a type twice in one bundle (agent
  and handler both), non-JSON config, bad titles (each forbidden
  character, leading dot/space, trailing dot/space, 101 bytes, invalid
  UTF-8, control char); `Register` across two bundles sharing a bundle
  name or a type name; success registers every type.

### 3. Core refactor in `standalone` (ADR 0032 item 4)

Today `host` reads `cfg *Config` for the agent type, namespace,
principal, budgets, instance config and trigger. Split it:

- `settings` (unexported): what both hosts share: logger, store, client,
  controller, credentials, principal, owner, max input, concurrency,
  heartbeat, clock, submitted set.
- `agentConf` (unexported): one configured agent: `name` (`""` for ADR
  0017's host), `agentType`, `namespace`, `config`, `budgets`,
  `trigger` (folder dir resolved), `outputs` (`""` for none),
  `displayName`.
- `host.agentOf(instance) (*agentConf, bool)`: ADR 0017's host returns
  its one agent for every instance (today's behavior: `Submit` takes any
  caller instance); the app host splits the instance at its first `.`
  and looks up the name (ADR 0032 item 8).
- `host.serves(run)` becomes per run: `agentOf(run.Instance)` found and
  `run.AgentType` is the agent's type or a handler. Replaces
  `serves(agentType)` in `dispatch`, `drain` and `existingRun`.
- `activate` takes the agent from `agentOf`; namespace, config, budgets
  and input sources come from it; a handler run keeps `null` config and
  default budgets (unchanged).
- `inputSources(run)`: ADR 0017's host unchanged (both sources for file
  runs). The app host keeps the trigger-kind gate: only a run of kind
  `folder` gets a source, only `folder`, rooted at the run's agent's
  inbox `os.Root`; `fileIdentity` compares the instance against the
  agent's prefix + `sha256-` + digest. Submitted and response runs get
  none (Codex round 1, P1; test: a submission whose payload carries a
  `folder` input fails its start with `config_error`, check
  `input_sources`).
- Payloads: the app host's file runs carry `{"input": {...}}` only, no
  `FileTrigger` fields (Codex round 1, P1; ADR item 9). `hashInput`
  takes a payload mode; ADR 0017's host keeps both forms.
- Admission (one rule, rounds 1 to 3): an `admission` (a
  buffered-channel semaphore of `concurrency`) in the core, nil for ADR
  0017's host (unchanged behavior there). `activate` takes no slot.
  Every app-host operation that may activate takes the instance lock,
  then a slot, at its start and holds both to its end: the watch's
  `dispatch` (`tryLock`, then a non-blocking slot; neither → skip),
  `submit` (lock, then a blocking slot, before `existingRun`, `drain` or
  `makeRun`), and `respond`'s `answered` path (lock, then a blocking
  slot, before `existingRun`, which may drain the handler's run). A
  ctx ending during the slot wait returns its error with nothing made.
  Tests: `concurrency: 1` with a watched activation blocked in a test
  state: a `Respond` on another instance waits until it returns; a
  repeated `Respond` for an answered request whose handler run is
  runnable waits too; a cancelled `Submit` without a `TriggerID` makes
  no run.
- The watch generalizes to a list of scanners, one per agent with a
  folder trigger, each with its agent, pattern and settle time; one
  dispatch loop, ticking at the smallest poll interval. `makeFileRun`
  takes the agent (instance `prefix + "sha256-" + hex`, trigger ID
  unchanged).
- `hashInput` gains the agent's source/prefix rather than the
  `noFollow` boolean deciding the source.
- The trigger source and publication sink stay unexported (ADR 0032
  item 4); the "trigger source" here is concretely the scanner list
  plus the one-shot path, not a new interface, unless the refactor
  shows one is clearer. (No reviewer objection in round 1: plain
  structs, an interface only if the refactor shows one is clearer.)

Invariant: every existing `standalone` test passes unchanged; no
identity, payload, log line or exit code of ADR 0017's host changes.

### 4. Workspace configuration (ADR 0032 items 5 to 7)

- `standalone/workspace_config.go`:
  ```go
  type SharedConfig struct { Model, Log, Credentials, Principal,
      Telemetry, Concurrency, MaxInputBytes } // Config's, less Store (round 4)
  type WorkspaceConfig struct {
      SharedConfig
      Agents map[string]AgentConfig `json:"agents"`
  }
  type AgentConfig struct {
      AgentType   string          `json:"agent_type"`
      DisplayName string          `json:"display_name,omitempty"`
      Namespace   string          `json:"namespace,omitempty"`
      Trigger     AgentTrigger    `json:"trigger,omitzero"`
      Config      json.RawMessage `json:"config,omitempty"`
      Budgets     BudgetsConfig   `json:"budgets,omitzero"`
      Environment json.RawMessage `json:"environment,omitempty"` // reserved (#56): any value refused
  }
  type AgentTrigger struct { Kind, Pattern string; PollInterval Duration } // no dir
  ```
  `Config` is left exactly as it is (its fields stay flat, so no
  public-API change for ADR 0017's host); `SharedConfig` duplicates the
  shared fields' declarations, and the shared checks become functions
  over the field values, called from both `Validate`s. (Embedding
  `SharedConfig` into `Config` would change `Config`'s Go literal
  syntax for callers; `strictjson` supports either.)
- `ParseWorkspaceConfig(data []byte)`: strict decode (a `store` key is
  unknown and so refused); no path resolution (the bytes do not know the
  workspace). `Validate` refuses a relative `credentials.file` and a
  telemetry sink other than `none` or `store` (round 4). The store is
  always the file store at `<dir>/.maestro-agents/store`.
  `OpenWorkspace` refuses a `credentials.file` that, with
  `filepath.EvalSymlinks` on it and the workspace, lies inside the
  workspace (Codex round 1, P1; a path check is enough under the
  threat model, round 4; tests: relative, inside directly, inside
  through a symlinked parent, outside).
- Namespaces may not start with `maestro-agents.` (the host's). Reserved `environment` refused at decode
  time with "agents.<name>.environment is reserved for execution
  environments (#56)".
- `(*WorkspaceConfig).Validate(*AppProgram)`: builds the registry from
  the bundles (`bundle.Register` into a fresh registry; `Bundle.Check`
  first), then per agent ADR 0017 item 7's checks via
  `Registry.CheckStart` (trigger kind `folder`, config default from the
  bundle, budgets), names, namespaces unique and `CheckNamespace`,
  display names (`bundle.ValidFolderName`, defaults, `EqualFold`
  uniqueness), the agent type is an `Agents` type (not a handler),
  handlers as `validateSubmitted` (generalized), request handlers across
  bundles (`validateHandlers` generalized), model route required if any
  configured or handler type has a model state, and the shared checks.
  Every problem named by its path.
- Tests (table): each check above, both the error text's path and that
  every problem is reported at once; reserved key; repeated agent key;
  unknown key in an agent entry; `trigger.dir` refused; defaults
  (namespace = name, display name = title then name, config = bundle
  default then null); `store` and `telemetry.sink: jsonl` refused; a default config that fails the
  type's schema is reported against `agents.<n>.config`.

### 4a. Agent bindings (ADR 0032 item 8; Codex round 1, P1 x2)

- `standalone/bindings.go`: record `{"store_id": "<32 hex>", "agents":
  {"<name>": {"namespace", "agent_type", "display_name"}}}`, object `bindings` in
  namespace `maestro-agents.host`, written on instance
  `maestro-agents-host` by claim → `Commit` (`put_json` with the
  version read, so a racing writer conflicts) → release, at
  `OpenWorkspace` after the store opens and before anything runs.
  Read with `Reader.Object`.
- Check: every configured agent whose binding exists must match it
  (namespace, type, display name); a configured namespace, or display
  name ignoring case, bound to another name is refused; every conflict
  named (`agents.intake: namespace "x" is bound to agent "old"`). New
  agents are added; nothing is removed (round 2, P1: folders bound).
- Newness (rounds 2 and 3, P1): judged after `filestore.Open`, under
  its lock, with a new `(*filestore.Store).Empty(ctx) (bool, error)`
  (storecore: no run, object, artifact or trigger record; the lock,
  format markers, journal and instance ownership records excluded, so
  a crash after claiming `maestro-agents-host` and before committing
  is still new, round 4, P1). No bindings record + not empty → refused
  ("this store has no app-host bindings; another host wrote it").
  Tests: an interrupted first open (store opened and closed, no
  bindings) is still new; one interrupted after the claim (test hook
  between claim and commit) is still new; a store with one object and
  no bindings refused; `Empty` in filestore's own tests (fresh, after
  each record kind, after a claim alone, after the links marker).
- Empty Inbox on first binding (round 4, P1): an agent being added to
  the bindings must have an `Inbox` with no entry but dotfiles (if it
  exists); else refused, naming the folder. Tests: a replaced store
  with a populated Inbox refused; dotfile-only Inbox accepted; an
  already-bound agent with files in its Inbox opens.
- Retired folders by identity (round 3, P1): for each display name
  bound to another agent name, if `W.Lstat(name)` exists and is
  `SameFile` with a configured agent's folder → refused. Test via the
  injected `sameFile` hook (normalization-equal names).
- The host instance is never claimable by the scheduler (it never has a
  run) and `Workspace.Submit` refuses it (no agent prefix).
- Tests: first open writes it; reopen with the same config is a no-op
  commit-free read; an ADR 0017 store (unbound, non-empty) refused;
  swapped display names refused; a removed agent's display name reused
  by a new name refused (also with different case); changed namespace refused; changed type refused;
  removed agent's namespace reused by a new name refused; removed and
  re-added with the same binding accepted;
  the store identity is stable across reopen (file store).
- `Respond` check (ADR item 10): `respond` reads the request's run
  (`req.Run`) and refuses with `ErrInvalid` if `serves(run)` is false
  before `answered`/`submit`. Test: a request opened by a run whose
  agent type the configuration no longer serves is refused, and no run
  is made.

### 5. `OpenWorkspace` and `Workspace` (ADR 0032 items 4, 7 to 10)

- `AppProgram{Name, Version, Bundles, Providers, Policy, Redactor}`
  plus the unexported test hooks `Program` has (getenv, goos,
  heartbeat). `Program`'s provider helpers become functions over the
  providers map, shared.
- `OpenWorkspace(ctx, p, dir, stderr)`: `dir` absolute-ized; read
  `<dir>/.maestro-agents/config.json` with `readBounded` (missing file
  → `ErrNotConfigured`; other read errors returned); parse, validate,
  resolve paths; create each agent's `<display>/Inbox` and `Outputs`
  (0700, `os.Mkdir` per level; `Lstat` refuses a non-directory or
  symlink at either level); refuse two agents' folders that are
  `os.SameFile`; sync each created directory and its parent (round 2,
  P1). Under the threat model (round 4: one OS user, no defence
  against that user's concurrent swaps), the workspace folder `W` is
  one `os.Root`, opened by path (the operator named it); every file
  operation goes through it, so nothing escapes the workspace. At open
  each directory the host uses (agent folder, `Inbox`, `Outputs`,
  `.maestro-agents`, the ledger directory) is checked with `W.Lstat`:
  a directory, not a link; `Inbox` and `Outputs` must not be
  `SameFile`. Every scan, input open, Outputs write and ledger write
  opens its final component through `W` with `O_NOFOLLOW|O_NONBLOCK`
  and a regular-file and `SameFile` check on the descriptor (an
  unexported root-relative helper beside `openRegular`). The
  per-level `openVerifiedDir` machinery of rounds 2 and 3 is dropped.
  `config.json` is read through `W` the same way.
  Probe hard links in each `Outputs/`; then `setup` (store, sink,
  controller), the bindings (4a) and the ledger root
  `.maestro-agents/outputs/<store id>/` (created and synced with its
  parents before use).
- `OpenWorkspaceConfig(ctx, p, dir, cfg, stderr)`: opens from a parsed
  configuration (PR B's setup opens the candidate, holding the store's
  lock and writing bindings, before publishing it, ADR item 15);
  `OpenWorkspace` reads the file and calls it.
- Tests: at open, `Inbox` a link (to `Outputs`, to outside), the agent
  folder a link, `Outputs` a link: each refused; a link to outside the
  workspace swapped in after open is not followed out of it (the
  `os.Root`); a file in `Inbox` that is a link is skipped; the
  `Inbox`/`Outputs` `SameFile` check unit-tested via the hook.
- `Workspace.Run(ctx) (int, error)`: the multi-scanner watch until ctx
  ends; `ErrWatching` for a second concurrent `Run` (as `Host.Watch`).
- `Workspace.Submit`, `Workspace.Respond`: the existing `submit` and
  `respond`, with `Submit` refusing an instance whose prefix names no
  agent (`ErrInvalid`) and `Respond` checking `serves(requesting run)`.
  Admission (round 2, P1): `submit` takes the instance lock, then the
  slot, before `existingRun`/`drain`/`makeRun`, and holds the slot to
  the end; a ctx ending during the slot wait returns its error with no
  run made. Test: with the slot held, a cancelled `Submit` without a
  `TriggerID` makes no run (the store's `Runs(instance)` stays empty).
- `Workspace.Agents()`: `[]AgentInfo{Name, DisplayName, AgentType,
  Bundle, Namespace}` sorted by name (PR B's agents page).
- `Workspace.Store()`, `Close()`.
- Doc: `standalone/doc.go` gains the app host paragraph.

### 6. Outputs copy (ADR 0032 item 11)

- `standalone/outputs.go`: `outputSink` with the agents' `Outputs`
  directories and a `ledger`: files under the ledger directory,
  `pending/<run>` (content: the instance) and `copied/<run>`, each
  written by one helper, `atomicWrite(name, data)`: temp file in the
  same directory, write, fsync, rename into place, fsync the directory
  (round 3, P1). A pending entry that does not decode (it
  cannot, given the helper, but a foreign file might) is logged and
  left.
- `pending`: recorded in `makeRun` before `CreateRun`, under the
  instance's lock (round 2, P1: the watch's `scanOnce` now takes the
  instance lock around `makeFileRun` too, with `tryLock`, skipping a
  held instance until the next scan), and not if `copied/<run>` exists
  (round 2, P2). The core calls a sink hook, nil for ADR 0017's host.
- `copyRun(ctx, run)`: for a terminal run with no copied entry:
  `agent.Status` for the artifacts; for each, in record order, map the name (leading `.`
  → `_`; over 180 bytes: keep `filepath.Ext` if ≤ 16 bytes, cut the
  stem at a UTF-8 boundary to 160), `OpenArtifact`, stream into
  `.tmp-<random>` in `Outputs/` (owner-only) while hashing, fsync,
  `Link` to the first free of `name`, `stem (<12 hex>)ext`, then
  `stem (<12 hex>-<n>)ext` for n = 2 … 999999 (round 3, P2), an
  existing name with equal size and SHA-256 counted as copied (and
  fsynced, round 4, P2) unless an earlier publication of this run took
  that destination in this pass (round 4, P2: a taken set per copy, so
  `.report` and `_report` with identical bytes land in two files),
  remove the temp file; then fsync `Outputs/`, then create `copied/<run>` and
  fsync the ledger directory, then remove `pending/<run>`.
- Sweep: at start-up and on every watch tick, list `pending/`; for each
  entry: `copied/<run>` exists → delete pending (round 2, P2); the store
  says `ErrNotFound` → `tryLock` the entry's instance; held → leave it
  for the next tick; got it → re-read the run, still absent → delete
  the entry, unlock (round 2, P1); terminal → `copyRun`; else leave
  it. After each activation (watch, `submit`, `drain`) → `copyRun` for
  that run while the instance lock is still held (the watch copies in
  the activation's goroutine before sending its result). `copyRun`
  requires the instance lock (the sweep takes it with `tryLock`, skipping
  a held instance until the next tick) and rechecks `copied/<run>` under
  it (round 3, P2).
- A store without `store.ArtifactOpener` is refused at `OpenWorkspace`
  (the reference stores have it after step 7).
- Hard-link probe in each `Outputs/` at open: create a temp file, link
  it, remove both; failure refuses the open naming the folder (Codex
  round 1, P2).
- Tests: one and several publications; streaming (a store wrapper that
  fails if `Artifact` is called); collisions (`a (<12hex>).csv`,
  `README (<12hex>)`, `archive.tar (<12hex>).gz`, the `-2` counter when
  the digest name is taken by other bytes, and all three of name,
  digest name and `-2` occupied → `-3`); 1024 publications whose
  long names all truncate alike all land; a sweep racing a `Submit`
  paused between the pending write and `CreateRun` (test hook) keeps the
  entry; pending beside copied is deleted; identical existing file counted as copied;
  `.report` and `_report` with identical bytes → two files, and a
  retried copy of that run makes no third;
  leading-dot name lands as `_name`; a 255-byte name with the longest
  fallback fits; a sweep and a completion copy of one run never both
  write (the run's output moved after the first copy stays moved); copied entry stops a second copy; deleted output not recopied
  after reopen; crash after commit, before copy (pending, no copied) is
  copied at start-up even with the input removed from the inbox; a
  submission's publication copied; a failing open leaves no copied
  entry and no visible partial file, and is retried at the next tick;
  file store replaced by a new one (new store id) does not
  inherit the ledger; handler-run publications land in the requesting
  agent's Outputs; link probe failure (an injected link function).

### 7. Streaming artifacts in the reference stores (ADR 0032 item 12)

- `internal/storecore`: `OpenArtifact(ctx, instance, digest)` for both
  backends: the file store opens `artifacts/<digest>` and wraps it in
  `internal/digestio` against the metadata (so a corrupted file fails
  rather than reaching EOF, ADR 0028's contract); the memory store
  returns a reader over its bytes. Same instance-link rule as
  `Artifact` (`ErrNotFound` for an unlinked digest).
- `memstore`/`filestore` expose it, so both satisfy
  `store.ArtifactOpener`; `storetest`'s existing opener tests (run for
  pgstore and the wire client) now run for them too. Check that
  `storehttp`'s handler then streams downloads from them (it already
  prefers an opener).
- Tests: `storetest` coverage; a file store artifact truncated on disk
  fails the read, not EOF.

### 8. End-to-end tests (`standalone/workspace_test.go`)

With test agent types in two test bundles (one agent type with a
request kind and a handler; one plain), over the file store:

- two agents, one file each → runs `<a>.sha256-…` and `<b>.sha256-…`,
  each with its namespace and config, and their publications in their
  own `Outputs/`;
- one agent type configured as two agents → the same bytes in both
  inboxes are two runs in two namespaces;
- a request answered with `Workspace.Respond` → handler run on the
  instance, under the agent's namespace; its publication in that agent's
  Outputs;
- restart (file store): a runnable run of agent `a` resumes under `a`'s
  config; a run of an agent removed from the configuration is left
  alone and logged once; a run whose agent's type changed is left alone;
- a `sha256-…` (ADR 0017) run in the store is left alone;
- the `folder` source refuses a reference whose digest is another
  agent's prefix or unprefixed (unit test on the source);
- `Submit` to an instance with an unknown prefix → `ErrInvalid`;
- `ErrNotConfigured`; folders created owner-only; a symlinked `Inbox`
  refused; two display names that resolve to one folder refused
  (needs a case- or normalization-insensitive volume, which CI's Linux
  lacks: tested through an injected `sameFile` hook);
- concurrency 1 across agents: never two activations at once;
- shutdown: SIGINT-equivalent ctx cancel mid-activation → exit 1, run
  runnable.

### 9. Docs

- `docs/contract.md` sections 5 and 6: section 5 built (the `bundle`
  package as built; renderer still planned, PR B); section 6 gains the
  configuration and layout (PR A built; process contract planned, PR B).
- `docs/adr/README.md`: index row for 0032; status lines of 0024, 0028,
  0031 gain "amended by ADR-0032" (0022's waits for PR B).
- `docs/contract.md`: the app host's payload has no `FileTrigger`
  fields; agents must read inputs with `Env.OpenInput` to run there.
- ADR 0024: an "As built (#32 PR A)" note under items 14 and 16 (it is
  Proposed, as the existing As-built notes under item 17).
- CLAUDE.md: current state, the load-bearing decision for ADR 0032,
  directory layout (`bundle/`), "Next are".
- `docs/MVP.md` if it lists the app host.

## Consumer impact

- Agent modules: may export a `bundle.Bundle` (morris-agents, after a
  release); nothing breaks.
- Hosts on `standalone`: no change to `Program`, `Config`, `Host` or any
  identity.
- Stores: memory and file stores gain `OpenArtifact` (additive).
- The addepar renderer (PR B era) must expect `<agent>.sha256-<hex>`
  instances.

## Not in PR A

The HTTP server, sessions, setup, pages, renderer field and mount, the
process contract and its entry point (PR B); schedules (#33); headless
and the in-run wait (#34); execution environments (#56, only the key
reserved); Keychain; Poppler; Windows support for the app host (the
file store does not lock there, ADR 0017 item 9, so `OpenWorkspace`
refuses Windows, as `addepar serve` did).

## Verification planned

`make lint`, `make test` with `MAESTRO_AGENTS_POSTGRES_DSN` set (the
pgstore and storetest runs cover the opener changes),
`make test-integration`, `make vuln`.

## Round 1 dispositions (Codex on c4692ae)

All fixed in the ADR and this plan; no pushback.

| # | Finding | Resolution |
|---|---|---|
| 1 | P1 reserve namespaces across restarts | Bindings record in the store, add-only; reassignment refused (ADR item 8, plan 4a) |
| 2 | P1 respond to a run the host no longer serves | Bindings refuse a type change under a name; `Respond` also checks `serves(requesting run)` (ADR item 10, plan 4a) |
| 3 | P1 absolute paths in app-host payloads | App-host payloads carry `input` only (ADR item 9, amends ADR 0031 item 8 for the app host) |
| 4 | P1 folder source only for watch-made runs | Trigger-kind gate kept, with a test (plan step 3) |
| 5 | P1 activation cap across submissions | One admission for every app-host activation path (ADR item 4, plan step 3) |
| 6 | P1 Outputs recovery independent of scans | Pending ledger written before `CreateRun`, swept at start-up and every tick, hooks on every activation path (ADR item 11, plan step 6) |
| 7 | P1 markers scoped to the store | Ledger under the store identity (memory store dropped in round 4) |
| 8 | P1 durability of links before the marker | fsync `Outputs/`, then the copied entry and its directory |
| 9 | P1 I/O rooted after validation | `os.Root` handles for agent folders and `.maestro-agents/` (ADR item 9, plan step 5) |
| 10 | P1 failed setup retryable (PR B) | Validate before writing; config linked into place exclusively (ADR item 15) |
| 11 | P1 secrets outside the workspace | `credentials.file` absolute and outside the workspace, enforced (ADR item 5, plan step 4) |
| 12 | P2 visible, bounded filename mapping | Leading `.` → `_`, 200-byte cap leaving suffix room, nothing skipped (ADR item 11) |
| 13 | P2 hard-link support on the volume | Probe at open, actionable refusal (ADR item 11) |
| 14 | P2 optional title and default config | Explicitly optional, checked only when given (ADR item 1, plan step 2) |

## Round 2 dispositions (Codex on 2f4c9d4)

Round 1 #2, #3, #4, #5, #7, #11, #12, #13, #14: resolved per Codex.
Round 1 #1, #6, #8, #9, #10 reopened in round 2 as the findings below.
All fixed; no pushback.

| # | Finding | Resolution |
|---|---|---|
| 1 | P1 existing unbound stores | A store without bindings accepted only if new (file store dir absent or empty before open; memory store); otherwise refused (ADR item 8, plan 4a) |
| 2 | P1 folders reassigned on reopen | Display name joins the binding; swapping or reusing a bound one refused (ADR item 8) |
| 3 | P1 rooting in Inbox and Outputs | Separate handles for Inbox, Outputs, ledger, each `Lstat`-then-open-then-`SameFile`; Inbox ≠ Outputs; sibling-link test (ADR item 9, plan 5) |
| 4 | P1 pending cleanup vs run creation | Pending and `CreateRun` under the instance lock (the watch's too); orphan delete only holding the lock, re-reading first (ADR item 11, plan 6) |
| 5 | P1 new directories durable | Created directories synced with their parents before use |
| 6 | P1 admission cancel hides a run | Lock, then slot, before making the run; a cancelled wait makes nothing (ADR item 4, plan 5) |
| 7 | P1 setup when open fails (PR B) | Open's checks run on the candidate first (`prepareWorkspace`); a failed open removes only the config this attempt linked (ADR item 15) |
| 8 | P1 setup races on the key (PR B) | A secrets file per attempt, created exclusively; the loser removes its own (ADR items 15, 17) |
| 9 | P2 collision suffixes exhaust | Digest suffixes (12 hex, then 64), stem capped at 160 bytes; no counter (ADR item 11) |
| 10 | P2 stale pending beside copied | Copied is authoritative; pending not recorded and deleted when copied exists |

## Round 3 dispositions (Codex on 4f72a3f)

Class named (CLAUDE.md, *A repeated finding is a class*): **filesystem
identity and atomicity at the workspace boundary** (round 1 #8, #9;
round 2 #3, #5; round 3 #1, #3, #5). Fixed at three choke points, each
with tests: `openVerifiedDir` (every directory, relative to a verified
parent), `atomicWrite` (every ledger record), and `filestore.Store.Empty`
judged under the store's lock (freshness). **Please enumerate every
filesystem input at this boundary (each directory and file the app host
opens, creates, renames, links or deletes, and every check against a
name) and treat any not routed through those choke points as
blocking.**

| # | Finding | Resolution |
|---|---|---|
| 1 | P1 freshness under the store lock | `filestore.Store.Empty` after `Open`, under its lock; init metadata excluded; interrupted first open still new (ADR item 8, plan 4a) |
| 2 | P1 retired folders by identity | `SameFile` against every display name bound to another agent, removed ones included (ADR item 8) |
| 3 | P1 directories relative to verified parents | `openVerifiedDir` from `W` down, every level (ADR item 9, plan 5) |
| 4 | P1 one admission rule | Lock then slot at each operation's start, `activate` takes none; `answered` path included; tests (ADR item 4, plan 3) |
| 5 | P1 atomic pending entries | `atomicWrite` (temp, fsync, rename, fsync dir) for every ledger record (ADR item 11, plan 6) |
| 6 | P1 setup publishes after open (PR B) | Open from the candidate (`OpenWorkspaceConfig`), holding the store lock, then link the config; no rollback (ADR item 15) |
| 7 | P2 fallback beyond the digest name | `stem (<12hex>-<n>)ext`, n up to 999999 (ADR item 11) |
| 8 | P2 serialize copies of one run | `copyRun` under the instance lock, rechecking `copied` (ADR item 11, plan 6) |

## Round 4 dispositions (Codex on c7af533)

Escalated to the human operator, who approved: (1) a threat model in
the ADR (one OS user's workspace, `.maestro-agents/` owner-only; links
and wrong file types refused at open and on every file read or
written; no file I/O escapes the workspace (`os.Root`); no defence
against that same user swapping folders while the host runs, since the
file store works by path anyway), which replaces round 2 and 3's
per-level directory handles; (2) configuration narrowed to the agreed
design: the store is always the file store at `.maestro-agents/store`,
telemetry `none` or `store`; (3) the real defects below fixed; then
implementation without a fifth plan round, the code reviews catching
what remains. Rounds 2 and 3's items 3 (per-level handles) are
superseded by the threat model.

| # | Finding | Resolution |
|---|---|---|
| 1 | P1 crash between host claim and bindings commit | Ownership records excluded from `Empty`; test hook between claim and commit (ADR item 8, plan 4a) |
| 2 | P1 config and store/telemetry paths by pathname | `config.json` read through the workspace `os.Root`; store and telemetry paths no longer configurable (ADR items 5 and 9, threat model) |
| 3 | P1 memory store / replaced store loses folder bindings | Memory store dropped; an agent getting its first binding needs an empty `Inbox` (ADR item 8, plan 4a) |
| 4 | P1 credential containment by identity | Path check kept, scoped by the threat model (same user, no concurrent swaps) (ADR item 5) |
| 5 | P1 setup secret location verified, cleaned up (PR B) | Secrets directory checked before writing; attempt's file removed on any pre-publication failure (ADR item 15) |
| 6 | P1 setup fsync ordering (PR B) | Secret and its directory synced before the open and publication; config temp synced, linked, directory synced (ADR item 15) |
| 7 | P2 distinct publications sharing one output | Record order, per-copy taken set: a destination an earlier publication of the run took is taken whatever its bytes (ADR item 11, plan 6) |
| 8 | P2 existing matching file not synced | Synced before the copied entry (ADR item 11, plan 6) |
