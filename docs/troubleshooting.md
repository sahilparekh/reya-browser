# Troubleshooting

This page helps you find out why something does not work: what `reya-browser doctor` checks,
where the logs are, the problems people meet most often (no browser, the Linux sandbox, no
display, the service not starting, tokens), and the most common error codes with what to do about
them. Every error code is listed in [errors.md](errors.md).

## Doctor

Run this first:

```bash
reya-browser doctor
```

It prints one line per check with `OK`, `WARN`, `FAIL` or `SKIP`, and exits 1 when a check fails.
`--json` prints the full report, with details per check.

| Check | What it looks at |
|---|---|
| `config` | the configuration file and environment are valid (the other checks use the defaults when they are not) |
| `directories` | shown only when the data, config, cache, run or log directory cannot be resolved |
| `browser` | which Chrome or Chromium sessions would use, its version and where it came from |
| `libraries` | on Linux, the shared libraries the browser needs |
| `cft` | the Chrome for Testing builds in the cache |
| `vault` | the vault and its key |
| `profiles` | the kept profiles |
| `daemon` | whether the background service runs, and whether its version matches the binary's |
| `geo` | the country database used for proxied sessions |
| `display` | the display headed sessions would use (on Linux: the desktop's or a virtual one) |
| `pool` | the warm pool |
| `update` | the daily update check and whether a newer release is known |
| `remote` | only when remote access is configured: listener settings, the API key file and the TLS certificate's expiry |

On a working macOS machine it looks like this:

```text
OK    config     valid (defaults; no config file)
OK    browser    stable 158.0.8127.108 (system) at /Applications/Google Chrome.app/Contents/MacOS/Google Chrome
SKIP  libraries  only checked on Linux
OK    cft        no build cached (only needed without an installed Chrome)
OK    vault      no vault yet (`reya-browser secret add` creates one)
OK    profiles   no profile yet
OK    daemon     not running (`reya-browser start` starts it)
OK    geo        not downloaded yet; fetched on the first proxied session
OK    display    the macOS display
OK    pool       off (pool.size = 0)
SKIP  update     development build: not compared with releases

no problem found
```

`reya-browser doctor --stealth` is a different check: whether pages can tell the browser is
automated. See [stealth.md](stealth.md).

## Where things are

```bash
reya-browser paths
reya-browser status
```

`paths` prints the data, config, cache, run and log directories ([cli.md](cli.md#paths) lists the
defaults per OS). `status` says whether the background service runs, where it listens, where its
token files and log are, and how many sessions it has.

Logs:

- **Background service:** `daemon.log` in the log directory. `reya-browser start` prints its last
  lines when the service does not come up. Under launchd (macOS) the process's own output goes to
  `service.log` beside it. `reya-browser daemon --verbose` logs debug details.
- **MCP process:** standard error, which most MCP clients show in their logs, or the file given
  with `reya-browser mcp --log-file FILE`. Add `--verbose` for debug details.
- **Tool and operator commands:** standard error. Set `REYA_BROWSER_VERBOSE=1` for debug details.

## No browser, or the wrong one

`BROWSER_NOT_FOUND` means no installed Chrome or Chromium was found and no Chrome for Testing build
is in the cache. Install Google Chrome, or cache Chrome for Testing:

```bash
reya-browser browser install
reya-browser doctor
```

A session never downloads a browser by itself unless `browser.auto_install` is true. To use only
cached builds, set `browser.source = "cft"`; to use only installed browsers, `"system"`. To point
at a particular binary, set `REYA_BROWSER_CHROME_PATH` in the environment of the process that runs
the browser.

`BROWSER_VERSION_UNSUPPORTED` means the browser found is older than Chrome 128. Update it, or run
`reya-browser browser install`.

## The browser does not start on Linux

`BROWSER_LAUNCH_FAILED` carries the reason in its message. The common ones:

- **"its sandbox could not start".** This Linux restricts unprivileged user namespaces
  (`kernel.apparmor_restrict_unprivileged_userns=1`, the default on Ubuntu 23.10 and later), which
  Chrome's sandbox needs. Use the system Google Chrome package, which ships an AppArmor profile, or
  ask an administrator to allow user namespaces for the browser. Reya Browser has no setting that
  turns the sandbox off for a normal user. In containers, see [docker.md](docker.md).
- **"missing shared libraries".** The browser (often a Chrome for Testing build) needs system
  libraries the host lacks; `reya-browser doctor` lists them under `libraries`. Install them, or
  install the Google Chrome package, which pulls them in. `BROWSER_LIBRARIES_MISSING` says the same
  for a downloaded build.
- **"it refuses to run as root with its sandbox on".** Run Reya Browser as a normal user.
- **"the profile is in use by another browser".** Close the other browser that uses the profile,
  or use another profile.

## Headed sessions on a server

A headed session on a Linux machine without a display needs Xvfb, which Reya Browser starts by
itself. Without it the session fails with `DISPLAY_XVFB_NOT_FOUND` and never falls back to
headless. Install it:

```bash
sudo apt-get install xvfb               # Debian, Ubuntu
sudo dnf install xorg-x11-server-Xvfb   # Fedora, RHEL
sudo pacman -S xorg-server-xvfb         # Arch
sudo apk add xvfb                       # Alpine
```

Or start the session headless (`browser.headless = "true"`, `--headless`, or `headless: true` on
`open` and `session`). `DISPLAY_UNAVAILABLE` means `display.mode` is `native` and there is no
display. `reya-browser doctor` shows what headed sessions would use.

## The service does not start

`reya-browser start` prints the end of `daemon.log` when the service exits. Messages you may see:

- **"socket path is N bytes, over the 103 the system takes".** The Unix socket goes in the run
  directory, and that path is too long (common with a deep `REYA_BROWSER_HOME`). Use a shorter
  directory, or set `server.socket` to a shorter path.
- **"socket directory … is a symbolic link".** The socket's directory must not be a symbolic link
  (on macOS `/tmp` is one; use `/private/tmp/...` or another directory).
- **Another daemon is running.** `reya-browser daemon` exits with status 3 when a service already
  serves this data directory. `reya-browser status` shows it.
- **Configuration errors.** An unknown key or a bad value stops the service and names the key,
  with the closest valid one. `reya-browser doctor` reports the same under `config`.

When the TCP port (`server.port`, default 9333) is taken by another program, the service still
starts and serves on its Unix socket only; the log says "the TCP listener is off: the port is in
use", and `start` and `status` show no `http` address. Free the port, or choose another with
`server.port` (0 picks a free port), then restart:

```bash
reya-browser stop && reya-browser start
```

## Tokens and HTTP requests

| Answer | Cause | Fix |
|---|---|---|
| `UNAUTHORIZED` (401) | no token, or a wrong, revoked or expired token or key | send `Authorization: Bearer <token>` with the token from `api-token` in the data directory (`reya-browser status` shows the path) |
| `UNSUPPORTED_MEDIA_TYPE` (415) | a body without `Content-Type: application/json` | add the header |
| `CLIENT_REQUIRED` (400) | the route needs a client id | `POST /v1/clients` once, then send its id in the `X-Reya-Client` header |
| `CLIENT_UNKNOWN` (404) | the client id was never issued, expired (15 minutes idle) or was ended | `POST /v1/clients` again; sessions the old client held were closed |
| `OPERATOR_ONLY`, `AGENT_ONLY` (403) | the route takes the other token | agent routes take `api-token`, operator routes take `operator-token` |
| `FORBIDDEN_ORIGIN` (403) | the request came from a web page (an `Origin` header), or its `Host` is not a loopback name or listed in `server.allowed_hosts` | call the API from a program; add the host name you use to `server.allowed_hosts` |
| `REMOTE_KEY_REQUIRED`, `OPERATOR_LOCAL_ONLY`, `TLS_REQUIRED` (403) | a request from another machine | see [remote-access.md](remote-access.md) |

Token files are created on the service's first start with mode `0600`. Keep them private: the
SDKs refuse a token file that others can read or that is a symbolic link. [http-api.md](http-api.md) describes every route.

## The service runs an older version

After an update, a service that had sessions open keeps running the old binary.
`reya-browser status` then says "version X differs from the running service's Y: restart the
service (stop, then start) to run it", and `doctor` says so under `daemon`. Restart it when its
sessions are done:

```bash
reya-browser stop && reya-browser start
```

See [service.md](service.md) for updates.

## Common error codes

Each error carries a `hint` that says what to do; the table adds context. All codes are in
[errors.md](errors.md).

| Code | What happened | What to do |
|---|---|---|
| `STALE_REF` | the ref is from a removed element, a replaced document or another tab | take a new snapshot of that tab and use its refs |
| `ELEMENT_NOT_FOUND` | a selector or ref matches nothing | take a snapshot and use a ref from it; the hint lists the closest elements |
| `AMBIGUOUS_TARGET` | a selector matches several elements | use one of the refs the hint lists |
| `ELEMENT_COVERED` | another element (often a dialog or cookie banner) receives the click | click the covering element the hint names, or close its dialog, then retry |
| `NOT_VISIBLE` | the element has no visible box | open or scroll to it; it may be in a collapsed section |
| `NOT_ENABLED` | the element is disabled | do the step the page needs first; the hint names required fields still empty |
| `NOT_EDITABLE` | text was sent to something that is not a text field; nothing was typed | click it and pick the option, or use the text box's own ref |
| `WAIT_TIMEOUT` | a wait condition was not met in time | check the page with a snapshot; wait longer or for another condition |
| `NAVIGATION_FAILED` | the browser could not load the address | check the address and the network (or the session's proxy) |
| `NAVIGATION_TIMEOUT` | the page did not respond in time | retry, or open with `wait_until` set to `domcontentloaded` or `none` |
| `DIALOG_OPEN` | a JavaScript dialog blocks the page | answer it with `dialog` (`accept` or `dismiss`) |
| `TAB_HIDDEN` | another tab of a headed window is selected and the window does not have the focus, or the window is minimized; one that other windows cover takes input | restore the window and bring it forward, or set `browser.raise_window = true` |
| `SESSION_NOT_FOUND` | no session of yours has that name or id (it closed, or belongs to another API key) | list sessions with `session` `{"action":"list"}` |
| `SESSION_LEASED` | another live agent holds the session | create your own session; the operator can close it with `DELETE /v1/sessions/{id}?force=true` and the operator token |
| `SESSION_LIMIT` | `sessions.max` sessions run and none can be evicted | close one of yours, or raise `sessions.max` |
| `SESSION_PAUSED` | a person paused the session | wait for the person to resume it (`human` with `action: "wait"` blocks until then) |
| `PROFILE_IN_USE` | the profile is open in another session or browser (possibly another `reya-browser mcp` process) | close that session, or use another profile |
| `SECRET_UNKNOWN` | no secret has that name | `secret` `{"action":"list"}` shows the names; the operator adds one with `reya-browser secret add` |
| `SECRET_DOMAIN_DENIED` | the secret may not be typed on this site | the operator adds the site to the secret's domains (see [secrets.md](secrets.md)) |
| `VAULT_KEY_UNAVAILABLE` | no key source has the vault's key | on a machine without a keyring, set `REYA_BROWSER_VAULT_KEY_FILE` (see [secrets.md](secrets.md)) |
| `TOOL_DISABLED` | the tool is turned off in this server (`mcp.tools`, or the API key's tools) | use another tool, or ask the operator to enable it |
| `INVALID_PARAMS` | the arguments do not match the tool's schema | follow the hint; [tools.md](tools.md) lists each tool's arguments |
| `SERVICE_UNAVAILABLE` | the browser service could not start or is stopping | check `reya-browser paths` and the error before it; retry once it has started again |
