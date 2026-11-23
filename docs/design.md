# sbx-hostcall design

## Purpose

Docker Sandboxes (`sbx`) isolate agents from the host, but some secrets must
still reach them: AWS credentials from `aws-vault`, values from `fnox`, and so
on. `sbx-hostcall` lets a sandbox ask the macOS host to run a command that the
host's configuration fixes in advance, and returns the command's stdout.

The configuration maps each sandbox to a set of named calls, and each call to
a fixed argv. A request selects only the call name. The query, the body and
every header other than the token are ignored and never reach the command.

Out of scope, left to the operator and the host:

- how the returned values are used inside the sandbox
- authentication the commands themselves perform on the host, such as MFA
  prompts

## Architecture

```
sandbox X: curl -H "Authorization: Bearer $SBX_HOSTCALL_TOKEN" http://host.docker.internal:<PORT>/<call>
  -> sbx host-side proxy
       - network policy: localhost:<PORT> is allowed only for configured sandboxes
       - custom secret scoped to X: replaces the placeholder in X's request headers with X's real token
  -> sbx-hostcall on 127.0.0.1:<PORT>
       token -> sandbox X -> call -> run the configured argv -> return its stdout
```

- **Plain HTTP.** All TCP traffic of a sandbox goes through the sbx proxy on
  the host, and host services are reachable only via `host.docker.internal`,
  which the proxy rewrites to `localhost`. The real token therefore travels
  only between the proxy and the daemon, inside the host.
- **Secret host is `localhost`.** The proxy matches custom secrets' `--host`
  against the rewritten `localhost`, so a secret registered for
  `host.docker.internal` is never substituted and every request gets 401.
- **One port for all sandboxes**, bound to `127.0.0.1` only. The token
  identifies the sandbox.
- **Request checks**, in order: `Host` must be `host.docker.internal:<PORT>`
  or `localhost:<PORT>` (403); method must be `GET` (405); the token must
  match a sandbox (401); the call must exist for that sandbox (404). An
  unauthenticated request learns nothing about which calls exist.
- **Command execution.** No shell, stdin from `/dev/null`, the daemon's
  environment overlaid with the configured `env`, each command in its own
  process group. A single timeout (300 s by default) covers the request,
  including time spent waiting for an identical command; on timeout or
  shutdown the whole process group is killed. Runs of the same argv are
  serialized so that one aws-vault profile prompts for MFA only once at a
  time; different commands run concurrently. Stdout over 1 MiB is an error.
  Nothing is cached.
- **Logging.** One line per request (time, sandbox, call, status, duration).
  Tokens and command output are never logged; command stderr is discarded
  unless `-debug` is set.

## Authentication and tokens

On every start, for each configured sandbox, the daemon:

1. generates 32 bytes from `crypto/rand`, encoded as unpadded base64url;
2. picks the placeholder: the configured one, else the one already registered
   for `SBX_HOSTCALL_TOKEN` in the sandbox's scope (read with `sbx secret ls
   --json --sandbox <name>`), else none, so that sbx generates one. A
   configured placeholder that differs from the registered one fails that
   sandbox before anything is changed;
3. registers the token with `sbx secret set-custom --sandbox <name> --host
   <secret_host> --env SBX_HOSTCALL_TOKEN --value-stdin [--placeholder <p>]`,
   passing it on stdin without a trailing newline and never through argv,
   environment variables or files, and logs the placeholder, reading it back
   if sbx generated it;
4. keeps only the token's SHA-256 digest mapped to the sandbox. Incoming
   tokens are hashed and compared in constant time against every entry.

Startup order is bind, register, serve. If the port cannot be bound, nothing
is registered, so a second instance cannot overwrite the tokens of a running
one. A token is valid only while the daemon that created it runs; a restart
registers every sandbox again. A sandbox whose registration fails is logged
and left out; if none succeeds the daemon exits. The daemon never changes sbx
network policy; the operator allows `localhost:<PORT>` per configured sandbox.

### Callers

| Caller | Outcome |
| --- | --- |
| The target sandbox | Gets its own calls |
| Another configured sandbox | Gets only its own calls. Another sandbox's placeholder is not substituted in its traffic, so 401 |
| An unconfigured sandbox | Blocked by network policy |
| Someone who learns a placeholder | Useless to them, because substitution happens only in that sandbox's traffic |
| Regular Docker containers and other host processes | No token, so 401 |
| The LAN | The daemon listens on loopback only |
| Browsers | Rejected by the Host check and the required Authorization header |

## Token management options

1. **Regenerate at every start and update the custom secrets.** Adopted; the
   tool does this automatically.
2. **Keep a fixed token in the macOS Keychain.** The fallback if custom secret
   updates do not reach running sandboxes. Rotate it together with sandbox
   restarts.
3. **Derive tokens from a master key and the sandbox name.** Deferred; the
   open questions are where to keep the master key and how to rotate it.

## Unverified sbx behavior

To be tested on the host:

1. ~~Whether substitution happens for plain HTTP to `host.docker.internal`, and
   whether `--host` is matched against `host.docker.internal` or the rewritten
   `localhost`.~~ Verified: substitution happens for plain HTTP, and `--host`
   is matched against the rewritten `localhost`. With `host.docker.internal`
   the placeholder reaches the daemon unchanged.
2. Whether a `--sandbox`-scoped secret is never substituted in other
   sandboxes' traffic. This is the sole premise of the authentication.
3. Whether `--host` accepts a port.
4. Whether adding or updating a secret reaches a running sandbox, both the
   environment variable and the substitution, without a restart. Partly
   verified: the environment variable is set only when a sandbox is created;
   a secret added later does not appear even after a stop and start.
5. Whether the placeholder stays the same across updates. Partly verified:
   without `--placeholder` sbx generates a new one, and `set-custom` fails
   with "custom secret env ... already exists in scope ... with placeholder
   ..." when the env is already registered under another placeholder. Hence
   the daemon reuses the registered placeholder. That `set-custom` under the
   same placeholder updates the value is reported in
   docker/sbx-releases#230 but not yet confirmed here.
6. Whether secrets can be registered for stopped sandboxes.
7. ~~Which `Host` header value actually arrives.~~ Verified: `localhost:<PORT>`.
