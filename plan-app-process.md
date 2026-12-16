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
server is different: a web page in the same user's browser, and any
other process that can reach loopback, are adversaries to it, and its
checks are guarantees against them. **One limit, accepted by the human
operator on 2026-12-16:** cookies are scoped by host, not port, so another local
user's server that the person's browser is led to visit could receive
the session cookie. The ADR says so: the app host is for a person's own
computer, and a multi-user deployment does not use it.

## Codex round 1 dispositions

| # | Finding | Disposition |
|---|---|---|
| 1 | cookies cross ports | accepted as a stated limit by the human operator; in the ADR |
| 2 | sync the staged name first | section 5, step 1 and the crash list |
| 3 | `T` missing without a link | staged in the control folder |
| 4 | recheck configuration under the lock | section 1, step 7 |
| 5 | grace at the connection | section 2, Stopping |
| 6 | a blocked artifact read | guarantee limited to between reads; context carried to both paths |
| 7 | who owns the workspace | section 2 |
| 8 | health bounded | section 2, a snapshot |
| 9 | methods and path variants | section 3's table |
| 10 | Origin against the request's Host | section 3, step 5 |
| 11 | form body only | section 4 |
| 12 | agent names | section 1, step 2 |
| 13 | credential parsing | sections 2 and 3 |
| 14 | missing configuration folder | section 1, step 5 |
| 15 | bind addresses | section 2 |
| 16 | run page order and cursor | ADR item 19 |

Round 2: staged files bounded (section 5, one fixed name each); the
display name stated in the configuration (section 1, step 2);
`OPTIONS *` and the write deadline (section 2, Limits); values checked
before writing (section 4).

Round 3: the staging folder synced on reuse, and an edited `T` linked
again as it is (section 5).

Round 4: reuse judged by `T`'s bytes, and `T` made its own file before it
is linked again (section 5).

Round 5: the file itself synced before it counts as placed, and `T`
copied only when another link to it survives (section 5). The round
enumerated the section; the one remaining case is the extra copy the ADR
accepts. Implementation starts here.

## 1. Setup's transaction, in `standalone`

`SetupWorkspace(ctx, p AppProgram, dir string, in SetupInput, stderr)
(*Workspace, error)`, with `SetupInput{Provider, Model, Key string;
Agents []string}` (agent types). It lives beside the open because it
needs the same `os.Root` helpers; `apphost` stays HTTP only. Order (ADR
item 15):

1. Refuse if `config.json` exists (`ErrConfigured`, new).
2. Build the candidate: one entry per chosen type. A type name that is
   a valid agent name is the agent's name. Any other is lowercased, its
   other bytes turned to `-`, given an `a-` prefix if it does not start
   with a letter, cut, and always suffixed `-<8 hex of the type name's
   SHA-256>`, within 32 bytes. So a name depends on its type alone,
   never on the selection, and a later attempt matches any bindings an
   interrupted one wrote. Names are computed for every linked type, and
   two alike are refused before any map is filled. The entry states the
   resolved `display_name`, since the bindings fix it for the store's
   life and a bundle's new title must not stop the workspace opening;
   the instance `config` is left out, so it follows the bundle's
   default. Telemetry `store`; model timeout 5m.
3. Encode it, parse the bytes with `ParseWorkspaceConfig`, and use the
   parsed value from here on: what is opened is what is published.
4. Validate in full.
5. Secrets folder `<user config dir>/maestro-agents/`: each missing
   directory of its path is created owner-only (a fresh Linux account
   has no `~/.config`), and every directory on the path is then synced,
   whether this attempt made it or found it, skipping ancestors the user
   may not open, which it cannot have made. The folder is refused if a
   link, not a directory or accessible to others; and
   `credentialsOutside` runs **before** the key is written, so a
   workspace that contains the user's configuration folder is refused
   with no key on disk.
6. Write `workspace-<16 hex>-<16 random hex>.json` with O_EXCL, 0600;
   sync it and its folder.
