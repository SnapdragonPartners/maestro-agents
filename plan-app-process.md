# Plan: #32 PR B1, the app process (ADR 0032)

Review-only file: deleted before push. Branch `feat/app-http`. PR A (the
`bundle` package and the in-process host) merged as #61. PR B is split by
the human operator's decision (2026-12-16), so each part can be reviewed
whole: **B1** (this plan) is the process: `apphost.Main`, the ready line,
`/healthz`, sessions and request checks, first-run setup, shutdown, and
issues #60 and #62. **B2** (its own plan) is the generic pages, the
`/api/` run and request routes, renderers and the run list (ADR 0032
item 19, also the human operator's decision). No release until B2 is in.

Please review this commit's ADR 0032 changes (the split; item 19, built
in B2) and whether the plan builds items 11, 13 to 15, 17 and 18, ADR
0024 item 15 and ADR 0022 items 6 and 8.

**Threat model** (ADR 0032, "The workspace"): the workspace is one OS
user's own folder, so file checks there are sanity checks. The HTTP
server is different: a web page in the same user's browser, and other
local users, are adversaries to it. Its checks are guarantees.

## 1. Setup's transaction, in `standalone`

`SetupWorkspace(ctx, p AppProgram, dir string, in SetupInput, stderr)
(*Workspace, error)`, with `SetupInput{Provider, Model, Key string;
Agents []string}` (agent types). It lives beside the open because it
needs the same `os.Root` helpers; `apphost` stays HTTP only. Order (ADR
item 15):

1. Refuse if `config.json` exists (`ErrConfigured`, new).
2. Build the candidate: one entry per chosen type, its name derived from
   the type name (kept if it is a valid agent name; otherwise lowercased,
   other bytes to `-`, cut to 32, a short hash appended when that changed
   it). The derivation is deterministic, so a later attempt matches any
   bindings an interrupted one wrote. Bundle defaults are left out of the
   entry, so they keep following the bundle. Telemetry `store`; model
   timeout 5m.
3. Encode it, parse the bytes with `ParseWorkspaceConfig`, and use the
   parsed value from here on: what is opened is what is published.
4. Validate in full.
5. Secrets folder `<user config dir>/maestro-agents/`: created owner-only
   if absent, its parent synced; refused if a link, not a directory or
   accessible to others; and `credentialsOutside` on the path **before**
   the key is written, so a workspace that contains the user's
   configuration folder is refused with no key on disk.
6. Write `workspace-<16 hex>-<16 random hex>.json` with O_EXCL, 0600;
   sync it and its folder.
7. `OpenWorkspaceConfig` with the parsed candidate (takes the store's
   lock, writes the bindings).
8. Publish: temporary file in `.maestro-agents/`, synced, hard-linked to
   `config.json` (never replacing), folder synced, temporary removed. If
   the link exists already: `ErrConfigured`.

Any failure before the link closes the workspace and removes the
attempt's secrets file. A failure **after** the link (the folder's sync)
keeps the secrets file, since a configuration may name it, and is an
error that says so. No error text carries the key.

Tests: each failure point (injected) leaves no configuration and no
secrets file; a post-link sync failure keeps both; two racing setups
publish one configuration whose secrets file exists; a crash between the
open and the link, then setup again with the same and with fewer agents;
the workspace as a parent of the configuration folder; secrets folder as
link, file and group-readable; the key absent from errors and logs;
reopening from the published file.

## 2. `apphost`: the process

- `Main(p standalone.AppProgram)`, and `Run(ctx, p, args, stdout, stderr)
  int` for tests, with `standalone.SignalContext` (a second signal ends
  the process at once). Flags `-workspace`, `-addr` (default
  `127.0.0.1:0`). Exit codes as ADR 0017: 0 stopped by a signal, 1 stopped
  on its own, 2 could not start.
- **Address:** a literal loopback IP, or `localhost`, tried as 127.0.0.1
  then ::1 and never resolved by name. The bound address is checked
  again.
- **Token:** `MAESTRO_AGENTS_SESSION_TOKEN`, at least 16 characters, else
  32 random bytes in hex. The variable is removed from the process's
  environment once read, so no child process inherits it.
- **Order:** flags, token, bind, open the workspace (`ErrNotConfigured`
  is setup mode), start serving, start `Workspace.Run`, then the ready
  line; then, only if the token was drawn, the sign-in link on stderr. A
  ready line that cannot be written stops the process, exit 2. Any
  failure before it: non-zero, reason on stderr, nothing on stdout.
- **`/healthz`:** `{"version","store"}`; `unconfigured` before setup, `ok`
  when a small store read answers within a second, else `unavailable`.
  No session, but the Host check applies.
