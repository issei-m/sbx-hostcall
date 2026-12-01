# sbx-hostcall

`sbx-hostcall` is a small daemon for macOS hosts (Apple silicon) that lets
Docker Sandboxes (`sbx`) sandboxes trigger host commands that the host's
configuration defines in advance. Typical uses:

- fetch AWS credentials with `aws-vault` and write them into the sandbox
  that asked, for its `credential_process`
- fetch a value with `fnox` and write it into the sandbox
- any other fixed host-side action a sandbox should be able to start

A sandbox sends `POST /<call>` with its `SANDBOX_ID`. The daemon checks with
`sbx ls --json` that the id belongs to a running sandbox, runs the argv
configured for that sandbox and call, and answers with a status code only.
Nothing from the request reaches the command and nothing from the command
reaches the response. Commands that hand data to the sandbox do it
themselves with `sbx exec` (see [Delivering files](#delivering-files)). See
[docs/design.md](docs/design.md) for the design and security model.

## Build

Requires Go 1.26 or later. No dependencies outside the standard library.

```sh
# On the Mac
go build -o ~/.local/bin/sbx-hostcall .

# Cross-compiling from elsewhere
GOOS=darwin GOARCH=arm64 go build -o sbx-hostcall .
```

## Configuration

The configuration is a JSON file, for example
`~/.config/sbx-hostcall/config.json`:

```json
{
  "port": 47801,
  "sbx_path": "/opt/homebrew/bin/sbx",
  "timeout_seconds": 300,
  "cooldown_seconds": 30,
  "env": {
    "PATH": "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin",
    "AWS_VAULT_PROMPT": "osascript"
  },
  "sandboxes": [
    {
      "name": "claude-myproject",
      "calls": {
        "aws": ["/Users/me/.local/bin/sbx-deliver-aws", "claude-myproject", "my-profile"]
      }
    },
    {
      "name": "codex-other",
      "calls": {
        "aws": ["/Users/me/.local/bin/sbx-deliver-aws", "codex-other", "my-profile"]
      }
    }
  ]
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `port` | yes | Port to listen on (always bound to `127.0.0.1`) |
| `sbx_path` | yes | Absolute path to the `sbx` CLI, used for `sbx ls --json` |
| `timeout_seconds` | no | Timeout for each run, including waiting for an identical command; defaults to 300 |
| `cooldown_seconds` | no | How long an argv is refused (429) after it failed or timed out; defaults to 30, 0 disables |
| `env` | no | Environment variables overlaid on the daemon's environment for commands |
| `sandboxes` | yes | Sandboxes allowed to trigger calls |

Each sandbox has:

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | The sbx sandbox name |
| `calls` | yes | Map from call name to argv; `argv[0]` must be an absolute path to an executable |

Commands run without a shell, so write each argument as a separate array
element; `~`, `$VAR` and globs are not expanded. The daemon does not tell a
command which sandbox triggered it, so put the sandbox name in argv when the
command needs it. stdin and stdout are `/dev/null`; only the exit status
counts.

Identical commands (same argv) run one at a time, and requests for a call
that is already running wait for that run instead of starting another, so a
burst of requests shows one MFA prompt, not many. After a failure the argv
cools down for `cooldown_seconds`. Results are never cached.

Every call must be harmless when triggered at any time by its own sandbox or
by any host process; see [docs/design.md](docs/design.md#security).

The file is validated strictly at startup: unknown fields, invalid names,
empty or relative argv, missing executables and sandbox names starting with
`-` are rejected.

## Running

```sh
sbx-hostcall serve -config ~/.config/sbx-hostcall/config.json [-debug]
```

The daemon binds the port and serves; it registers nothing with sbx. Sandbox
names are resolved from ids on every request, so sandboxes may be created,
stopped and recreated freely. Restart the daemon after changing the
configuration.

The daemon logs one line per request (time, sandbox, call, status, duration,
and a reason for refusals) to stderr. Sandbox ids and command output are
never logged. Command stderr is discarded unless `-debug` is given, in which
case it is logged.

SIGINT or SIGTERM stops the daemon: it stops accepting requests and kills
running commands.

### Responses

Every response is a bare status code with an empty body.

| Status | Meaning |
| --- | --- |
| 204 | The command exited with status 0 |
| 403 | Unexpected `Host` header, or a browser request (`Origin` or `Sec-Fetch-*` present) |
| 404 | Missing, malformed or unknown sandbox id, sandbox not running or not configured, or no such call |
| 405 | Method other than `POST` |
| 429 | The command failed recently and is cooling down |
| 502 | The command failed, or `sbx ls --json` failed |
| 503 | The daemon is shutting down |
| 504 | The command timed out |

The log tells which of the 404 cases applied.

## Network policy

The daemon does not change sbx network policy. Allow each configured sandbox
to reach the port:

```sh
sbx policy allow network --sandbox <name> localhost:<PORT>
```

Do not allow the port for sandboxes that are not in the configuration.

## Delivering files

A call's command can deliver data into its sandbox with `sbx exec -i`,
writing a temporary file and renaming it so that readers never see a partial
file. For example, `~/.local/bin/sbx-deliver-aws` on the host:

```bash
#!/bin/bash
# Usage: sbx-deliver-aws <sandbox> <aws-vault profile>
# Writes credential_process JSON to ~/.sbx-hostcall/aws inside the sandbox.
set -euo pipefail
sandbox=$1 profile=$2
creds=$(aws-vault export --format=json "$profile")
printf '%s' "$creds" | sbx exec -i --no-progress "$sandbox" sh -c '
  set -eu
  umask 077
  dir="$HOME/.sbx-hostcall"
  mkdir -p "$dir"
  tmp=$(mktemp "$dir/.aws.XXXXXX")
  trap "rm -f \"\$tmp\"" EXIT
  cat > "$tmp"
  mv -f "$tmp" "$dir/aws"
'
```

The credentials stay out of argv and the environment of every process; only
pipes carry them. The daemon answers 204 only after the script exits, so the
file is in place when the sandbox's request returns. The daemon refuses
calls for sandboxes that are not running, but `sbx exec` itself starts a
stopped sandbox; see [docs/design.md](docs/design.md#stopped-sandboxes).

## Sandbox side

A small helper, for example `~/.local/bin/hostcall` inside the sandbox:

```sh
#!/bin/sh
# Usage: hostcall <call>
exec curl -fsS --max-time 360 -o /dev/null -X POST \
  -H "Sbx-Sandbox-Id: $SANDBOX_ID" "http://host.docker.internal:47801/$1"
```

`--max-time 360` covers the daemon's default timeout of 300 seconds plus up
to 30 seconds for `sbx ls`. `SANDBOX_ID` is set by sbx in every sandbox.

AWS credentials via `credential_process`, in `~/.aws/config`:

```ini
[default]
credential_process = sh -c '"$HOME/.local/bin/hostcall" aws && cat "$HOME/.sbx-hostcall/aws"'
```

A value as an environment variable, assuming a call `foo` that delivers
`~/.sbx-hostcall/foo`:

```sh
"$HOME/.local/bin/hostcall" foo && export FOO="$(cat "$HOME/.sbx-hostcall/foo")"
```

## Running under launchd

launchd does not load shell profiles, so set anything the commands need
(`PATH`, tool-specific variables) in the configuration's `env` map. launchd
does not expand `~`, so use absolute paths.

`~/Library/LaunchAgents/com.github.issei-m.sbx-hostcall.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.github.issei-m.sbx-hostcall</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/me/.local/bin/sbx-hostcall</string>
    <string>serve</string>
    <string>-config</string>
    <string>/Users/me/.config/sbx-hostcall/config.json</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
  <key>ThrottleInterval</key>
  <integer>30</integer>
  <key>StandardErrorPath</key>
  <string>/Users/me/Library/Logs/sbx-hostcall.log</string>
</dict>
</plist>
```

```sh
# Load and start
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.github.issei-m.sbx-hostcall.plist

# Restart, e.g. after editing the configuration
launchctl kickstart -k gui/$(id -u)/com.github.issei-m.sbx-hostcall

# Stop and unload
launchctl bootout gui/$(id -u)/com.github.issei-m.sbx-hostcall

# Logs
tail -f ~/Library/Logs/sbx-hostcall.log
```

With `KeepAlive` set to restart only on failure, launchd restarts the daemon
if it exits with an error, for example because the port is taken.

The daemon runs `sbx ls --json` on requests and your commands may run
`sbx exec`, so the `env` map must give them what `sbx` needs under launchd. If
requests get 502 and the log shows `cannot resolve the sandbox id`, run
`sbx ls --json` with the same environment to see why.
