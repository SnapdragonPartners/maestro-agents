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
- Tests: name syntax (empty, 33 bytes, uppercase, leading digit, `_`),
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
  runs); the app host passes only `folder`, rooted at the run's agent's
  inbox, and `fileIdentity` compares the instance against the agent's
  prefix + `sha256-` + digest.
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
  shows one is clearer. **Question for review:** is an interface worth
  it now, or is "unexported until a second implementation" better
  served by plain structs?

Invariant: every existing `standalone` test passes unchanged; no
identity, payload, log line or exit code of ADR 0017's host changes.

### 4. Workspace configuration (ADR 0032 items 5 to 7)

- `standalone/workspace_config.go`:
  ```go
  type SharedConfig struct { Model, Log, Store, Credentials, Principal,
      Telemetry, Concurrency, MaxInputBytes } // the fields of Config today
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
- `ParseWorkspaceConfig(data []byte)`: strict decode, then defaults
  (store file `store`); no path resolution (the bytes do not know the
  workspace). `OpenWorkspace` resolves relative paths against
  `<dir>/.maestro-agents/`. Reserved `environment` refused at decode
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
  default then null, store default); a default config that fails the
  type's schema is reported against `agents.<n>.config`.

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
  symlink at either level) and `.maestro-agents/outputs/`; refuse two
  agents' folders that are `os.SameFile`; then `setup` (store, sink,
  controller) as today.
- `Workspace.Run(ctx) (int, error)`: the multi-scanner watch until ctx
  ends; `ErrWatching` for a second concurrent `Run` (as `Host.Watch`).
- `Workspace.Submit`, `Workspace.Respond`: the existing `submit` and
  `respond`, with `Submit` refusing an instance whose prefix names no
  agent (`ErrInvalid`). `Respond` needs no change beyond `serves`.
- `Workspace.Agents()`: `[]AgentInfo{Name, DisplayName, AgentType,
  Bundle, Namespace}` sorted by name (PR B's agents page).
- `Workspace.Store()`, `Close()`.
- Doc: `standalone/doc.go` gains the app host paragraph.

### 6. Outputs copy (ADR 0032 item 11)

- `standalone/outputs.go`: `outputSink{dir string, markers string}`.
  `publishRun(ctx, run)`: if `run` not terminal or marker exists,
  return; `agent.Status(ctx, st, run.ID)` for the artifacts; for each,
  `OpenArtifact` (store must implement `store.ArtifactOpener`: the
  reference stores will, step 7; a store without it is refused at
  `OpenWorkspace`, since the app host's store is memory or file),
  copy into a `.tmp-<random>` dotfile in `Outputs/` (owner-only),
  `fsync`, then `os.Link` to the first free name (`name`, `stem (2)ext`,
  …, up to 1000, then a logged failure); an existing name whose size and
  SHA-256 match is taken as already copied (hash it streaming); remove
  the temp file; after all, write the marker
  (`.maestro-agents/outputs/<run>`, created exclusively; run IDs are
  path-safe by the store's rules, `storecore.CheckID`).
  **Question for review:** `os.Link` gives no-replace on every platform
  the file store supports (not Windows); is that enough, or should the
  copy be refused on Windows the way the file store is?
- When: after `done()` for a terminal result (the watch), after
  `Submit`/`Respond`'s activation ends terminal, and in `scanOnce` for
  each file whose run is found or made: `Runs(instance)` (paged, all)
  and `publishRun` each terminal run without a marker. Copies run in
  the host's goroutine after the result, never inside an activation.
  ADR 0017's host has no sink (no change).
- Failure: logged with `errorClass`, no marker, retried at the next
  scan of that file (the scanner's `done` flag is per file; a run whose
  copy failed clears nothing there, so the retry is the next start or
  the next activation of that instance). **Question for review:** is
  "retry at next start" acceptable, or should the scanner keep a retry
  set of instances with unmarked terminal runs?
- Names: a publication's name is already a safe file name (ADR 0029
  item 3: no `/`, `\`, NUL, control, not `.`/`..`); additionally refuse
  (log, skip that artifact, still mark the run) a name starting with `.`
  (would hide or collide with temp files) and one with characters
  Windows forbids? The app host is not built for Windows (file store),
  so only the leading dot.
- Tests: copy of one and several publications, streaming (a store
  wrapper that fails if `Artifact` is called), name collision with other
  bytes (`a (2).csv`, `README (2)` with no extension, `archive.tar (2).gz`
  following `filepath.Ext`), identical existing file skipped, marker
  stops a second copy, deleted output not recopied after reopen, crash
  between commit and copy (no marker) recopied at start-up, a failing
  open leaves no marker and no partial file, a leading-dot name skipped,
  handler-run publications land in the requesting agent's Outputs.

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
request kind and a handler; one plain), memory and file stores:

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
  lacks; **question for review:** test through an injected `sameFile`
  hook rather than a real volume?);
- concurrency 1 across agents: never two activations at once;
- shutdown: SIGINT-equivalent ctx cancel mid-activation → exit 1, run
  runnable.

### 9. Docs

- `docs/contract.md` sections 5 and 6: section 5 built (the `bundle`
  package as built; renderer still planned, PR B); section 6 gains the
  configuration and layout (PR A built; process contract planned, PR B).
- `docs/adr/README.md`: index row for 0032; status lines of 0024, 0028,
  0031 gain "amended by ADR-0032" (0022's waits for PR B).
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
