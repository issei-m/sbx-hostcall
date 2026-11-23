# sbx-hostcall

`sbx-hostcall` is a small daemon for macOS hosts (Apple silicon) that lets
Docker Sandboxes (`sbx`) sandboxes ask
the host to run commands that the host's configuration defines in advance,
typically to obtain credentials or secrets, for example:

- `aws-vault export --format=json <profile>` for an AWS `credential_process`
- `fnox get FOO`

A sandbox calls `GET /<call>` over HTTP and receives the command's stdout. The
request only selects a call by name; nothing else from the request reaches the
command. See [docs/design.md](docs/design.md) for the design and security model.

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
  "env": {
    "PATH": "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin",
    "AWS_VAULT_PROMPT": "osascript"
  },
  "sandboxes": [
    {
      "name": "claude-myproject",
      "calls": {
        "aws": ["/opt/homebrew/bin/aws-vault", "export", "--format=json", "my-profile"],
        "foo": ["/opt/homebrew/bin/fnox", "--config", "/Users/me/myproject/fnox.toml", "get", "FOO"]
      }
    },
    {
      "name": "codex-other",
      "placeholder": "sbx-hostcall-codex-other",
      "calls": {
        "aws": ["/opt/homebrew/bin/aws-vault", "export", "--format=json", "my-profile"]
      }
    }
  ]
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `port` | yes | Port to listen on (always bound to `127.0.0.1`) |
| `sbx_path` | yes | Absolute path to the `sbx` CLI |
| `secret_host` | no | Value passed to `sbx secret set-custom --host`; defaults to `localhost`, which the sbx proxy matches after rewriting `host.docker.internal` |
| `timeout_seconds` | no | Timeout for each request, including waiting for an identical command; defaults to 300 |
| `env` | no | Environment variables overlaid on the daemon's environment for commands |
| `sandboxes` | yes | Sandboxes allowed to call the daemon |

Each sandbox has:

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | The sbx sandbox name |
| `placeholder` | no | Placeholder to register the token under. Defaults to the one already registered for the sandbox, or one sbx generates on first registration. Must not contain `{rand}` |
| `calls` | yes | Map from call name to argv; `argv[0]` must be an absolute path to an executable |

Commands run without a shell, so write each argument as a separate array
element; `~`, `$VAR` and globs are not expanded. Identical commands (same
argv) run one at a time, so two sandboxes sharing an aws-vault profile do not
trigger two MFA prompts at once. Results are never cached.

The file is validated strictly at startup: unknown fields, invalid names,
empty or relative argv, missing executables and values starting with `-` that
would be passed to `sbx` are rejected.

## Running

```sh
sbx-hostcall serve -config ~/.config/sbx-hostcall/config.json [-debug]
```

On every start the daemon binds the port, then for each configured sandbox
looks up the placeholder already registered for it, generates a fresh token
and registers it with

```sh
sbx secret ls --json --sandbox <name>
sbx secret set-custom --sandbox <name> --host <secret_host> --env SBX_HOSTCALL_TOKEN --value-stdin [--placeholder <placeholder>]
```

The placeholder stays the same across restarts: the configured `placeholder`
if set, else the one already registered, else one sbx generates on the first
registration. sbx refuses to register `SBX_HOSTCALL_TOKEN` again under a
different placeholder, so a configured `placeholder` that differs from the
registered one is reported and that sandbox is skipped; remove `placeholder` from the
configuration, or remove the registered secret with `sbx secret rm`. Each
`registered sandbox` log line shows the placeholder.

Inside the sandbox, `SBX_HOSTCALL_TOKEN` holds the placeholder, which the sbx
proxy replaces with the real token on the way out. sbx sets the variable only
when a sandbox is created, not when it is restarted, so a sandbox created
before its first registration does not have it; set it yourself to the
placeholder from the log (see [Sandbox side](#sandbox-side)). Tokens are valid only while the
daemon that created them runs. A sandbox whose registration fails is logged
and skipped; the daemon exits if none succeeds. Restart the daemon after
changing the configuration and whenever a sandbox was skipped, for example
because it did not exist yet.

The daemon logs one line per request (time, sandbox, call, status, duration)
to stderr. Tokens and command output are never logged. Command stderr is
discarded unless `-debug` is given, in which case it is logged.

SIGINT or SIGTERM stops the daemon: it stops accepting requests and kills
running commands.

### Responses

| Status | Meaning |
| --- | --- |
| 200 | The command's stdout (`application/octet-stream`) |
| 401 | Missing or unknown token |
| 403 | Unexpected `Host` header |
| 404 | No such call for this sandbox |
| 405 | Method other than `GET` |
| 502 | The command failed or wrote more than 1 MiB to stdout |
| 503 | The daemon is shutting down |
| 504 | The command timed out |

## Network policy

The daemon does not change sbx network policy. Allow each configured sandbox
to reach the port:

```sh
sbx policy allow network --sandbox <name> localhost:<PORT>
```

Do not allow the port for sandboxes that are not in the configuration.

## Sandbox side

Use `curl` with `--max-time 330`, which is longer than the daemon's default
timeout of 300 seconds.

If the sandbox was created before the daemon first registered it,
`SBX_HOSTCALL_TOKEN` is not set. Set it to the placeholder shown in the
daemon's `registered sandbox` log line, for example in
`/etc/sandbox-persistent.sh`. The placeholder is not a secret:

```sh
export SBX_HOSTCALL_TOKEN=sbx-cs-xxxxxxxxxxxxxxxx
```

AWS credentials via `credential_process`:

```sh
aws configure set credential_process "sh -c 'exec curl -fsS --max-time 330 -H \"Authorization: Bearer \$SBX_HOSTCALL_TOKEN\" http://host.docker.internal:<PORT>/aws'"
```

A value as an environment variable, for example in `/etc/sandbox-persistent.sh`:

```sh
export FOO="$(curl -fsS --max-time 330 -H "Authorization: Bearer $SBX_HOSTCALL_TOKEN" http://host.docker.internal:<PORT>/foo)"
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

With `KeepAlive` set to restart only on failure, launchd retries when the
daemon exits because no sandbox could be registered (for example, when the
sbx daemon is not up yet at login).