7. `OpenWorkspaceConfig` with the parsed candidate (takes the store's
   lock), with a check under the lock, before any binding is written,
   that `config.json` still does not exist: a slower attempt whose rival
   has published and closed gets `ErrConfigured` and reserves nothing.
8. Publish: temporary file in `.maestro-agents/`, synced, hard-linked to
   `config.json` (never replacing), folder synced, temporary removed. If
   the link exists already: `ErrConfigured`.

Any failure before the link closes the workspace and removes the
attempt's secrets file. A failure **after** the link (the folder's sync)
keeps the secrets file, since a configuration may name it, and is an
error that says so. No error text carries the key.

Tests: each failure point (injected) leaves no configuration and no
secrets file; a post-link sync failure keeps both; two racing setups
publish one configuration whose secrets file exists; the same race with
different agents and the winner already closed, leaving only the
winner's bindings; a configuration folder whose parents are missing, and
a retry after each was made; type names that need changing, start with a
digit, or collide; a bundle whose title changes after setup; a crash
between the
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
- **Address:** `127.0.0.1`, `::1`, or `localhost`, which is tried as
  127.0.0.1 then ::1 and never resolved by name: the only hosts the
  ready line's contract allows. Other 127/8 addresses are refused.
- **Token:** `MAESTRO_AGENTS_SESSION_TOKEN`, at least 16 characters, each
  printable ASCII and not a space (so it survives a bearer header); set
  but empty fails the start. Unset: 32 random bytes in hex. The variable is removed from the process's
  environment once read, so no child process inherits it.
- **Order:** flags, token, bind, open the workspace (`ErrNotConfigured`
  is setup mode), start serving, start `Workspace.Run`, then the ready
  line; then, only if the token was drawn, the sign-in link on stderr. A
  ready line that cannot be written stops the process, exit 2. Any
  failure before it: non-zero, reason on stderr, nothing on stdout.
- **`/healthz`:** `{"version","store"}`, answered from a snapshot, never
  from a store read in the request: one goroutine reads a small record
  every 2 seconds, and the answer is `ok` while the last success is
  under 10 seconds old, `unavailable` otherwise, `unconfigured` before
  setup. A read blocked behind a slow write holds that one goroutine and
  no request. No session, but the Host check applies.
- **Who owns the workspace:** one process value, under a mutex, with
  states `setup`, `running` and `stopping`. `install(ws)` moves `setup`
  to `running` once, and starts `Workspace.Run` and the probe on the
  process's context, never the request's, which ends with the redirect.
  In `stopping` it refuses, and its caller closes the workspace. Setup's
  open also runs on the process's context. `SetupWorkspace` closes every
  workspace it does not return, a post-link sync failure's included.
- **Stopping:** the state moves to `stopping`, the watch is cancelled and
  the listener closed at once. Requests in flight get 3 seconds; then
  their context ends and the server closes every connection, which
  unblocks a handler stuck reading a body or writing to a client that
  stopped reading. All handlers are then joined, the watch is joined at
  its step boundary, and the workspace closes. 3 seconds because a
  launcher may kill after 5; the network cutoff never waits on the step
  boundary, nor the other way round. If `Run` returns on its own (the
  store must be reopened), the process says so and exits 1.
- **Limits:** header, read, write and idle timeouts, header size, 64 KiB
  bodies. The write deadline holds at all times, not only at a stop: 30
  seconds for B1's small responses (B2 sets its own for downloads). It
  starts after setup's open, which can be slow, through
  `http.ResponseController`. `DisableGeneralOptionsHandler` is set, so
  `OPTIONS *`, which `http.Server` otherwise answers itself, gets the
  same checks as any request.
  The server's own error log goes to stderr through slog. No log line
  holds a request's query (the token) or a form's content.

Tests run the process function end to end on port 0: stdout is exactly
one line; IPv4 and IPv6 URLs; a non-loopback address, a short token, a
taken port and a broken store each exit without a ready line; first run
through setup to a processed file; a shutdown during setup, during a run
and, inside the launcher's 5 seconds, with a client that stalls its
request body and one that stops reading its response; a setup that
finishes as the signal arrives; a health check while the store's lock is
held; a client that stops reading, with no stop; `OPTIONS *` over a real
connection; a restart.

