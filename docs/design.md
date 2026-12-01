# sbx-hostcall design

## Purpose

Docker Sandboxes (`sbx`) isolate agents from the host, but some work still
has to happen on the host: fetching AWS credentials with `aws-vault`, reading
values with `fnox`, and so on. `sbx-hostcall` lets a sandbox trigger a host
command that the host's configuration fixes in advance.

The daemon only runs commands. A request is a signal that names a call; it
carries no data to the command, and the response carries no data back
beyond a status code. Anything a command has to hand to the sandbox, the
command delivers itself, typically with `sbx exec` (see
[Delivering data into a sandbox](#delivering-data-into-a-sandbox)).

The configuration maps each sandbox name to a set of named calls, and each
call to a fixed argv.

Out of scope, left to the operator and the commands:

- what a command does, including what it writes into a sandbox and how
- authentication the commands themselves perform on the host, such as MFA
  prompts

## Architecture

```
sandbox X: curl -X POST -H "Sbx-Sandbox-Id: $SANDBOX_ID" http://host.docker.internal:<PORT>/<call>
  -> sbx host-side proxy (network policy: localhost:<PORT> allowed only for configured sandboxes)
  -> sbx-hostcall on 127.0.0.1:<PORT>
       checks -> sbx ls --json: id -> name, running? -> call for that name
       -> run the configured argv -> 204
```

- **Plain HTTP, one port for all sandboxes**, bound to `127.0.0.1` only.
  Host services are reachable from a sandbox only via
  `host.docker.internal`, which the sbx proxy rewrites to `localhost`, so the
  `Host` header arrives as `localhost:<PORT>`.
- **No secrets on the wire.** The request carries the sandbox's id and the
  call name; the response carries only a status code.
- **No state kept across restarts and nothing registered with sbx.** The
  daemon binds the port and serves. It reads sbx state only through
  `sbx ls --json` while handling a request.

## Request handling

A request is `POST /<call>` with exactly one `Sbx-Sandbox-Id` header holding
the caller's `SANDBOX_ID`. The query, the body and every other header are
ignored and never reach the command. Checks run in this order:

1. `Host` must be `host.docker.internal:<PORT>` or `localhost:<PORT>`,
   compared case-insensitively. Otherwise 403.
2. The request must carry neither `Origin` nor any `Sec-Fetch-*` header,
   whatever their values. Otherwise 403.
3. The method must be `POST`. Otherwise 405 with `Allow: POST`.
4. `Sbx-Sandbox-Id` must occur exactly once and look like a UUID.
5. `sbx ls --json` must list a sandbox with that id (compared
   case-insensitively) whose status is `running`.
6. That sandbox's name must be in the configuration with a call named by
   the path, which is a single segment.
7. If the daemon is shutting down, 503.

Failures of checks 4 to 6 all give the same 404, so a caller cannot tell an
unknown id from a stopped sandbox, an unconfigured sandbox or a missing
call. If `sbx ls` itself fails, or its output is not an array of objects each
with string `id`, `name` and `status` fields, the request gets 502 and the
error is logged; nothing runs.

### sbx ls

`sbx ls --json` runs on every request that passes check 4, with a 30-second
timeout, and is killed on shutdown. Requests that arrive while a listing is
in progress wait for it and share its result, so at most one `sbx ls` runs at
a time and a flood of requests cannot start a flood of processes. The result
is not cached: every request is checked against a listing that was still in
progress when the request arrived. Because the daemon maps ids to names on
every request, recreating a sandbox under the same name (which gives it a new
id) needs no configuration change.

### Responses

Every response is a bare status code with `Cache-Control: no-store` and an
empty body. There is no `Retry-After` and no error text.

| Status | Meaning |
| --- | --- |
| 204 | The command exited with status 0 |
| 403 | Unexpected `Host`, or a browser request |
| 404 | Unknown or malformed id, sandbox not running or not configured, or no such call |
| 405 | Method other than `POST` |
| 429 | The same argv failed recently and is cooling down |
| 502 | The command failed, or `sbx ls` failed |
| 503 | The daemon is shutting down |
| 504 | The command timed out |

## Command execution

- No shell. argv comes from the configuration; `argv[0]` is an absolute path
  checked at startup.
- stdin and stdout are `/dev/null`. stderr is captured (up to 64 KiB) and
  logged only with `-debug`.
- The environment is the daemon's own, overlaid with the configured `env`.
- Each command runs in its own process group. One timeout
  (`timeout_seconds`, 300 by default) covers a run including the time spent
  waiting for an identical command; on timeout or shutdown the whole process
  group is killed.
- **Sharing.** Requests for the same sandbox and call that arrive while a run
  for them is in progress wait for that run and get its status. The run is
  bound to the daemon's lifetime, not to the request that started it.
- **Serialization.** Runs of the same argv never overlap; different argv run
  concurrently.
- **Cooldown.** After a run of an argv fails or times out, that argv is
  refused with 429 for `cooldown_seconds` (30 by default; 0 disables it).
  The cooldown is checked before and again after waiting for the argv's
  lock, so requests queued behind a failing run do not run it again. A run
  killed by shutdown does not start a cooldown.
- Nothing is cached, and the exit status is the only result.

## Delivering data into a sandbox

Commands that produce data for a sandbox write it there themselves, usually
with

```sh
... | sbx exec -i --no-progress <sandbox> sh -c '<write stdin to a file atomically>'
```

and the sandbox reads the file after its request returns 204. The daemon
answers only after the command has exited, so a 204 means the file is in
place. The command writes to a temporary file in the target directory and
renames it over the target, so a reader sees either the old content or the
new, never a partial write. The README has a complete script.

Data delivered this way reaches only the sandbox named in the command's
argv, whichever caller triggered the run. Because argv is fixed per sandbox
and call, a caller cannot redirect output anywhere else.

## Logging

One line per request: time, sandbox name (as reported by sbx, or `-` if not
resolved), call (truncated to 64 bytes), status, duration, and for refusals a
fixed reason such as `unknown sandbox id` or `browser request`. Requests that
shared a run are marked `shared=true`. Sandbox ids, request headers and
bodies are never logged. Commands' stdout is discarded; their stderr is
logged only with `-debug`.

## Security

### Principle

Anyone who can reach the port and knows a running sandbox's id can trigger
that sandbox's calls; host processes can always learn ids with `sbx ls`.
Every call must therefore be harmless when triggered by the sandbox itself
or by any host process, at any time. In practice this holds for calls that
fetch something and deliver it to their own sandbox: the worst a stranger
can do is make a delivery happen early.

### Callers

| Caller | Outcome |
| --- | --- |
| The sandbox itself | Triggers its own calls |
| Another configured sandbox | Does not know the other's `SANDBOX_ID`, so 404. Can trigger only its own calls |
| An unconfigured sandbox | Blocked by network policy; even if allowed, its own id maps to no configured calls |
| Regular Docker containers | Need a running sandbox's id; without it, 404 |
| Other host processes | Can list ids with `sbx ls` and trigger any call. The principle above covers this |
| The LAN | The daemon listens on loopback only |
| Browsers | Rejected; see below |

`SANDBOX_ID` is set by sbx in every sandbox and matches the id that
`sbx ls --json` reports. It was not designed as a secret and is not rotated,
but other sandboxes, containers and web pages have no way to read it. It
narrows who can trigger a call; it does not authenticate the caller. The
daemon never reveals ids and never logs them.

### Browsers: CSRF and DNS rebinding

- **DNS rebinding.** A page on an attacker's domain that rebinds to
  `127.0.0.1` sends that domain in `Host`, which check 1 rejects.
- **Cross-site requests to `localhost:<PORT>`.** Browsers attach `Origin` to
  every `POST`, cross-origin and same-origin alike (as `null` for opaque
  origins), and modern browsers attach `Sec-Fetch-*` to every request. Pages
  cannot remove these headers. Check 2 rejects any request carrying them.
  Requiring `POST` means no request type a browser sends without `Origin`
  (navigations, images, scripts, `GET` forms) can trigger a call.
- In addition, a page cannot send `Sbx-Sandbox-Id` cross-origin without a
  CORS preflight, which the daemon never approves (`OPTIONS` gets 405 with
  no CORS headers), and a page does not know any sandbox's id.

### Repeated triggering and MFA prompts

Anyone who can trigger a call can try to make its command show MFA dialogs
over and over. The daemon bounds this:

- Concurrent requests for the same sandbox and call share one run.
- Runs of the same argv never overlap, so one command shows at most one
  dialog at a time even when several calls share it.
- After a failure, such as a dismissed or timed-out dialog, the argv is
  refused for `cooldown_seconds`. A dialog therefore reappears at most once
  per cooldown after each refusal.

A caller can still re-trigger a command that succeeds; commands that prompt
should cache their sessions (as `aws-vault` does) so that a successful run
does not prompt again.

### Stopped sandboxes

`sbx exec` starts a stopped sandbox. The daemon refuses calls for sandboxes
that `sbx ls` does not report as running, so a request cannot start a
stopped sandbox through the daemon. A sandbox that stops after the check but
before the command's own `sbx exec` runs will be started again by that
`sbx exec`; the window is the time between the listing and the command's
`sbx exec`. Commands that must never start a sandbox have to check for
themselves.

### Responses

Responses carry only a status code. No body, no command output, no error
text, no `Retry-After`. All identity and call refusals are the same 404.

## Configuration

Validated strictly at startup: unknown fields, invalid names, empty or
relative argv, missing executables, NUL bytes and out-of-range numbers are
rejected. Sandbox names must not start with `-`, since they are typically
passed to `sbx` in argv. Call names are single path segments
(`[A-Za-z0-9][A-Za-z0-9_.-]{0,63}`).

## Unverified sbx behavior

To be confirmed on the host:

1. The shape of `sbx ls --json`: a top-level array whose entries have
   string `id`, `name` and `status` fields, with `running` as the status of
   a running sandbox. The daemon fails closed otherwise (502 or 404, logged).
2. That `SANDBOX_ID` inside a sandbox equals the `id` that `sbx ls --json`
   reports. The sbx release notes say so; it has not been observed.
3. Whether sandboxes created by older sbx versions have `SANDBOX_ID`.
4. That the sbx proxy forwards `POST` and the `Sbx-Sandbox-Id` header
   unchanged, and adds neither `Origin` nor `Sec-Fetch-*`.
5. That `sbx exec -i` passes stdin through to the command, including EOF.
6. The user and home directory that `sbx exec` runs commands as.
7. How long `sbx ls --json` and a delivery through `sbx exec` take.
