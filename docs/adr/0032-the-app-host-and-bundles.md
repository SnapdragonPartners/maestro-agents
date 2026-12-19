# 0032. The app host and bundles

- **Status:** Proposed; amended by ADR-0034
- **Date:** 2026-12-08

## Context

ADR 0024 item 14 says an agent module exports a `Bundle`, and items 15
and 16 fix the process the macOS app launches: one host executable with
several agent modules linked in, running every linked agent type over
one store, with generic request and status pages and each module's
optional renderer. Issue #32 builds them, extracted from `addepar serve`
(ADR 0022, now morris-agents' addepar ADR 0006). ADR 0024 left this
ADR the multi-agent host's configuration format and its workspace
layout.

The human operator settled the shape on 2026-12-02:

- Two PRs in sequence under this one ADR. **PR A**: the `bundle`
  package, the multi-agent host over one store, and the workspace's
  configuration and layout. **PR B**: the HTTP server package
  (sessions, request checks, setup, generic request and status pages,
  the renderer mount) and the app process contract's entry point; later
  split into B1 and B2 (*The HTTP server and the process*).
- ADR 0017's single-type configuration stays as it is: it is the one
  agent case, and every agent's CLI keeps it.
- One workspace, one configuration file inside it, shared settings plus
  an `agents` map keyed by a short name, and a visible folder per agent
  with an `Inbox` and an `Outputs`.
- Execution environments (#56) are a different thing from the host's
  workspace and must stay so: agent code never sees a host path (ADR
  0031), the host's workspace is never an agent's execution
  environment, and nothing agent-facing (a bundle, an agent's
  configuration, a renderer's environment) carries a directory or is
  called a workspace. A per-agent `environment` key is reserved for #56.
- Configuration is parsed from bytes, so a host that keeps it in a
  database or any other store is not coupled to a file; the workspace
  host reads it from a file because its workspace is one.

### What this ADR changes in accepted and proposed ADRs

Inventoried up front; each is restated under *Amendments*:

- **ADR 0024 items 14 and 16** (Proposed): built, with the bundle's
  fields fixed (item 1); item 16's "That amends ADR 0017 when built" is
  replaced: the app host is a second host beside ADR 0017's, which it
  leaves unamended (item 4).
- **ADR 0031 items 7 and 8** (Proposed): the app host's `folder`
  source is rooted at the run's agent's inbox, and refuses a reference
  whose digest is not its run's instance as the app host names it; the
  app host's payloads carry the reference alone, without the
  deprecated `FileTrigger` fields (item 9).
- **ADR 0028** (Proposed): the memory and file stores implement
  `store.ArtifactOpener` (item 12).
- **ADR 0022 items 5 and 6** (Accepted; take effect with PR B1; item 7 with PR B2): the
  credential's secrets file and the session cookie are named for
  `maestro-agents`, not `addepar` (items 17 and 18), and the
  operator's name is asked for with an answer (item 22).

No item of ADR 0017, 0021 or 0030 changes. ADR 0022 item 8 is built as
it stands (PR B1).

## Decision

### The bundle (PR A)

1. **`bundle.Bundle` is what an agent module exports** (ADR 0024 item
   14), in a new public package `bundle` that imports `agent` and the
   standard library only, never `standalone`, so a module's agent
   packages do not link a host:

   ```go
   type Bundle struct {
       Name     string             // the module's short name
       Version  string             // the module's version, for display
       Agents   []Agent            // the types a host may configure as agents
       Handlers []agent.Definition // the submitted types acting on responses
   }

   type Agent struct {
       Type   agent.Definition
       Title  string          // optional: a display name for the agent's folder and pages
       Config json.RawMessage // optional: the default instance configuration
   }
   ```

   `Name` is 1 to 32 bytes of `[a-z0-9-]`, starting with a letter: it
   is the renderer's mount point (`/agents/<name>/`, item 16) and a log
   attribute. `Bundle.Check` refuses a malformed name, an empty
   version, no agents, a nil type (a nil pointer in the interface
   included), a type listed twice within the bundle (as agents,
   handlers or both), and, when given, an `Agent.Config` that is not JSON or a
   title that is not a folder name (item 7's rule). Both are optional:
   an empty title and a nil configuration take item 6's and item 7's
   fallbacks. `bundle.Register(reg, bundles...)`
   registers every agent and handler type of every bundle, refusing a
   bundle name or type name that two bundles share; whether a default
   configuration validates against its type's schema is the host's
   check (item 6), which has the registry.

2. **The renderer is PR B2's field.** PR B2 adds
   `Bundle.Renderer func(bundle.RendererEnv) http.Handler` (nil for
   none) with the environment item 16 describes. Adding a field is not
   a break, so PR A does not fix its shape early.

3. **A single-type CLI is unchanged.** `cmd/<agent>` keeps
   `standalone.Main` and ADR 0017's configuration; a module may build
   its `standalone.Program` from its bundle's types, but nothing
   requires it.

### The app host (PR A)

4. **The app host is a second host in `standalone`, not an amendment
   of ADR 0017.** It runs the configured agents of linked bundles over
   one store, sharing ADR 0017's machinery: the strict decoder (item 5),
   the model route and client (item 2), credentials (item 19),
   telemetry and logs (item 20), the store's handling (items 9 and 10),
   making runs (item 12), processing each once (item 13), the scheduler
   and its retries (items 14, 17 and 18), the folder watch's rules
   (item 16), signals and exit codes (items 21 and 22), submitted runs
   (ADR 0021 items 1 to 3) and responses (ADR 0030). ADR 0017's host
   becomes the case of one agent with no prefix (item 8) and keeps every
   behavior and identity it has. The app host differs from it where
   items 5 to 12 say so, and in one more way: every activation it makes
   (the watch's, `Submit`'s, `Respond`'s and the runnable run either
   drains first) takes a slot from one admission of `concurrency`
   slots, so `concurrency` caps them all together, by one rule: an
   operation that may activate takes the instance's lock and then a
   slot, before anything it does that may activate or make a run, and
   holds both to its end. The watch is the exception for making a run:
   it makes a file's run under the instance's lock alone, since that
   activates nothing and no caller waits on it, so files are still
   queued as runs while every slot is busy; then, to activate a run, it
   takes the lock and the slot without waiting;
   `Submit` and `Respond` (an answered request's handler drained
   included) wait for one at their start. A wait their context ends
   has made no run, so a caller never loses a run it cannot see. An
   activation itself takes no slot, and a slot's holder never waits for
   a lock, so the order cannot deadlock. Internally both hosts are one core that
   takes an unexported trigger source (the folder scan or a one-shot
   input) and an unexported publication sink (the Outputs copy, item
   11, or none): unexported until a second implementation of each
   exists outside the package.

   ```go
   type AppProgram struct {
       Name, Version string
       Bundles   []bundle.Bundle
       Providers map[llms.ProviderID]Provider
       Policy    agent.Policy
       Redactor  agent.Redactor
   }

   func ParseWorkspaceConfig(data []byte) (*WorkspaceConfig, error)
   func (c *WorkspaceConfig) Validate(p *AppProgram) error
   func OpenWorkspace(ctx context.Context, p AppProgram, dir string, stderr io.Writer) (*Workspace, error)
   func OpenWorkspaceConfig(ctx context.Context, p AppProgram, dir string, cfg *WorkspaceConfig, stderr io.Writer) (*Workspace, error)
   func (w *Workspace) Run(ctx context.Context) (int, error) // every agent's watch and the scheduler
   func (w *Workspace) Submit(ctx context.Context, s Submission) (Report, error)
   func (w *Workspace) Respond(ctx context.Context, a Answer) (Report, error)
   func (w *Workspace) Agents() []AgentInfo // name, display name, agent type, bundle, namespace
   func (w *Workspace) Store() store.Reader
   func (w *Workspace) Close() error
   ```

   `OpenWorkspace` with no configuration file returns
   `ErrNotConfigured` (PR B1's setup case); `OpenWorkspaceConfig` opens
   from a configuration already parsed, the file being the caller's
   business (setup, item 15). Its other refusals are ADR
   0017 item 22's usage errors.

### The workspace (PR A)

**Threat model.** A workspace is one OS user's folder on their own
disk, and the app host is that user's process; `.maestro-agents/` is
owner-only. That user can already do anything to their own files, so
the host's checks on the workspace are sanity checks, catching mistakes
and surprises, not guarantees against its own user; where guarantees
are needed, in a multi-user host, triggers and inputs do not come
through a shared filesystem at all. The host refuses symbolic links and files of the wrong type
wherever it looks, when it opens the workspace and on every file it
reads or writes, and no path, link or `..` takes its file I/O outside
the workspace. It does not defend against that same user renaming or
swapping folders inside the workspace while it runs: the file store
itself works by path (ADR 0005), so such a swap could redirect it
anyway. The workspace, not the store, is what this model scopes: a
multi-user host (Morris's worker over the Postgres store, say) has no
workspace folder, takes its triggers and keeps its publications through
the core's trigger source and publication sink (item 4), and runs none
of items 7, 9 and 11's folder code.

5. **The configuration is `<workspace>/.maestro-agents/config.json`**,
   decoded with ADR 0017 item 5's strict decoder (exact keys, no repeats
   anywhere, the instance configurations included). The shared settings
   are ADR 0017's, with the same types and checks: `model`, `principal`,
   `credentials`, `telemetry`, `log`, `concurrency` and
   `max_input_bytes`. One model route and one credential serve every
   agent; `concurrency` caps the activations of all agents together.
   There is no `store` setting: the store is always the file store at
   `.maestro-agents/store`. `telemetry.sink` is `none` or `store`
   (`jsonl`, with its path, is refused).
   `credentials.file` must be absolute and, with symbolic links
   resolved, outside the workspace: the model key is never in the
   workspace (ADR 0024 item 15), whoever wrote the configuration, so
   copying a workspace for support or audit never carries it. Then
   `agents`, an object keyed by the agent's name:

   ```json
   {
     "model": {"provider": "anthropic", "name": "…", "credential": "model"},
     "credentials": {"file": "/Users/…/Library/Application Support/maestro-agents/workspace-….json"},
     "telemetry": {"sink": "store"},
     "agents": {
       "intake": {
         "agent_type": "addepar-intake",
         "display_name": "Addepar Intake",
         "trigger": {"kind": "folder", "pattern": "*.pdf"},
         "config": {},
         "budgets": {"turns": 40}
       }
     }
   }
   ```

6. **An agent's entry** is `agent_type` (required: a type some bundle
   lists in `Agents`, not a handler), `display_name`, `namespace`
   (default: the agent's name), `trigger`, `config` (default: the
   bundle's `Agent.Config`, else JSON null) and `budgets` (ADR 0017 item
   6; zero takes the type's defaults). `environment` is reserved for
   execution environments (#56): the decoder refuses it with a message
   saying so, so no configuration written today means something else
   when #56 gives it a meaning. Validation is ADR 0017 item 7's per
   agent, every problem named by its path (`agents.intake.config: …`),
   plus: the agent's name is 1 to 32 bytes of `[a-z0-9-]` starting with
   a letter; `agents` is not empty; two agents may run one agent type
   (each with its own name, folder and namespace); two agents may not
   share a namespace, since a namespace is the confinement between
   them (ADR 0012), and no namespace starts with `maestro-agents.`, the
   host's own (item 8); the handlers of every bundle are checked as ADR
   0021 item 1 checks `Program.Submitted`, and every request kind of
   every configured and handler type names a handler some bundle lists
   (ADR 0030's check, across bundles).

7. **The layout.** Each agent has a visible folder,
   `<workspace>/<display name>/`, with `Inbox/` and `Outputs/`; the
   hidden `.maestro-agents/` holds the configuration, the store and the
   host's own records. `display_name` defaults to the bundle's
   `Agent.Title`, else the agent's name. It must be a folder name on
   macOS, Linux and Windows alike: 1 to 100 bytes of UTF-8, no control
   character and none of `/ \ : * ? " < > |`, not starting with `.` or
   a space, not ending with `.` or a space. Two agents' display names
   may not be equal ignoring case (`strings.EqualFold`; macOS volumes
   are case-insensitive by default). Opening the workspace creates
   each agent's folders, owner-only, and refuses one that exists as
   anything but a directory (a symbolic link included, as the watch
   refuses links), and two agents whose folders are the same directory
   (`os.SameFile`: names a volume treats as equal after Unicode
   normalization, say). `-workspace` is required: the app host has no default
   workspace (PR B1). The app host refuses to open on Windows, whose
   file store cannot lock (ADR 0017 item 9), as `addepar serve` did.

8. **An agent's runs are named for the agent.** A folder input's
   instance and run are `<agent>.sha256-<hex>`, its trigger ID
   `sha256:<hex>` as in ADR 0017 item 11. The prefix is how the host
   knows, for any run in the store (a resumed one, a handler's on the
   same instance), which agent's namespace, configuration and budgets
   it runs under. So the same file dropped into two agents' inboxes is
   two runs, and a store written by ADR 0017's host (unprefixed
   `sha256-<hex>`) is not one the app host continues: an existing
   single-type store is not migrated, and its agent starts a new
   workspace. A run whose instance names no configured agent, or whose
   agent type is neither the agent's nor a handler, is another
   configuration's: left alone, as ADR 0017 item 9 leaves it, and
   logged once; removing an agent leaves its runs in the store.

   **An agent's name, namespace, type and folder are bound for the
   store's life.** A namespace is the confinement between agents, and a
   resumed run keeps the namespace its start recorded (ADR 0012), so
   neither may be reassigned by editing the configuration; nor may a
   folder, whose `Inbox` can hold files the previous agent's watch left
   there. The host keeps a
   binding record in the store: the object `bindings` in the namespace
   `maestro-agents.host`, written by a fenced commit on the host's own
   instance `maestro-agents-host` (claimed, committed, released, as
   `agent.StageInput` stages an input; it has no `.`, so no agent's
   instance is it). It holds a random store identity, drawn when the
   record is first written, and for every agent name ever configured
   its namespace, agent type and display name. Bindings are only added,
   never removed. Opening the workspace adds the configured agents that
   are new, and refuses, with every conflict named, an agent whose
   namespace, type or display name differs from its binding, and a
   namespace or display name (ignoring case, as item 7 compares them)
   bound to another name, a removed agent's included; and, since a
   volume may treat two names as one folder that `EqualFold` tells
   apart (Unicode normalization), a configured agent's folder that is
   the same directory (`os.SameFile`) as the folder of any display name
   bound to another name. A store with no bindings record is accepted
   only when it is new: judged while the host holds its lock, it holds
   no run, object, artifact or trigger, only its initialization
   metadata and instance ownership records (`filestore.Empty`,
   new, which takes the store and refuses one that is not the file
   store). So an interrupted first open, which leaves at most that
   metadata and the host instance's claim, is still new, and a store
   another host wrote, ADR 0017's say, is refused, since its namespaces
   may hold objects a new agent must not inherit. An agent getting its
   first binding must have an empty `Inbox` (no entry but dotfiles,
   which the watch ignores): files there were left for another agent,
   one whose binding a replaced store lost, say, and a new agent must
   not process them. Moving an
   agent's data to another name or type is an explicit migration, not
   decided here; until then a new name is a new agent.

9. **Inputs.** Each agent's inbox is a folder watch with ADR 0017 item
   16's rules (`trigger.kind` `folder` is the only kind, its `dir` fixed
   by the layout and so refused; `pattern` and `poll_interval` as
   there). A run's payload is ADR 0031's reference alone, `{"input":
   {...}}`, source `folder`, key the base name: unlike ADR 0017's host
   it carries none of the deprecated `FileTrigger` fields, whose
   absolute path would show agent code a host path. An agent that still
   reads `FileTrigger` must move to `Env.OpenInput` before it runs on
   the app host. The `folder` source is passed only to a run of trigger
   kind `folder`, which only the watch makes (a submitted or response
   run, whose instance and payload a caller chose, gets no source, so
   an `input` in its payload fails the start's `input_sources` check);
   it is rooted at the inbox of the run's agent, and refuses a
   reference whose digest is not its run's instance as item 8 names it
   (`<agent>.sha256-<hex>`). The app host passes no `one_shot` source:
   it takes no operator-named input.

   **The host's file I/O stays in the workspace** (the threat model,
   above). The host opens the workspace folder as an `os.Root` and does
   every file operation through it, so nothing it reads or writes is
   outside the workspace. Opening the workspace checks that every
   directory the host uses (each agent's folder, its `Inbox` and
   `Outputs`, `.maestro-agents/` and the ledger's directory) is a
   directory and not a link, and that an agent's `Inbox` and `Outputs`
   are different directories. Every scan, input open, Outputs write
   and ledger write opens its final component without following a link
   and accepts only a regular file, checking that the file opened is
   the one looked up (`os.SameFile`), as ADR 0031's `folder` source
   does.

10. **Handler runs** (responses and other submissions) run on the
    requesting run's instance, so under its agent's namespace and
    principal, with no configuration and the handler type's default
    budgets (ADR 0021 item 1). `Workspace.Submit` refuses an instance
    that names no configured agent with `ErrInvalid`. `Workspace.Respond`
    first reads the requesting run and refuses, with `ErrInvalid`, a
    request whose run the host does not serve (item 8): a request left
    open by another configuration's run is never answered under this
    one.

### Outputs (PR A)

11. **The host copies each publication into the agent's `Outputs/`.**
    When a run of an agent's instance reaches a terminal status (its
    file run or a handler run), the host copies every artifact the run
    published (ADR 0029: `RunStatus.artifacts`, the whole record for a
    terminal run) into `Outputs/`, streaming from the store (item 12),
    through a temporary file (a dotfile in `Outputs/` as PR A built it,
    the ledger's staging folder from B1) hard-linked into place
    without replacing anything. No publication is skipped:
    - **The file name** is the publication's name mapped to a visible,
      bounded one: a leading `.` becomes `_`, and a name over 180 bytes
      keeps its extension (`filepath.Ext`, if at most 16 bytes) and the
      longest prefix of its stem that fits 160 bytes, cut at a UTF-8
      boundary. A name taken by a file with the same size and SHA-256
      is already copied (and is synced before the run is recorded as
      copied, below); one taken by other bytes becomes
      `<stem> (<first 12 hex of the digest>)<ext>`, and if that is
      taken by other bytes too, `<stem> (<12 hex>-<n>)<ext>` for the
      first free `n` from 2 to 999999. The longest is under 200 bytes,
      within a 255-byte component, and no realistic folder runs out of
      names.
    - **Each publication gets its own file.** A run's publications are
      copied in their record order, and a destination an earlier
      publication of the same run took counts as taken whatever its
      bytes, so two publications that map to one name (`.report` and
      `_report`, identical or not) never share a file, nor two names a
      volume treats as one file (compared by file identity). Each
      placement is recorded in the run's pending entry once its file is
      durable, so a copy retried after a failure part way keeps every
      publication already placed where it is (or gone, if the operator
      removed it) and places only the rest.
    - **An interrupted placement is recovered by its staged file** (B1,
      issue #60). The temporary copy is staged under
      `.maestro-agents/outputs/<store identity>/staging/`, not in
      `Outputs/`, and each step is durable before the next: the staged
      file and its name; the pending entry's intent, naming the
      destination; the link, with `Outputs/`
      synced; the staged file's removal; the placement's record. Each
      publication has one staged file, at a fixed name, which retries
      reuse, so failures never pile copies up; while the run is pending
      it is removed only once its link is confirmed. So on a retry its
      absence means the link was made, and the publication counts as
      placed whatever the operator has since done with the file or the
      folder. If it is still there, the publication is placed when the
      destination is that same file or holds its bytes, and otherwise
      the staged file's bytes are placed again as they stand, from a
      file of their own (the staged file, or a copy when another link
      to it survives), so the output never shares writes with one
      the operator moved: if a power loss
      took a link the operator had already edited through, the staged
      file is the only copy of that edit. So editing, replacing, moving or deleting an
      output while the host is stopped makes no second copy, except
      after a crash between the link and the staged file's removal,
      where a replacement, move or deletion gives one extra copy.
      Start-up removes only the staged files of runs with no pending
      entry.
    - **A ledger says what is still to copy.** Before the host creates
      a run (any run it makes: a file run, a submission, a response) it
      records the run, with its instance, as pending, under the
      instance's lock and unless the run is already recorded as copied
      (every ledger record is written to a temporary file, synced,
      renamed into place and its directory synced, so none is ever seen
      half-written);
      once every publication of the terminal run is in place, it syncs
      `Outputs/` (the new directory entries, not only the files'
      content) and only then records the run as copied, durably, and
      copies nothing for it again, so a file the operator moves or
      deletes stays gone. The copied entry is authoritative: a pending
      entry beside one is deleted. A pending entry whose run the store
      does not have is deleted only under its instance's lock (taken
      without waiting; held, the entry waits for the next poll), so a
      run being made is never orphaned. Copying a run also holds its
      instance's lock and first rechecks the copied entry, so two paths
      never copy one run. A directory the host creates
      (an agent's folders, the ledger's) is synced with its parent
      before anything relies on it.
      The ledger is files under
      `.maestro-agents/outputs/<store identity>/` (item 8's identity, so
      a replaced store never inherits another's ledger).
    - **When.** After each activation that ends a run, from whatever
      path made it (the watch, `Submit`, `Respond`, or the runnable run
      either drains), and at start-up and every poll for each pending
      run that is terminal. So a crash between the commit and the copy,
      a removed input or a submission with no input loses nothing. A
      failed copy is a logged warning, left pending and retried at the
      next poll, never a failed run: the publication is durable in the
      store either way.
    - **The volume must take hard links.** Opening the workspace links a
      probe file in each `Outputs/` and refuses, with a message naming
      the folder, a volume that cannot (exFAT, say). From B1 the probe
      is linked from the staging folder, so an `Outputs/` on another
      volume than the workspace's is refused too.

12. **The memory and file stores stream artifacts.** Both implement
    `store.ArtifactOpener` (ADR 0028), the file store reading the
    artifact's file rather than the whole content, so the copy never
    holds a publication in memory. `storetest` covers it for every
    store that implements it.

### The HTTP server and the process (PR B)

These are decided here and built in PR B, whose plan may sharpen them
without changing what they decide. PR B is two pull requests, merged in
order, with no release between them: **B1**, the process (items 13 to
15, 17 and 18, and the interrupted copies of item 11), with a home page
that lists the configured agents; and **B2**, the pages (items 2 and
16, the run list of item 19, and items 20 to 22).

**Threat model of the HTTP server.** Unlike the workspace's files, the
server faces others: web pages open in the user's browser, and any
process that can reach loopback. Against them its checks are guarantees:
nothing but `/healthz`, the static assets and the sign-in is answered
without the token or a session. One limit is accepted (by a human operator, 2026-12-16): a browser sends a
host's cookies to every port on that host, so another local user's
server that the person's browser is led to visit could receive the
session cookie. The app host is for a person's own computer; a
multi-user deployment does not use it.

13. **`apphost` is a library package** holding the HTTP server over a
    `*standalone.Workspace` and the process entry point,
    `apphost.Main(standalone.AppProgram)`, which a launcher's executable
    (the macOS app's, in `maestro-agents-macos`) calls. It takes
    `-workspace DIR` (required) and `-addr HOST:PORT` (loopback only,
    port 0 allowed) and implements ADR 0024 item 15's process contract:
    the session token from `MAESTRO_AGENTS_SESSION_TOKEN` or drawn, one
    JSON ready line on stdout after the bind and, in a configured
    workspace, the store's open, logs on stderr, `GET /healthz`
    unauthenticated, and SIGTERM or SIGINT stopping at the next step
    boundary.
14. **Sessions and request checks are ADR 0022 items 6 to 8**, as ADR
    0024 amended item 6: the token valid for the process's life, at most
    64 sessions, a per-port cookie, bearer tokens for `/api/`, the typed
    operator name as attribution, the Host check, CSRF and `Origin`
    checks, and the response headers.
15. **First-run setup** is ADR 0022 item 4 generalized: with no
    configuration, the server serves only setup (behind the session):
    the model provider, model name and API key, and which linked agents
    to configure. An agent's name is made from its type alone, so a
    later attempt matches any bindings an interrupted one wrote, and its
    entry states its folder's name, which the bindings fix, so a
    bundle's new title never stops the workspace opening. That name is
    the one the store already binds, if an interrupted attempt bound one;
    otherwise the title unless it is taken, which the volume decides
    (names are tried in a scratch folder), since the page offers no way
    to change it. A folder of that name whose `Outputs` the user cannot
    write is an error, not a name that is taken: it is theirs to fix. It
    builds the candidate configuration, validates it
    in full (the bundles' default configurations against their schemas
    included), checks the secrets directory (an owner-only directory,
    not a link, created owner-only if absent) before the key is written
    anywhere, writes the key to a secrets file of the attempt's own
    (item 17), so two racing attempts never write one file, and syncs
    the file and its directory, so a published configuration never
    names a secrets file a crash could lose. Any failure before the
    publication removes the attempt's secrets file. It then opens
    the workspace from the candidate in memory
    (`standalone.OpenWorkspaceConfig`), which takes the store's lock
    and writes the bindings. Only then does it publish the
    configuration: written to a temporary file in `.maestro-agents/`,
    synced, linked to `config.json` without replacing one, and the
    directory synced. A candidate
    that fails validation or the open is shown with its errors and
    nothing is published. Once it holds the store's lock, and before it
    writes any binding, the attempt checks again that no configuration
    was published, so an attempt that lost to one already closed
    reserves nothing. Because the attempt holds the store's lock
    from the open through the publication, no other process can run
    the published configuration under it, and nothing is ever rolled
    back: an attempt that loses the link closes its workspace and
    removes its own secrets file; a crash before the link leaves no
    configuration, so the next start serves setup again (with the
    bindings it may have written, which the next candidate must match,
    item 8), and at most an unreferenced secrets file.
16. **Generic pages, rendered on the server, no JavaScript required.**
    The agents; each agent's runs with their derived status
    (`agent.Status`); open requests, rendering every `blocks` v1 block,
    with a form generated from the response schema for `approval`,
    `choice` and simple `input` schemas and a raw-JSON field for any
    other; JSON routes under `/api/` running the same code. A bundle's
    renderer is mounted at `/agents/<bundle name>/` behind the same
    session and checks, built from a `bundle.RendererEnv` carrying a
    `store.Reader`, a `Respond` function and the request's operator
    name, never a directory. What an agent wrote (titles, prompts,
    blocks, file names, artifacts) is untrusted content: it is escaped,
    and an artifact is only ever a download, never a page of this
    origin. A renderer is linked code, trusted as the program is, but
    is never handed the session's cookie or the token, can answer only from
    a request that passed the checks of an unsafe method, and cannot
    loosen the response headers.
17. **The model credential's secrets file** is ADR 0022 item 5's,
    under `<user config dir>/maestro-agents/` instead of `addepar/`,
    never in the workspace, and named per setup attempt
    (`workspace-<16 hex of the workspace path's SHA-256>-<16 random
    hex>.json`), created exclusively, so no two attempts or workspaces
    share one (item 15).
18. **The session cookie** is `maestro_agents_session_<port>`.
19. **An agent's runs are listed through an optional store interface.**
    Every input file is its own instance (item 8) and `store.Reader`
    lists only a known instance's runs, so the pages of item 16 need
    one more read: a page of the runs whose instances are one agent's,
    newest first, resumed after a run ID, filtered by status, its size
    capped by the store. It is optional, as `store.ArtifactOpener` is:
    the memory and file stores implement it, `store.Reader` does not
    change, and neither Postgres nor the wire form gains a method. The
    file store reads the agent's run records to order them, which
    serves one person's folder; an index can come later behind the same
    interface. Order and cursor are `store.RunQuery`'s: creation time,
    then run ID; the cursor is resolved within the agent before the
    status filter, so a run that has changed status still continues the
    page; an unknown cursor is `ErrNotFound` and another agent's
    `ErrInvalid`. The list is only for finding runs: a consumer that has a
    run's ID (`Submit`'s and `Respond`'s report, or
    `<agent>.sha256-<hex>` for a file) reads that run directly, at
    `GET /api/runs/{id}`, and never pages. The interface also lists every
    run's ID at once, reading no record, for item 21's index, and a
    second one reads a record entry by entry, never holding it whole.
    As built: `store.RunLister` (`RunsByPrefix`, which also filters by
    agent type, and `RunIDs`) and `store.RecordScanner` (`ScanEntries`).
20. **An answer from a page is accepted once its run is recorded.**
    `Host.Respond` runs the handler to its end, which an HTTP request
    must not wait for. The app host's server makes the handler's run,
    with every check `Respond` makes, and returns; the watch activates
    it. Nothing is accepted before that run is durable, and nothing is
    lost after: acceptance is the run's existence, whatever fails later.
    The run is made without queueing a trigger (ADR 0017 item 12's
    steps are for input that must wait for its run), so nothing between
    two writes needs recovery. An answer's value is at most 1 MiB, as a
    request is.
    A busy instance is refused at once and the request stays open. Every
    answer (a page's, the API's, a renderer's) goes through one admission
    point, closed when the process begins to stop.
21. **Open requests are indexed in memory.** A request stays open until
    it is answered, however many runs follow it, so a page of recent
    runs could hide one. The workspace builds the index from the
    execution records of the runs it serves when it starts running, and looks at each run
    again when its activation ends; an entry goes when its answer's run is
    made, and a read adds what the runs active at that moment have
    opened. It is never stored, so it cannot disagree with the
    record after a restart, and a page says when it is not complete yet.
22. **The operator's name is asked for where an answer is given**, kept
    for the session and changeable there, not before any page is shown
    as ADR 0022 item 7 has it: reading needs no name, and the app's
    sign-in link opens a new session each time.

### Stopping a run (after PR B2)

23. **A person can stop a run from its page**, which a human operator
    required before the release (2026-12-17). It is ADR 0024 item 6's
    cancel request with the cause `operator`, recorded by
    `Workspace.Stop` and admitted as an answer is (item 20), so a stop
    is recorded or refused, never lost to the process ending. A request
    recorded is not yet a run stopped: an activation already committing
    the run's end is not called back, and the run keeps that outcome.
    - **It takes effect at once.** An activation learns of a request
      from its heartbeat, which beats every 20 seconds; a stop makes
      that heartbeat beat immediately, and wakes the watch to claim a
      run nothing is executing, which it activates **without a slot**:
      such an activation commits `cancelled` before any step, so it
      makes no model call, and it never waits behind work that holds or
      awaits the slots (item 4's cap is on work, and this is none). Its
      earlier steps' publications are copied by the next sweep, one at
      a time, not by the activation. The host keeps each run it was asked
      to stop, finds a cancel request for, or cannot read the request
      of, until it sees that run ended or reads that it has none (after
      a restart, from the requests themselves, listed every second until
      the first listing succeeds; after it, only the requests of runs
      kept or waiting out a retry delay are read), runs it does not
      serve aside; a request whose recording fails is read back, and a
      store it left unusable is reported as one to reopen; and a heartbeat beaten for a stop that
      fails beats again a second later; while any run is kept the
      watch looks at least every second, whatever its slots and poll
      interval: a stop it cannot carry out at once (its instance held,
      a read or a claim that failed, a lease not yet expired, a retry
      delay running) is carried out within a second of becoming
      possible. The watch also wakes when any retry delay is over. It does wait for the watch's own pass in progress, a scan
      of the inboxes or a sweep of pending copies, which a run's work
      never extends; a pass a stop wakes dispatches before it sweeps. Another process's host still learns
      at its next heartbeat, which the app host, the store's only
      opener, never needs.
    - **The page asks first**, on a page of its own: a stop cannot be
      undone, since a file is worked on once per store (item 8) and a
      request is answered once. The API does not ask.
    - **No name is asked for.** The cancel request has no place for one,
      and nothing is decided in the person's name, as an answer is.
    - A bundle's renderer cannot stop a run; it can link to the run's
      page.

### Amendments

- **ADR 0024, item 14:** the bundle is `bundle.Bundle` with `Agents`
  (type, title and default configuration) and `Handlers`; its renderer
  arrives with PR B2 (items 1 and 2).
- **ADR 0024, item 16:** the app host is a second host in `standalone`
  beside ADR 0017's, which it does not amend (item 4); its
  configuration and layout are items 5 to 9, its server items 13 to 16.
- **ADR 0031, items 7 and 8:** the app host's `folder` source is
  rooted at the run's agent's inbox and checks the digest against
  `<agent>.sha256-<hex>`; the app host passes no `one_shot` source, and
  its payloads carry no `FileTrigger` fields (item 9).
- **ADR 0028:** the memory and file stores implement
  `store.ArtifactOpener` (item 12).
- **ADR 0022, items 5 and 6** (with PR B1): the secrets file lives under
  `<user config dir>/maestro-agents/`, named per setup attempt, and the cookie is
  `maestro_agents_session_<port>` (items 17 and 18).
- **ADR 0022, item 7** (with PR B2): when the operator's name is asked
  for (item 22).

## Consequences

- An agent module exports one value, and a launcher links several and
  calls one function; nothing in the host is agent-specific.
- The same file dropped into two agents' inboxes is two runs, and each
  agent's state stays in its own namespace.
- An agent's outputs appear in a folder an operator can see, while the
  store keeps the durable copy; deleting an output file loses nothing.
- An existing `addepar serve` store does not carry over: its instance
  IDs have no prefix. The intake agent's move to the app host starts a
  new workspace, after it reads its input with `Env.OpenInput`.
- An agent's name, namespace, type and folder are fixed for the
  store's life: renaming, retyping or moving an agent is a new agent,
  until a migration is designed.
- `standalone` links `bundle`; `bundle` links no host.

## Rejected alternatives

- **Generalizing ADR 0017's `Config` with an optional `agents` list**:
  every single-type configuration and check would grow a second shape,
  and the one-agent case would stop being the plain one the CLIs use.
- **A separate package for the multi-agent host**: it would need the
  scheduler, activation, credential and telemetry code `standalone`
  keeps unexported, so either exporting all of it or copying it.
- **Instance IDs without the agent prefix**, with a run's agent read
  from its trigger or its namespace: a handler run's trigger is a
  response, and a run record carries no namespace, so the host could not
  route a resumed run without reading its execution record.
- **Copying outputs after every step**: an operator's folder would
  fill with a run's partial work; a terminal run's publications are its
  result.
- **A ledger of copied outputs keyed by content alone**: a file the
  operator deleted would be copied back at every start.
- **A configurable store (memory, another directory) and `jsonl`
  telemetry**: each adds a case to the bindings and the ledger
  (a memory store forgets the bindings its folders depend on) for no
  operator need; the single-type host keeps them.
- **Defending against the workspace's own user swapping folders while
  the host runs** (directory handles verified at every level, held for
  the process's life): the file store works by path and could be
  redirected anyway, and the user can already read and write
  everything the host can (the threat model, above).

## Not decided here

- Schedule triggers (#33), the in-run wait and headless hosts (#34),
  execution environments (#56).
- Keychain storage of the model key, Poppler's bundling, signing and
  the app itself (`maestro-agents-macos`).
- Re-running an input, and removing an agent's runs from the store.
- Migrating an agent's bindings (item 8) to a new name, namespace or
  type.
- Unicode normalization of display names: validation does not
  normalize, so two names equal only after normalization pass it, and
  the open refuses them only on a volume that makes them one folder.

## References

- [ADR 0012](0012-namespace-confinement.md), [ADR 0017](0017-the-standalone-host.md),
  [ADR 0021](0021-review-writes-approval-and-export.md),
  [ADR 0022](0022-the-review-ui.md), [ADR 0024](0024-the-external-contract.md),
  [ADR 0028](0028-artifact-blobs-and-uploads.md),
  [ADR 0029](0029-published-artifacts.md),
  [ADR 0030](0030-requests-responses-and-display-blocks.md),
  [ADR 0031](0031-input-sources.md)
- [docs/contract.md](../contract.md), sections 5 and 6
- Issues #32, #33, #34, #56