## 3. Sessions and request checks (ADR 0022 items 6 and 8)

Every route is declared in one table, `{method, path, policy}`, and only
the table registers handlers, so no route exists without a policy. The
policies: `public`, `page` (a session), `api` (bearer, or a session).

| Route | Methods | Policy |
|---|---|---|
| `/healthz`, `/static/<listed file>` | GET, HEAD | public |
| `/auth/session` | GET | public (it checks the token) |
| `/` | GET, HEAD | page |
| `/setup` | GET, HEAD, POST | page |
| `/api/agents` | GET, HEAD | api |

In order, for every request:

1. Set the response headers: CSP, nosniff, Referrer-Policy
   `same-origin`, frame denial, no-store.
2. `Host` is the bound IP or `localhost`, with the port; else 421.
3. The path is compared as sent: an escape, a dot segment, a repeated
   slash or a trailing slash that is not in the table is 404. The server
   never redirects to a cleaned path, so a path never changes policy.
   Static files are an explicit list, with no directory listing.
4. A method not in the table is 405. Method overrides are not read.
5. The policy:
   - **bearer** (API only): exactly one `Authorization` header, exactly
     `Bearer <token>`, compared in constant time. If the header is
     present and wrong, the request is 401: it never falls back to the
     cookie. A valid one needs no Origin or CSRF check (ADR 0022 item 8).
   - **session**: exactly one cookie of the app's name. Duplicates are
     refused.
   - any method but GET and HEAD under a session: `Origin`, if present,
     is one value equal to `http://` and **this request's** Host, not the
     other alias (`null`, malformed or repeated is 403); and the CSRF
     token, from the form body for a page or `X-CSRF-Token` for the API,
     in constant time.
6. Sign-in takes exactly one non-empty `token` query value, from a query
   that parses. At most 64 sessions, the oldest dropped. The cookie is
   HttpOnly, SameSite=Strict and per port; not `Secure`, as loopback is
   plain HTTP.

Tests run every row of the table against every check, so a route B2 adds
is covered by being in it; plus path variants, both credentials at once,
and each malformed or repeated credential.

The operator's name (ADR 0022 item 7) arrives in B2 with the first action
that records one.

## 4. Setup page

Plain server-rendered form, no JavaScript needed: provider (Anthropic,
OpenAI, and any the program adds), model name, key, and a checkbox per
linked agent, all chosen by default. No default model name: a stale one
would outlive the release. The page is shown again with the errors and
everything but the key, escaped by `html/template`.

The form is read from the body alone, never `FormValue`, which merges in
the URL's query: `application/x-www-form-urlencoded` only, the 64 KiB
limit applied before parsing, a parse error refused, each single-valued
field exactly once, unknown fields refused, and each agent choice a
linked type given at most once, with at least one chosen. Tests: each of
those, a truncated body, and a key or CSRF token in the URL.

Values are checked before anything is written: all are valid UTF-8; the
model name is 1 to 200 bytes of printable text with no space; the key,
trimmed, is 1 to 4096 bytes of printable ASCII with no space, what a
credential in an HTTP header can carry. Neither provider's own key
prefix is checked: it can change, and a program may add providers. The
message names the field and never quotes the key.

One attempt at a time. Once configured, `/setup`
redirects to `/`; if another process configured the workspace meanwhile,
the page says to restart.

## 5. Issue #60: an output edited while the host is stopped

Today a placement is recovered by comparing bytes. Instead, the staged
file's own removal marks the link as done. Staging moves out of the
operator's folder to `.maestro-agents/outputs/<store id>/staging/`, so
moving or replacing an `Outputs` folder never removes that evidence.

**Each publication has one staged file, `T`, at a fixed name:**
`<ledger name of the run>-<publication's index>`. So retries reuse it
and never pile up, however often a ledger write fails. Per publication,
each step durable before the next:

