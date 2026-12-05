# The background service

This page covers running Reya Browser as a long-lived background service: starting and stopping it, having your
service manager run it at login, where it keeps its files, updating the binary, and the daily update check and how
to turn it off.

The service (also called the daemon) runs the browser sessions and serves the [HTTP API](http-api.md) on a Unix
socket and a loopback TCP port. Several agents and programs can share it, sessions survive between agent runs, and
it is what the dashboard, the SDKs, remote access, the warm pool and multi-node setups need. A stdio
`reya-browser mcp` process does not need it: it runs its own browsers inside that process (see [MCP](mcp.md) and
[Concepts](concepts.md#service)).

## Start, stop and check it

```bash
reya-browser start     # start it in the background and wait until it answers
reya-browser status    # pid, version, listeners, uptime and sessions (--json)
reya-browser stop      # let running calls finish, close every session, then stop
reya-browser daemon    # run it in the foreground instead (SIGINT or SIGTERM stops it)
```

`start` prints where the service listens and where its token files are; token values are never printed. One
service serves a data directory: a second `start` reports the one already running.

`stop` asks the service to stop with the operator token and waits (`--timeout`, default 1m10s). With `--force`, a
service that has not stopped within the timeout, or does not answer, is killed; its browsers are ended at the next
start.

`daemon` takes `--log-file`, `--verbose` and `--exit-ok-if-running` (exit 0 instead of 3 when another daemon
already serves the directory, for service managers that restart any failed job).

To stop the service on its own after a quiet period, set `server.idle_exit` (for example `"30m"`): it stops after
that long without sessions or clients. The default, `0`, never stops.

### Exit codes

| command | 0 | 1 | 2 | 3 |
|---|---|---|---|---|
| `start` | running (started now or already) | it did not come up (the end of its log is printed) | usage error | |
| `stop` | stopped, or was not running | it is still running | usage error | |
| `status` | running and answering | running but not answering, or the token is unreadable | usage error | not running |
| `daemon` | stopped | could not start, or failed | usage error | another daemon is running |
| `service` | done (`status`: running) | failed (`status`: installed, not running) | usage error | (`status`) not installed |
| `update` | done, or nothing to do (`--check`: up to date) | failed | usage error | (`--check`) a newer release is available |

## Run it under your service manager

`reya-browser start` runs the service until it is stopped or the machine restarts. To have it start at login and
come back after a crash, let your own service manager run it:

```bash
reya-browser service install     # macOS: a LaunchAgent; Linux: a systemd user unit
reya-browser service status      # installed, up to date, running (--json)
reya-browser service uninstall   # stop it (closing its sessions) and remove the job
```

- **macOS:** `~/Library/LaunchAgents/ai.reya.browser.plist`, loaded into your login session
  (`launchctl bootstrap gui/<uid>`), so headed browsers can open windows. It needs a login at the screen; over SSH
  alone, use `start`.
- **Linux:** `~/.config/systemd/user/reya-browser.service`, enabled and started with `systemctl --user`. A user unit
  stops when your last login session ends; `loginctl enable-linger $USER` keeps it running without one. Where
  `systemctl --user` cannot reach a user manager (logged in through `su`, many containers), install says so and
  changes nothing.

How the job behaves:

- It runs `reya-browser daemon` from the path you ran `reya-browser` by (a package manager's link in `bin` is kept,
  not resolved to the versioned file behind it). Install warns when that path is in a temporary directory or looks
  versioned, and `service status` says when the job's binary no longer exists.
- It restarts the service when it fails, not when it stops normally: `reya-browser stop` stops it until the next
  login or `service install`. When a service started by hand already runs, the job does not keep retrying.
- Its log is `daemon.log` in the log directory; on macOS the process's own output goes to `service.log` beside it.
- The job file holds no token, key or password. Only the variables that move the data, config and cache directories
  (`REYA_BROWSER_HOME`, XDG_DATA_HOME, XDG_CONFIG_HOME, XDG_CACHE_HOME) are copied into it; put other
  settings in `config.toml`. In particular, a vault key given by environment variable is not passed on: on a host
  without a keyring, see [Secrets](secrets.md#the-vault-key).
- `service install` is safe to repeat: an unchanged job is left alone (and started if it was stopped), a changed
  one is reloaded and restarted. It refuses to run as root, where the browser would have to run without its
  sandbox, unless you pass `--allow-root`, and it refuses while a service started with `reya-browser start` is
  running.

This page describes macOS and Linux. Windows support is new: the README's [Windows](../README.md#windows) section lists what differs there.

## Where it keeps its files

```bash
reya-browser paths
```

| directory | macOS | Linux |
|---|---|---|
| data (profiles, vault, tokens, recordings, downloads) | `~/Library/Application Support/reya-browser` | `$XDG_DATA_HOME/reya-browser` (default `~/.local/share/reya-browser`) |
| config (`config.toml`) | the data directory | `$XDG_CONFIG_HOME/reya-browser` (default `~/.config/reya-browser`) |
| cache (Chrome for Testing, country database) | `~/Library/Caches/reya-browser` | `$XDG_CACHE_HOME/reya-browser` (default `~/.cache/reya-browser`) |
| run (socket, pid, lock) | `run` in the data directory | `$XDG_RUNTIME_DIR/reya-browser`, else `run` in the data directory |
| logs | `~/Library/Logs/reya-browser` | `logs` in the data directory |

On macOS, `~/.config/reya-browser/config.toml` is read too when the data directory holds no `config.toml`.

`REYA_BROWSER_HOME=/some/absolute/path` puts everything under one directory: data and config in it, and `cache`,
`run` and `logs` below it. Use it to run a second, separate service, or in containers. Every directory is created
with mode `0700`, and a directory that is a symlink is refused.

The agent token (`api-token`) and the operator token (`operator-token`) are created in the data directory on first
start, mode `0600`, unless `server.api_token_file` and `server.operator_token_file` (or the token values) are set.
See [Concepts](concepts.md#operator-and-agent).

## Update the binary

```bash
reya-browser update --check            # this version, the latest release, and what update would do
reya-browser update                    # replace this binary with the latest release (asks first)
reya-browser update --yes              # without asking (needed without a terminal)
reya-browser update --version v0.2.0   # a given release; the only way to install an older one
```

`update` downloads the release archive for your OS and architecture and its `checksums.txt` from GitHub Releases
over HTTPS, and uses the archive only when its SHA-256 matches. Anything else (a mismatch, a missing entry, a
truncated or oversized download, an archive entry with an unsafe path) stops it with the binary untouched. Releases
are not signed yet, so no signature is checked.

The new binary is written beside the old one and renamed over it, so the path always holds a complete binary; the
previous one stays as `reya-browser.old`, and is put back if the new one does not start. A symlink to the binary is
kept and the file behind it replaced. `update` never uses sudo: if the binary's directory is not writable it says so
and changes nothing. Two updates of one binary never run at once.

Installed with Homebrew, npm, pip, pipx or `go install`, `update` prints the command that upgrades it and changes
nothing. In a container (update the image) or a development build it explains why and changes nothing.

If the background service runs with no session open, `update` restarts it on the new binary: through launchd or
systemd when `service install` set it up, or with `start` when `start` started it. A service started another way
(`reya-browser daemon` in a terminal, say) is left alone. With sessions open it leaves the old version running and
says so; `reya-browser status` and `doctor` show when the service's version differs from the binary's. Restart it
with `reya-browser stop` and `reya-browser start` when its sessions are done.

`--json` prints the result as JSON.

No release has been tagged yet, so self-update has not yet been exercised against a real published release; until
the first release exists, `update` on a source build only explains that it is a development build.

## The update check

The background service (`start`, `daemon`, `service install`) checks once a day, at a random minute, whether a newer
release exists, and only shows it: `status` and `doctor` then say a newer version is available. It never downloads
or installs anything. One-shot commands and `reya-browser mcp` never check.

The check is one plain HTTPS GET whose only header is the User-Agent `reya-browser/<version>`, with no id, host
name or usage data:

- `update.channel = "stable"` (the default): `https://github.com/sahilparekh/reya-browser/releases/latest`, without
  following its redirect (the redirect names the latest release).
- `update.channel = "beta"`: the GitHub API's release list,
  `https://api.github.com/repos/sahilparekh/reya-browser/releases?per_page=30`. Only `beta` ever offers a
  pre-release; the channel applies to `update` too.

If the service's environment sets HTTPS_PROXY (or https_proxy; NO_PROXY is honoured), the request goes through
that proxy. GitHub sees your IP address (or the proxy's), as for any download. The result is kept in
`update-check.json` in the data directory; failures are silent, and a failed check also waits a day.

**To turn it off,** set this in `config.toml`:

```toml
[update]
check = false
```

or set `REYA_BROWSER_NO_UPDATE_CHECK=1` where you run `reya-browser start` or `daemon`. A service set up with
`service install` does not get your shell's variables: use the config key there.

`REYA_BROWSER_REPO=owner/name` (as for `install.sh`) takes releases from another GitHub repository. It is read from
your own environment only, never from an agent's request.
