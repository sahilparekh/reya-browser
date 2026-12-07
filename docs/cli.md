# Command line reference

This page lists every `reya-browser` command, its subcommands, flags and exit codes, as the binary
prints them with `-h`, and explains how the browser tools run as commands. Run
`reya-browser help` for the overview, and `-h` (or `--help`) after any command for its own help.

The binary takes a command and its arguments, or a tool name with the tool's arguments as
positional words and flags (see [Tool commands](#tool-commands)).

Flags take one or two dashes (`-json` and `--json` are the same). Most commands that talk to the
background service need it running and use the operator token from the data directory; they say
so when it is not running.

Commands that run tools or the service read the configuration ([configuration.md](configuration.md));
`REYA_BROWSER_HOME` moves every directory (see [paths](#paths)).

## mcp

Serve the browser tools over MCP on stdin and stdout. By default the process runs its own
browser sessions; with `--service` it sends every tool call to the background service instead.
See [mcp.md](mcp.md).

```text
reya-browser mcp [--tools LIST] [--tool-prefix PREFIX] [--structured] [--max-tokens N]
                 [--headless | --headed] [--log-file FILE] [--verbose]
                 [--secrets-file FILE | --secrets-fd N]
reya-browser mcp --service [--tools LIST] [--tool-prefix PREFIX] [--structured]
                 [--log-file FILE] [--verbose]
```

| Flag | What it does |
|---|---|
| `--tools` | tools to expose: `all` or a comma-separated list |
| `--tool-prefix` | prefix for every tool name, for clients that do not namespace tools |
| `--structured` | add the JSON result as structured content |
| `--max-tokens` | default cap on returned page text, in tokens |
| `--headless`, `--headed` | start sessions without or with a window |
| `--log-file` | write diagnostics to this file instead of stderr |
| `--verbose` | log debug details |
| `--secrets-file` | hand over secrets from this JSON file (needs `secrets.source` `host` or `vault+host`) |
| `--secrets-fd` | hand over secrets read from this inherited file descriptor, then closed (default -1: none) |
| `--service` | run every tool call on the background service instead of a browser of this process (sets `mcp.backend` to `service`) |

With `--service` (or `mcp.backend = "service"`), `--headless`, `--headed`, `--max-tokens`,
`--secrets-file` and `--secrets-fd` are usage errors (exit status 2): the service runs the
browsers, and these are its settings. The command does not start the service: while it is not
running, each tool call fails with `SERVICE_UNAVAILABLE` and the server keeps serving. See
[Using the background service](mcp.md#using-the-background-service).

## setup

Add this binary as the MCP server `reya-browser` to the MCP clients found on this machine, or
take it out again. See [getting-started.md](getting-started.md#the-easy-way-reya-browser-setup)
for the clients and the files it changes.

```text
reya-browser setup [--yes] [--dry-run] [--list] [--remove] [--client LIST] [--service] [-- MCP-FLAGS…]
```

| Flag | What it does |
|---|---|
| `--yes` | do not ask before changing files (needed without a terminal; without it and without a terminal nothing changes) |
| `--dry-run` | show what would change and change nothing |
| `--list` | list every client: found or not, set up or not, and its file |
| `--client LIST` | only these clients (comma-separated: `claude-code`, `claude-desktop`, `codex`, `gemini`, `cursor`, `vscode`, `vscode-profile`, `vscode-insiders-profile`, `windsurf`, `zed`, `kiro`), found or not; a missing file is created |
| `--remove` | take the `reya-browser` entry out again |
| `--service` | register `reya-browser mcp --service`, so the clients' tool calls run on the background service (the same as `-- --service`) |

VS Code has two entries, each selectable on its own: `vscode` writes Copilot's
`~/.copilot/mcp-config.json`, and `vscode-profile` (`vscode-insiders-profile` for VS Code
Insiders) writes the profile `mcp.json` in the user folder, which VS Code's older editor-managed
MCP handling reads. Both are set up when the user folder exists.

Arguments after `--` go after `mcp` in the entry, for example `reya-browser setup -- --headless`.
With `--service`, setup also says that the background service has to run (`reya-browser start`).
The entry runs the full path of the binary (a temporary build, such as one from `go run`, gets a
warning). Only the `reya-browser` entry of each file changes; the file is copied to
`FILE.bak-TIME` beside it first and replaced atomically, a symbolic link to it is followed, and a
read-only file or one that cannot be read faithfully is left alone. Claude Code is changed with
`claude mcp add --scope user` and `claude mcp remove --scope user`.

Exit codes: 0 done (or nothing to do, or not confirmed), 1 a client could not be set up, 2 usage
error.

## start

Start the background service (`reya-browser daemon`) detached from the terminal, wait until it
answers, and print where it listens and where its token files are. Token values are never
printed.

| Flag | What it does |
|---|---|
| `--timeout DURATION` | how long to wait for the service to answer (default 10s) |

Exit codes: 0 running (started now or already), 1 it did not come up (the end of its log is
printed), 2 usage error.

## stop

Ask the background service to stop, with the operator token, and wait until it has: running calls
finish, then every session closes.

| Flag | What it does |
|---|---|
| `--force` | kill the service if it has not stopped within the timeout, or does not answer; its browsers are ended at the next start |
| `--timeout DURATION` | how long to wait for the service to stop (default 1m10s) |

Only the process that holds this data directory's daemon lock, and that its state file describes,
is ever signalled.

Exit codes: 0 stopped (or was not running), 1 it is still running, 2 usage error.

## status

Say whether the background service runs for this data directory and, if so, its pid, version,
listeners, token files, log, uptime and session count. It also says when the binary's version
differs from the running service's.

| Flag | What it does |
|---|---|
| `--json` | print the status as JSON |

Exit codes: 0 running and answering, 1 running but not answering (or the token is unreadable),
2 usage error, 3 not running.

## daemon

Run the background service in the foreground: the browser engine and the HTTP API, on a Unix
socket in the run directory and on `server.bind`:`server.port`. One daemon serves a data
directory. SIGINT or SIGTERM stops it gracefully; a second signal stops it at once. Use
[start](#start) to run it in the background.

| Flag | What it does |
|---|---|
| `--exit-ok-if-running` | exit 0 instead of 3 when another daemon already serves this directory (for service managers that restart any failed job) |
| `--log-file FILE` | write diagnostics to this file instead of stderr |
| `--verbose` | log debug details |

Exit codes: 0 stopped, 1 could not start or failed, 2 usage error, 3 another daemon is running.

## service

Run the background service under your own service manager, so it starts at login and restarts
when it fails: a LaunchAgent on macOS, a systemd user unit on Linux. See [service.md](service.md).

```text
reya-browser service install [--allow-root]
reya-browser service uninstall
reya-browser service status [--json]
```

- `install` writes and loads the job; it is safe to repeat. It refuses to run as root unless
  `--allow-root` is given.
- `uninstall` stops the service (closing its sessions) and removes the job file.
- `status` says whether the job is installed, up to date and running.

Exit codes: 0 done (`status`: running), 1 failed (`status`: installed, not running), 2 usage
error, 3 (`status`) not installed.

## dashboard

Sign this machine's browser in to the background service's dashboard: sessions, the live view
(watch, take over, hand back), agents' secret requests and the vault. The command makes a sign-in
link that works once, for two minutes; it takes the operator token, so agents cannot make one.
See [human-in-the-loop.md](human-in-the-loop.md).

```text
reya-browser dashboard [SESSION] [--open] [--signout]
```

| Flag | What it does |
|---|---|
| `SESSION` | open the dashboard on this session |
| `--open` | open the link in your default browser instead of printing it (it is printed only to a terminal) |
| `--signout` | sign every browser out of the dashboard |

Exit codes: 0 done, 1 refused or failed, 2 usage error, 3 the service is not running.

## version

Print the version, commit and build date. `--version` and `-v` do the same.

```bash
reya-browser version
```

## paths

Print the data, config (the `config.toml` path), cache, run and log directories.

```bash
reya-browser paths
```

| | macOS | Linux |
|---|---|---|
| data | `~/Library/Application Support/reya-browser` | $XDG_DATA_HOME/reya-browser (default `~/.local/share/reya-browser`) |
| config | the data directory | $XDG_CONFIG_HOME/reya-browser (default `~/.config/reya-browser`) |
| cache | `~/Library/Caches/reya-browser` | $XDG_CACHE_HOME/reya-browser (default `~/.cache/reya-browser`) |
| run | `<data>/run` | $XDG_RUNTIME_DIR/reya-browser, else `<data>/run` |
| logs | `~/Library/Logs/reya-browser` | `<data>/logs` |

With `REYA_BROWSER_HOME=/abs/path` set, the data and config directories are that path, and cache,
run and logs are its `cache`, `run` and `logs` subdirectories.

## doctor

Check the browser, caches, configuration, vault, profiles and background service. See
[troubleshooting.md](troubleshooting.md#doctor).

```text
reya-browser doctor [--json]
reya-browser doctor --stealth [--headed] [--record-dom] [--timeout 5m] [--json]
```

| Flag | What it does |
|---|---|
| `--json` | print the report as JSON |
| `--stealth` | run the built-in detection suite against the browser sessions would get (about half a minute); see [stealth.md](stealth.md) |
| `--headed` | with `--stealth`: run the browser with a window instead of headless |
| `--record-dom` | with `--stealth`: record every page's DOM as DOM recording does, and check that pages cannot tell |
| `--timeout DURATION` | with `--stealth`: the longest the whole run may take (default 5m0s) |

Exit codes without `--stealth`: 0 no check failed, 1 a check failed. With `--stealth`: 0 no check
fails apart from known limitations, 1 one does, 2 the browser cannot be started or the run cannot
finish.

## update

Replace this binary with the latest release from GitHub Releases, or with a given one. See
[service.md](service.md) for how it works and the daily update check.

```text
reya-browser update [--check] [--version VERSION] [--yes] [--json]
```

| Flag | What it does |
|---|---|
| `--check` | only report: this version, the latest, the install method and what update would do |
| `--version VERSION` | install this release instead of the latest (the only way to install an older one) |
| `--yes` | do not ask before replacing the binary (needed without a terminal) |
| `--json` | print the result as JSON |

Exit codes: 0 done (or nothing to do; with `--check`: up to date), 1 failed, 2 usage error, 3
(`--check`) a newer release is available.

No release is tagged yet, so `update` has not been run against a real release.

## licenses

Print the notices of the data and code the binary bundles (the DB-IP country database and
rrweb). `licences` is accepted too.

## browser

Manage the Chrome for Testing builds kept in the cache. Sessions use an installed Google Chrome or
Chromium first and a cached build when none is found (`browser.source` `auto`); with
`browser.source` `cft` only cached builds are used. A session downloads nothing unless
`browser.auto_install` is true.

```text
reya-browser browser install [stable|beta|dev|canary|MILESTONE|VERSION] [--quiet]
reya-browser browser list [--json]
reya-browser browser prune [--keep N] [--force]
```

| Subcommand and flag | What it does |
|---|---|
| `install` | download, verify and cache Chrome for Testing (default `stable`) |
| `install --quiet` | no progress lines |
| `list` | list the cached builds; `--json` for JSON |
| `prune` | remove cached builds except the newest; a build a running browser uses is always kept |
| `prune --keep N` | how many of the newest builds to keep (default 1) |
| `prune --force` | prune even while the background service runs (builds in use are still kept) |

## secret

Two kinds of subcommand share this name: operator commands that change the vault or answer
requests, and the agent's `secret` tool. See [secrets.md](secrets.md).

```text
reya-browser secret add NAME --domains SITE[,SITE…] [--kind password] [--stdin]
reya-browser secret remove NAME
reya-browser secret provide [SESSION NAME] [--domains SITE,…] [--stdin]
reya-browser secret log [--json] [--limit N]
reya-browser secret strikes
reya-browser secret unlock NAME              (NAME may be * for every secret)
reya-browser secret list                     (the agent tool: also describe and request)
```

`secret add` stores a value in the encrypted vault. It asks for the value without echo, or reads
it from stdin with `--stdin`; the value is never shown again. When the value is short enough to
be found by guessing (digits only, fewer than 12 characters, or one lower-case word) it says so
in one line, without the value: such a secret can be guessed, and can lock itself when a page
happens to show the same text. One-time-code seeds and user names are not judged.

| Flag of `add` | What it does |
|---|---|
| `--domains` | comma-separated sites the secret may be typed into (`example.com`, `*.example.com`) |
| `--any-domain` | allow every site (not recommended) |
| `--kind` | `password` (default), `username`, `api_key`, `totp_seed`, `basic_auth` or `note` |
| `--note` | a note shown to agents |
| `--sessions` | comma-separated session names (or `profile:NAME`) that may use it; empty means any |
| `--embed-origins` | comma-separated origins allowed to embed the login frame, or to open the login page in a window they keep a reference to |
| `--stdin` | read the value from stdin instead of prompting |

`secret remove NAME` deletes a secret from the vault.

`secret provide` answers an agent's request for a secret through the background service. Without
arguments it lists the open requests; with a session and a name it shows the request and asks for
the value. The value is usable only on the sites you confirm. A name that already exists is
refused. Once the value is stored, what the service's running sessions captured before (network
log, console, events, action log) is no longer shown to agents; see
[When the service learns a value](secrets.md#when-the-service-learns-a-value).

| Flag of `provide` | What it does |
|---|---|
| `--domains` | comma-separated sites the value may be typed on; replaces the requested sites |
| `--stdin` | read the value from stdin instead of prompting |

Exit codes of `provide`: 0 provided (or listed), 1 refused or failed, 2 usage error, 3 the
service is not running.

`secret log` shows which secret (by name, never its value) was used, refused, requested or
provided, in which session, on which site, and when, oldest first.

| Flag of `log` | What it does |
|---|---|
| `--json` | print one JSON object per line |
| `--limit N` | show only the last N entries (0: all) |

`secret strikes` lists the secrets that have strikes: how many, when the last one was recorded and
what kind it was. A strike is recorded when a secret's whole value is found outside the secret's
own sites, in the arguments of a tool call, in a page that was already open when the value became
known, in a name or setting an agent gave (see [secrets.md](secrets.md#what-was-already-there)), or in the name of a
cookie a request carried (see [secrets.md](secrets.md#masking)). At `secrets.guess_limit` strikes (default 3) the secret
is locked: it is typed nowhere, and the agent gets `SECRET_LOCKED`. The counts are a file in the
data directory (`secret-strikes.json`), so they outlive sessions and the background service; when
the file cannot be read every secret counts as locked.

`secret unlock NAME` clears the strikes of one secret, and `secret unlock '*'` those of every
secret (this also replaces a file that cannot be read). Only these two commands read or clear the
counts; no agent tool does. Before unlocking a short secret, consider replacing its value: see
[Guessing](secrets.md#guessing).

Exit codes of `strikes` and `unlock`: 0 done, 1 failed, 2 usage error.

The tool subcommands (`list`, `describe`, `request`) work as described under
[Tool commands](#tool-commands) and in [tools.md](tools.md#secret).

## session

Operator commands that pause and resume a session in the background service, and the agent's
`session` tool. See [human-in-the-loop.md](human-in-the-loop.md).

```text
reya-browser session pause SESSION [--private] [--reason TEXT] [--json]
reya-browser session resume SESSION [--json]
reya-browser session takeover SESSION [--reason TEXT] [--json]
reya-browser session handback SESSION [--json]
reya-browser session list                    (the agent tool: also create, get, close,
                                             configure, release and renew)
```

| Subcommand | What it does |
|---|---|
| `pause` | stop the agent driving a session: its running call is stopped and the next ones are refused until you resume; it can still read the page unless `--private` |
| `resume` | end a pause (yours, an automatic one, or the agent's) |
| `takeover` | pause the session and bring its browser window to the front, for you to work in |
| `handback` | end the takeover: the agent carries on |

| Flag | What it does |
|---|---|
| `--private` | (`pause`) hide the page from the agent too: no snapshots, reads or screenshots |
| `--reason TEXT` | (`pause`, `takeover`) what the agent is told |
| `--json` | print the answer as JSON |

Exit codes of the operator subcommands: 0 done, 1 refused or failed, 2 usage error, 3 the service
is not running.

## login

Open a URL in a browser window on a profile (created when missing) for you to sign in. The command
ends once the condition holds and closes the browser, leaving the profile signed in. It runs its
own browser, so the profile must not be in use.

```text
reya-browser login PROFILE URL [--until CONDITION] [--timeout 10m]
```

| Flag | What it does |
|---|---|
| `--until` | when you are signed in: `url_contains:TEXT`, `url_matches:REGEXP`, `title_contains:TEXT` or `cookie:NAME[@SITE]`; without it the command ends when the window leaves the sign-in page |
| `--timeout DURATION` | how long to wait for you (default 10m0s) |

Exit codes: 0 signed in, 1 failed, 2 usage error, 4 the time ran out.

## profile

Operator commands for kept profiles, and the agent's `profile` tool.

```text
reya-browser profile check PROFILE SITE [--cookie NAME]… [--json]
reya-browser profile unmark PROFILE SITE…
reya-browser profile secret-sites PROFILE [--clear SITE…]
reya-browser profile cookies PROFILE [--site HOST]… [--name NAME]… [--format json|netscape] [--values]
reya-browser profile list                    (the agent tool: also get, create, clone,
                                             rename and delete)
```

`profile check` tells whether a profile is still signed in to a site from its cookie database
alone: no browser starts and no cookie value is read. With `--cookie` (or sign-in cookies kept in
the profile's metadata) the answer is exact; without, it is a guess and says "probably". The
profile must not be in use.

| Flag of `check` | What it does |
|---|---|
| `--cookie NAME` | a sign-in cookie name (repeatable, or comma-separated) |
| `--json` | print the answer as JSON |

Exit codes of `check`: 0 live, 1 could not check (unreadable, in use, error), 2 usage error, 3
expired or absent.

`profile unmark PROFILE SITE…` clears the marks left where the agent ran script or rewrote
responses, so secrets are typed there again. `*` clears every site, and also replaces a marks
file that cannot be read. See [secrets.md](secrets.md).

`profile secret-sites PROFILE` lists the sites a secret was typed on in sessions of the profile:
script (`eval`) stays refused on them in its later sessions, because the site's storage may still
hold the value (see [secrets.md](secrets.md#once-a-secret-is-typed)). `--clear SITE…` forgets
sites (`*` for all, which also replaces a file that cannot be read); clear a site only once its
stored data is gone or if you accept the risk. The profile must not be in use. No agent tool or
route reaches either.

`profile cookies` exports a kept profile's cookies while no session uses it. Without `--values` no
cookie value is read: names, hosts, flags and expiry only. With `--values` the output holds the
values in clear text. A summary goes to standard error.

| Flag of `cookies` | What it does |
|---|---|
| `--site HOST` | keep cookies of this host's site (repeatable) |
| `--name NAME` | keep cookies with this name (repeatable) |
| `--format` | `json` (default) or `netscape` (cookies.txt; needs `--values`) |
| `--values` | read and print the cookie values |

## key

API keys for agents on other machines. Keys are kept in the service's data directory and managed
only on that machine. See [remote-access.md](remote-access.md).

```text
reya-browser key create NAME [--expires 30d|2027-01-31] [--cidr NETS] [--tools TOOLS]
                             [--max-sessions N] [--profiles NAMES|*] [--secrets NAMES] [--rate N]
                             [--max-clients N] [--max-streams N] [--front] [--out FILE] [--json]
reya-browser key list [--all] [--json]
reya-browser key revoke ID|NAME
reya-browser key rotate ID|NAME [--out FILE] [--json]
reya-browser key test [--url URL] [--key-file FILE] [--ca FILE]
```

The key is shown once, when it is made or rotated: on stdout, or written to a new file (mode
`0600`) with `--out`. The service keeps only its digest.

| Flag of `create` | What it does |
|---|---|
| `--expires` | when the key stops working: `30d`, `12h`, `2027-01-31` or an RFC 3339 time |
| `--cidr` | addresses or networks the key is accepted from, comma-separated |
| `--tools` | tools the key may call, comma-separated, within `mcp.tools` (default: all the service serves) |
| `--profiles` | persistent profiles the key may use, comma-separated, or `*` (default: none, throwaway sessions only) |
| `--secrets` | vault secrets the key may see and use, comma-separated (default: all) |
| `--rate` | requests per minute (0: `server.key_rate`) |
| `--max-sessions` | sessions the key may have open at once (0 or unset: half of `sessions.max`, at least 1) |
| `--max-clients` | API clients the key may have at once (0: a quarter of the service's) |
| `--max-streams` | event streams the key may have open at once (0: a quarter of the service's) |
| `--front` | a key for a front service that places sessions here (see [multi-node.md](multi-node.md)) |
| `--out FILE` | write the key to this new file instead of stdout |
| `--json` | print the key and its record as JSON |

`list` shows ids, names, status, expiry and limits, never a key; `--all` includes revoked and
expired keys. `revoke` refuses the key from now on. `rotate` gives the same key id a new secret.

`key test` calls the service with a key and says what the key may do.

| Flag of `test` | What it does |
|---|---|
| `--url` | the service's address (default `REYA_BROWSER_URL`) |
| `--key-file` | a file (mode `0600`) holding the key (default `REYA_BROWSER_KEY_FILE`, then `REYA_BROWSER_KEY`) |
| `--ca` | PEM certificates to trust besides the system's (default `REYA_BROWSER_CA_FILE`) |

A key is never taken on the command line.

## node

Make this service a front that places its agents' sessions on other services (nodes). See
[multi-node.md](multi-node.md).

```text
reya-browser node add NAME --url URL --key-file FILE [--ca-file FILE] [--labels k=v,...]
                           [--weight N] [--max-sessions N] [--profiles NAMES]
                           [--dashboard-url URL] [--insecure-http] [--json]
reya-browser node list [--json]
reya-browser node test NAME [--json]
reya-browser node drain NAME
reya-browser node undrain NAME
reya-browser node remove NAME [--force]
```

| Flag of `add` | What it does |
|---|---|
| `--url` | the node's address: `https://host:port` |
| `--key-file` | a file (mode `0600`) holding the node's front key; it is copied into this data directory |
| `--ca-file` | PEM certificates to trust for the node |
| `--labels` | labels sessions can ask for: `k=v,...` |
| `--weight` | the node's share of new sessions, 1 to 100 (default 1) |
| `--max-sessions` | the front's sessions on the node at most (0: the node's limit) |
| `--profiles` | persistent profiles that live on the node, comma-separated |
| `--dashboard-url` | where the node's dashboard is reached |
| `--insecure-http` | allow `http://` to a host that is not loopback (the key crosses the network unencrypted) |
| `--json` | print the node and the check as JSON |

`list` shows each node's state, sessions and labels, never a key. `test` calls the node with its
key and says what it answers. `drain` stops new sessions on a node (its sessions run on) and
`undrain` lifts that. `remove` refuses while the node holds sessions of this front, or cannot be
asked, unless `--force`.

A running service picks up changes to its nodes at once; adding the first node, or removing the
last, takes effect when the service restarts.

## webhook

Webhook endpoints are configured in `config.toml` (see [observability.md](observability.md)).
These commands inspect them and manage their signing key.

```text
reya-browser webhook list          list the configured endpoints (id, scheme and host, events)
reya-browser webhook secret ID     print the signing secret of an endpoint, for its receiver
reya-browser webhook rotate        replace the signing key: every endpoint's secret changes
reya-browser webhook test ID       send a signed webhook.test event through the running service
```

`webhook test` needs the background service and exits 3 when it is not running.

## trace

The action log of what agents did in each session. See [recording.md](recording.md).

```text
reya-browser trace list [--json]
reya-browser trace log SESSION [--last N] [--json]
reya-browser trace export SESSION [--out FILE] [--bodies] [--no-thumbs] [--no-dom]
reya-browser trace dom SESSION [on|off] [--json]
```

| Subcommand | What it does |
|---|---|
| `list` | the recordings kept (newest first), live ones included |
| `log` | a session's entries (by id or name; the newest recording of that name); `--last N` keeps the last N |
| `export` | write a trace archive (`.zip`): action log, screenshots, network log and events; `--bodies` adds text response bodies, `--no-thumbs` and `--no-dom` leave screenshots and the DOM recording out |
| `dom` | show, or turn on or off, the DOM recording of a running session (needs the background service) |

With the background service running, `export` asks it, so a live session's network log and events
are included; otherwise the archive is built from the files on disk.

Exit codes: 0 done, 1 failed, 2 usage error.

## replay

Replay scripts: a task an agent did, kept as steps that run again without a model. See
[recording.md](recording.md).

```text
reya-browser replay list [--json]
reya-browser replay show NAME
reya-browser replay save SESSION NAME [--param NAME=VALUE]… [--from ID] [--to ID] [--last N]
                         [--description TEXT] [--force]
reya-browser replay import FILE [--name NAME] [--force]
reya-browser replay delete NAME
reya-browser replay run NAME [--param NAME=VALUE]… [--json] [--headless | --headed]
```

| Subcommand | What it does |
|---|---|
| `list` | the scripts in the library, with their parameters and the secrets they name (never values) |
| `show` | print a script |
| `save` | make a script from a session's action log; `--param NAME=VALUE` turns a typed value into a parameter, `--from`/`--to` take action ids from `trace log`, `--last N` keeps the last N commands |
| `import` | check a script file and add it to the library |
| `delete` | remove a script from the library |
| `run` | run a script in a new session of this process; a secret parameter takes a reference, such as `--param pass='<secret>NAME</secret>'` |

Names are lowercase with at most one `/`, such as `app.test/invoice`. Nothing is overwritten
without `--force`. `save` and `import` use the background service when it runs.

Exit codes: 0 done, 2 usage error; any other code means the command failed (a run names the step
that stopped it and why).

## help

Print the overview of commands and tools. `--help` and `-h` do the same.

## Tool commands

Every agent tool is also a command: `open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`,
`screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`,
`session`, `profile`, `secret`, `human` and `record` (its `log`, `export`, `save` and `run` actions,
as over MCP and HTTP). A one-shot `record log` sees only the session the command itself starts, so
operators usually use [trace](#trace) and [replay](#replay) instead. `navigate` is accepted for `open`, `extract`
for `read` and `evaluate` for `eval`. [tools.md](tools.md) describes each tool and its arguments.

```bash
reya-browser open https://example.com
reya-browser click @e5
reya-browser fill --fields '{"@e3":"ops@acme.test","@e4":"<secret>PASSWORD</secret>"}' --submit @e5
reya-browser open --help
```

How a command line becomes the tool's arguments:

- Each argument of the tool is a flag, in `--snake_case` or `--kebab-case` (`--wait-until` and
  `--wait_until` are the same).
- Some arguments are also positional, in a fixed order; each tool's `--help` shows them (for
  example `reya-browser fill [target] [value]`).
- Booleans take no value, or `true`/`false`. Objects and arrays take inline JSON, `@file.json`, or
  `-` to read standard input. At most one value can come from standard input.
- `--args JSON` passes the whole argument object at once.
- `--` ends the flags.

Flags every tool command takes:

| Flag | What it does |
|---|---|
| `--json` | print the JSON result envelope instead of the text rendering |
| `--args JSON` | the whole argument object |
| `--headless`, `--headed` | start the session without or with a window (on tools that have no `headless` argument of their own) |
| `--help` | print the tool's flags and examples |

Each tool command runs its own browser engine in this process, whether or not the background
service runs. The session it starts lives only as long as the command, so put several steps on one
page into one `batch` call (see [getting-started.md](getting-started.md#from-the-command-line)).
A persistent profile keeps its state between commands. Set `REYA_BROWSER_VERBOSE=1` to log debug
details to standard error.

Exit codes of tool commands:

| Code | Meaning |
|---|---|
| 0 | the call succeeded |
| 1 | the call failed (any other error code) |
| 2 | usage error, `INVALID_PARAMS` or `UNKNOWN_TOOL` |
| 3 | `SERVICE_UNAVAILABLE`: the browser service could not start |
| 4 | `TIMEOUT`, `WAIT_TIMEOUT` or `NAVIGATION_TIMEOUT` |
| 5 | `SESSION_PAUSED`: a person has control of the session |
| 130 | cancelled (`CANCELLED`, or interrupted with Ctrl-C) |