- **Stopping:** a signal cancels the watch and stops accepting requests
  at once. Requests in flight get 3 seconds, then their context ends; all
  are joined before the workspace closes. 3 seconds because a launcher
  may kill after 5. If `Run` returns on its own (the store must be
  reopened), the process says so and exits 1.
- **Limits:** header, read and idle timeouts, header size, 64 KiB bodies.
  The server's own error log goes to stderr through slog. No log line
  holds a request's query (the token) or a form's content.

Tests run the process function end to end on port 0: stdout is exactly
one line; IPv4 and IPv6 URLs; a non-loopback address, a short token, a
taken port and a broken store each exit without a ready line; first run
through setup to a processed file; a shutdown during setup, during a run
and with a stuck request, inside the launcher's 5 seconds; a restart.

## 3. Sessions and request checks (ADR 0022 items 6 and 8)

One choke point, `ServeHTTP`, then one wrapper each for pages and API
routes, so no route can skip a check:

- every response: CSP, nosniff, Referrer-Policy, frame denial, no-store;
- Host must be the bound IP or `localhost`, with the port (421);
- a request that is not GET or HEAD needs a matching `Origin` when one is
  sent;
- `/auth/session` compares in constant time, sets the cookie (HttpOnly,
  SameSite=Strict, per port), redirects to `/`; at most 64 sessions,
  oldest dropped;
- pages need a session, and a POST its CSRF token; `/api/` takes the
  bearer token, or a session and `X-CSRF-Token` on a POST; a bearer token
  never authorizes a page, nor a cookie a route without CSRF.

Not secure by `Secure` cookies: loopback is plain HTTP.

The operator's name (ADR 0022 item 7) arrives in B2 with the first action
that records one.

Routes in B1: `/auth/session`, `/healthz`, `/static/`, `/setup`, `/` (the
agents and their folders) and `GET /api/agents`. Table tests run every
registered route against every check, so a route added in B2 is covered
by being registered.

## 4. Setup page

Plain server-rendered form, no JavaScript needed: provider (Anthropic,
OpenAI, and any the program adds), model name, key, and a checkbox per
linked agent, all chosen by default. No default model name: a stale one
would outlive the release. The page is shown again with the errors and
everything but the key. One attempt at a time. Once configured, `/setup`
redirects to `/`; if another process configured the workspace meanwhile,
the page says to restart.

## 5. Issue #60: an output edited while the host is stopped

Today a placement is recovered by comparing bytes. Instead, the staged
file's own removal marks the link as done. Per publication:

1. stage the temporary file `T`;
2. record the intent `{name, staged: T}`;
3. link `T` to `name`; sync the folder;
4. remove `T`; sync the folder;
5. record `Placed`.

`T` is removed only after a confirmed link, or after a newer intent that
does not name it is durable. On a retry with an intent and no `Placed`:

| Found | Meaning | Action |
|---|---|---|
| `T` gone | the link was done | placed, whatever `name` holds now |
| `T` there, same file as `name` | linked, edited in place or not | placed |
| `T` there, `name` holds the bytes | as today | placed |
| `T` there, otherwise | not linked | place afresh |

`SameFile` alone (the issue's suggestion) misses editors that save by
replacing the file, which is why `T`'s absence is the marker. Reusing a
file that already held the bytes records `{name, reused: true}`, which is
placed on a retry. Start-up reclamation spares every `T` a pending entry
names, and skips `Outputs` folders altogether if an entry cannot be read:
reclaiming a named `T` would falsely read as placed.

Remaining gap, documented: a crash between steps 3 and 4 followed by a
replacing save gives one extra copy. Nothing is lost.

The entry's format changes; no release has written the old one. An old
entry does not decode and is left alone with a warning.

Tests: a failed ledger write at each step, crossed with an in-place edit,
a replacing save, a move and a deletion while stopped; the same name
taken by an unrelated file; reclamation.

## 6. Issue #62: a shutdown interrupts a copy

`stage` and `holds` stream through a reader that stops when the context
ends; ledger writes, links and syncs keep `WithoutCancel`, so a started
placement is still recorded. An interrupted copy leaves the run pending
and is logged at info, not as a failure. The sweep already gets the
watch's context.

Tests: a blocked artifact reader does not hold up the shutdown; the next
open completes the copy once.

## 7. Documentation

`docs/contract.md` section 6 (built, B2's parts still planned); ADR 0032
items 11 and 15 as built; ADR 0024 item 15 as-built note; CLAUDE.md;
`standalone/doc.go`. Accepted ADRs change only on their status lines.

## Consumer impact

New: `apphost.Main`, `apphost.Run`, `standalone.SetupWorkspace`,
`SetupInput`, `ErrConfigured`. Nothing existing changes. No new
dependency.

## Questions for the reviewer

1. Is any state in section 5's table misread after a crash at any step?
2. Is any HTTP input at this boundary left unchecked? Please enumerate.