1. stage: write `T.part` (truncating any earlier one), sync it, rename
   it to `T`, sync the staging folder. `T` is therefore always whole. If
   `T` is already there it is kept, and the folder synced all the same,
   since the attempt that renamed it may have failed at that sync. (With
   no intent it must hold the publication's bytes, else it is staged
   anew; with one, its bytes may be the operator's edit and are kept.)
2. record the intent `{name}`;
3. link `T` to `Outputs/name`; sync `Outputs`;
4. remove `T`; sync the staging folder;
5. record `Placed`.

On a retry with an intent and no `Placed`:

| Found | Meaning | Action |
|---|---|---|
| `T` gone | the link was done and synced | placed, whatever `name` holds |
| `T` there, same file as `name` | linked, perhaps edited since | sync the file and `Outputs`, placed |
| `T` there, `name` holds `T`'s bytes | a copy of it is there | sync both, placed |
| `T` there, otherwise | not linked, or the link was lost in a crash, replaced, moved or deleted | place again from this `T`'s bytes: make `T` its own file (below), a new intent, then step 3 |

While `T` exists, "holds the bytes" always means `T`'s bytes, at `name`
and at every fallback name: the publication's own could hide an edit
only `T` has. `T` is linked again directly when it has no other link
(its link count is one), which needs no space for a second copy.
Otherwise it is first made its own file, by copying it to `T.part`,
syncing, renaming that over `T` and syncing the folder: an earlier link
may survive as a file the operator moved, and the recovered output must
not share writes with it.

In the last row `T`'s bytes may differ from the publication's: the
operator edited the output through the link, and a power loss then took
the unsynced link. `T` is the only copy of that edit, so it is linked
again as it stands, never restaged or dropped. The store keeps the
original.

Crash at each point: before 2 is durable, `T` has no intent and is
reused; after 2, `T` is there; after 3 but before its sync, the link may
or may not survive, and `T` is there either way; after 3's sync, `T` may
be there or gone, both read as placed if `name` was not touched; around
5, either version of the entry gives the same answer.

**`T` is removed only by step 4, or once no pending entry exists for its
run.** A failed ledger write may or may not have reached the disk, so
nothing removes `T` on an error, and nothing needs to: there is at most
one `T` and one `T.part` per publication. Recording a run as copied
removes what its stages left, and start-up removes the stages of runs
with no pending entry, judged by name alone, so an unreadable entry
still protects its own.

Reusing a file that already holds the bytes first syncs the file and
`Outputs`, then records `{name, reused: true}`, placed on a retry.

Remaining gap, documented in the ADR: a crash between steps 3 and 4,
then a replacing save, a move or a deletion, gives one extra copy.
Nothing is lost.

The link probe runs from the staging folder, so an `Outputs` on another
volume is refused at open. The entry's format changes; no release has
written the old one, and an old entry is left alone with a warning.

Tests: a failed sync after `T`'s rename, then a retry and a crash before
the link; an edited `T` whose link is gone comes back with the edit, and
under another name if its own is taken, by the original bytes too; a
recovered output edited in place leaves the moved file unchanged; a stop and a failed write or sync at each step, crossed with an
in-place edit, a replacing save, a move, a deletion, and the whole
`Outputs` folder moved away; the intent failing on many polls in a row
leaves one staged file; an unrelated file taking the name; start-up
removal, with a readable and an unreadable entry.

## 6. Issue #62: a shutdown interrupts a copy

`activate` passes `afterActivation` its caller's context, and the copy no
longer drops its cancellation: `stage` and `holds` stop **between reads**
of at most 32 KiB once it ends. A read already in progress on a local
file is not interruptible in Go, and is not promised to be. Ledger
writes, links and syncs keep `WithoutCancel`, so a started placement is
still recorded. An interrupted copy leaves the run pending, logged at
info. A caller that gives up (`Submit`'s context) leaves the copy to the
next poll.

Tests: a shutdown during a many-read copy returns before the copy ends,
by both paths (after an activation, and the sweep); the next open
completes it exactly once.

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
