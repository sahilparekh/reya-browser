# Reya Browser

**A lightweight, stealthy, multi-session browser that AI agents can drive.**
One Go binary. Uses the Chrome you already have. Secrets never reach the model.

> ⚠️ **Pre-alpha.** Under active development; nothing below is usable yet.

## What it will do

- **Agent-first interface:** an MCP server with a small set of tools (`open`, `snapshot`, `click`, `fill`, `batch` …),
  compact accessibility snapshots with stable `@eN` refs, and one round trip per action → observation.
- **Multi-session:** isolated sessions and persistent named profiles that stay logged in across runs, with leases so
  agents never take over each other's browsers.
- **Single point of contact:** each session's network traffic, console, downloads and events, queryable live or exported as HAR.
- **Secrets stay out of context:** agents type `<secret>NAME</secret>`. The real value comes from an encrypted local
  vault, is typed only on allowed sites, and is masked in every output, including screenshots. In a screenshot,
  text the page draws into a canvas, an image or a video cannot be recognised and is not masked.
- **Popups, Google sign-in (FedCM), uploads, downloads and dialogs** handled through CDP, with no OS screen automation.
- **Stealthy by design:** real Chrome, clean CDP usage, consistent identity, human-like input, per-session proxies
  whose exit country sets the session's time zone and language.
- **Polite by default:** requests are paced per site and back off when a site answers 429 or 503. Bot checks,
  CAPTCHAs and login walls are recognised and handed to a human, never bypassed.
- **Human in the loop:** pause, live view, takeover and resume for CAPTCHAs, 2FA and logins.
- **macOS and Linux** (Apple Silicon, Intel, x86_64, ARM64).

## Install (planned)

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
claude mcp add reya-browser -- reya-browser mcp
```

## Updating

```bash
reya-browser update --check   # this version, the latest release, and what update would do
reya-browser update           # replace this binary with the latest release (asks first; --yes for scripts)
reya-browser update --version v0.2.0   # a given release; the only way to install an older one
```

`update` downloads the release archive for your OS and architecture and its `checksums.txt` from GitHub Releases
over HTTPS, and uses the archive only when its SHA-256 matches; anything else (a mismatch, a missing entry, a
truncated or oversized download, an archive entry with an unsafe path) stops it with the binary untouched. Releases
are not signed yet, so no signature is checked. The new binary is written beside the old one and renamed over it,
so the path always holds a complete binary; the previous one stays as `reya-browser.old`, and is put back if the
new one does not start. A symlink to the binary is kept and the file behind it replaced. `update` never uses sudo:
if the binary's directory is not writable it says so and changes nothing. Two updates of one binary never run at
once.

Installed with Homebrew, npm, pip, pipx or `go install`, `update` prints the command that upgrades it and changes
nothing; in a container (update the image) or a development build it explains why and changes nothing.

If the background service runs with no session open, `update` restarts it on the new binary: through launchd or
systemd when `service install` set it up, or with `start` when `start` started it. The stop is asked for only
while the service is idle, so a session opened at that moment keeps it running. A service started another way
(`reya-browser daemon` in a terminal, say) is left alone. After the restart `update` reports the version that
actually came back. With sessions open it leaves the old version running and says so; `reya-browser status` and `doctor` show when the service's version differs from the binary's. Restart
it with `reya-browser stop` and `reya-browser start` when its sessions are done.

Exit codes: 0 done or nothing to do (with `--check`: up to date), 1 failed, 2 usage error, 3 (`--check`) a newer
release is available. `--json` prints the result as JSON.

**Update check (privacy).** The background service (`start`, `daemon`, `service install`) checks once a day, at a
random minute, whether a newer release exists, and only shows it: `status` and `doctor` then say "a newer version X
is available: run reya-browser update". It never downloads or installs anything. The check is one plain HTTPS GET
whose only header is the User-Agent `reya-browser/<version>`, with no id, host name or usage data:

- `update.channel = "stable"` (the default): `https://github.com/sahilparekh/reya-browser/releases/latest`, without
  following its redirect (the redirect names the latest release).
- `update.channel = "beta"`: the GitHub API's release list,
  `https://api.github.com/repos/sahilparekh/reya-browser/releases?per_page=30`.

If the service's environment sets `HTTPS_PROXY` (or `https_proxy`; `NO_PROXY` is honoured), the request goes
through that proxy. GitHub sees your IP address (or the proxy's), as for any download. The result, with the
channel it came from, is kept in `update-check.json` in the data directory; failures are silent, and a failed
check also waits a day. One-shot commands and `reya-browser mcp` never check. **To turn it off**, set
`check = false` under `[update]` in `config.toml`, or set `REYA_BROWSER_NO_UPDATE_CHECK=1` where you run
`reya-browser start` or `daemon` (a service set up with `service install` does not get your shell's variables: use
the config key there). The channel applies to `update` too; only `beta` ever offers a pre-release.
`REYA_BROWSER_REPO=owner/name` (as for `install.sh`) takes releases from another GitHub repository; it is read
from your own environment only, never from an agent's request.

## Build from source

```bash
go build ./cmd/reya-browser
go test ./...
./reya-browser doctor            # check the browser, caches, configuration and vault
./reya-browser doctor --stealth  # can pages tell the browser is automated? (about half a minute)
./reya-browser browser install   # only on hosts without Chrome: cache Chrome for Testing
```

`doctor --stealth` starts the browser your configuration would give a session (the same binary, launch flags,
persona, identity hook, input driver and protocol policy) in a temporary profile it removes afterwards, and runs the
built-in detection suite against it. The probe pages are served by a local test site inside the command; nothing
is fetched from other sites, and your profiles are not touched. It runs headless unless you pass `--headed`,
which opens a window instead (on Linux without a display, on a virtual display as configured under `display.*`,
or it says why it cannot). It prints a line per check group with its counts, then every failed check with what the
page observed and whether it is a known limitation; `--json` prints the full report. Exit status: 0 when no check
fails apart from known limitations, 1 when one does, 2 when the browser cannot be started or the run does not
finish within `--timeout` (5 minutes by default). A configured `proxy.default` is not used for the run.

### Headed browsers on Linux servers

A headed (windowed) browser is harder for sites to tell from a person's than a headless one. On a Linux machine
without a display, a headed session gets a virtual X display: Reya Browser starts Xvfb itself (install it with
`apt-get install xvfb`, `dnf install xorg-x11-server-Xvfb`, `pacman -S xorg-server-xvfb` or `apk add xvfb`), sized
like the session's persona screen, and stops it when the last session using it ends. Ask for headed sessions with
`browser.headless = "false"`, or set `display.mode = "virtual"`. Without Xvfb a headed session fails to start with
`DISPLAY_XVFB_NOT_FOUND`; it never falls back to headless. `display.size` (`auto` or e.g. `1920x1080`),
`display.depth` (24) and `display.share` (true) tune it; `reya-browser doctor` shows what headed sessions would use
and `reya-browser status` lists running virtual displays. No window manager is run.

### Running as a service

`reya-browser start` runs the background service until it is stopped or the machine restarts. To have it start at
login and come back after a crash, let your own service manager run it:

```bash
reya-browser service install     # macOS: a LaunchAgent; Linux: a systemd user unit
reya-browser service status      # installed, up to date, running (--json)
reya-browser service uninstall   # stop it (closing its sessions) and remove the job
```

- **macOS:** `~/Library/LaunchAgents/ai.reya.browser.plist`, loaded into your login session (`launchctl bootstrap
  gui/<uid>`), so headed browsers can open windows. It needs a login at the screen; over SSH alone, use `start`.
- **Linux:** `~/.config/systemd/user/reya-browser.service`, enabled and started with `systemctl --user`. A user unit
  stops when your last login session ends; `loginctl enable-linger $USER` keeps it running without one. Where
  `systemctl --user` cannot reach a user manager (logged in through `su`, many containers), install says so and
  changes nothing.
- The job runs `reya-browser daemon` from the path you ran `reya-browser` by (a package manager's link in `bin`
  is kept, not resolved to the versioned file behind it). Install warns when that path is in a temporary
  directory or looks versioned, and `service status` says when the job's binary no longer exists.
- The job restarts the service when it fails, not when it stops normally: `reya-browser stop` stops it until the
  next login or `service install`. When a service started by hand already runs, the job does not keep retrying
  (systemd: `RestartPreventExitStatus`; launchd: the daemon's `--exit-ok-if-running` exits 0). Its log is
  `daemon.log` in the log directory (`reya-browser paths`); on macOS the process's own output goes to
  `service.log` beside it.
- The job file holds no token, key or password. Only the variables that move the data, config and cache
  directories (`REYA_BROWSER_HOME`, `XDG_DATA_HOME`, `XDG_CONFIG_HOME`, `XDG_CACHE_HOME`) are copied into it; put
  other settings in `config.toml`.
- `service install` is safe to repeat: an unchanged job is left alone (and started if it was stopped), a changed
  one is reloaded and restarted, also when an earlier install wrote the file but failed before the service
  manager took it up. It refuses to run as root, where the browser would have to run without its sandbox, unless you
  pass `--allow-root`, and it refuses while a service started with `reya-browser start` is running.

### Docker

The image holds the binary, Debian's Chromium (the same package on amd64 and arm64), Xvfb for headed sessions,
fonts (Latin, CJK, colour emoji) and `tini` as process 1, which forwards signals and reaps orphaned browser
processes. The service runs as the unprivileged user `rb` (uid 10001). Everything it keeps is in the volume `/data`
(`REYA_BROWSER_HOME`): `config.toml`, the token files, the vault, profiles, recordings and logs, in a `0700`
directory. Nothing secret is in the image.

```bash
mkdir -p secrets && (umask 077 && head -c 32 /dev/urandom | base64 > secrets/vault-key)
sudo chown 10001:10001 secrets/vault-key       # Linux hosts only; see "Vault key" below
docker compose up -d --build                   # compose.yaml: nothing published
docker compose exec reya-browser reya-browser status
docker compose exec reya-browser reya-browser doctor
```

A container started with `docker run` needs the same settings as `compose.yaml`: `--shm-size=1g`,
`--security-opt seccomp=docker/seccomp-chrome.json` (Docker reads the profile on the client, so give a path on the
machine where you run `docker`; in `compose.yaml` the relative path is resolved by the compose client against the
compose file's directory), a volume on `/data` (a host directory mounted there must belong to uid 10001; the
entrypoint stops with a message saying so otherwise), and `--stop-timeout 90` so sessions can
close before Docker kills the service. Stop it with `docker compose stop`, which asks the service to close its
sessions and stop. `reya-browser stop` inside the container also ends the service and the container with it, but
the compose file's `restart: unless-stopped` then starts it again. The health check runs `reya-browser status`.

**Reaching the API.** The service listens on loopback and checks the `Host` header, and in a container that
loopback is the container's own: a port published with `-p` arrives on the container's network interface, not on
its loopback, so with the defaults nothing outside the container reaches the API. Three ways in:

1. **Inside the container (the default).** `docker compose exec reya-browser reya-browser …` runs any command,
   and `docker compose exec -T reya-browser reya-browser mcp` serves MCP on stdin and stdout to a client on the
   host (`claude mcp add reya-browser -- docker compose -f /path/to/compose.yaml exec -T reya-browser reya-browser mcp`).
   Like `reya-browser mcp` anywhere, it runs its own browser sessions in that process.
2. **Published to the host's loopback (opt-in).** `docker compose -f compose.yaml -f compose.expose.yaml up -d`
   makes the service listen on the container's interface (`server.bind = 0.0.0.0`, `server.allow_remote = true`)
   and publishes it as `127.0.0.1:9333` on the host only. The service accepts that only with both tokens set
   explicitly, so the opt-in names two token files, which the image's entrypoint creates on first start (random,
   `0600`, never printed). Every request still needs a token. The `Host` header must be a loopback name, which is
   what a client on the host sends, or `reya-browser`, which `server.allowed_hosts` adds for agents on the compose
   network (`http://reya-browser:9333`). Any container on that network can connect and try; none gets in without
   the agent token. The dashboard stays refused on this listener unless you also set
   `REYA_BROWSER_DASHBOARD_ALLOW_REMOTE=true`. To the service these requests come from other machines, so the
   opt-in also sets `server.insecure_remote` (plain HTTP, acceptable on the host's loopback and a private compose
   network) and `server.agent_token_remote` (the agent token is accepted from there). The operator token is not
   accepted through the port: run operator commands with `docker compose exec`. Publishing on `0.0.0.0` or
   on another machine's network is possible, and it puts a browser that holds your sign-ins one credential away
   from that network: use API keys and TLS for that (see "Remote access and API keys").
3. **Host networking (Linux).** With `network_mode: host` the container's loopback is the host's, and the
   defaults work unchanged: the same exposure as installing the binary on the host.

**Tokens.** Without the opt-in, the service creates `api-token` (the agent token) and `operator-token` in `/data`
on first start, `0600`, owned by `rb`. With it, the agent token is `/agent-token/agent-token`, in a volume of its
own that an agent container can mount read-only without seeing `/data` (it must run as uid 10001 to read the
file; see the example `agent` service in `compose.expose.yaml`), and the operator token is `/data/operator-token`.
The operator rarely needs the operator token itself: `stop`, `dashboard`, `secret provide`, `session …` and
`webhook …` run inside the container read it there (`docker compose exec reya-browser reya-browser stop`). To copy a
token to a client on the host, `docker compose exec reya-browser cat /agent-token/agent-token` prints it to your
terminal only. Tokens are never build arguments, environment variables or image layers, and the service never
writes them to its log (`docker logs`). Passing a token as `REYA_BROWSER_API_TOKEN` also works, but environment
variables show in `docker inspect`; prefer the files.

**Vault key.** Without an OS keyring, the vault takes its key from `REYA_BROWSER_VAULT_KEY_FILE`, which
`compose.yaml` points at a secret mounted from `secrets/vault-key`. Keep the key off the data volume (the vault
refuses a key file inside it): a backup of `/data` alone then holds only ciphertext. The service accepts the file
only when it belongs to `rb` with mode `0600` or `0400`, or to root without write access for others. Without
Swarm, Compose mounts a file-backed secret straight from the host file, and the `uid`, `gid` and `mode` given in
`compose.yaml` may be ignored: on Linux the file in the container keeps the host file's owner and mode. So on
Linux give the host file to uid 10001 yourself (`sudo chown 10001:10001 secrets/vault-key`, mode `0600` or
`0400`). Docker Desktop shows a bind-mounted file as the container user's. Store secrets with
`docker compose exec reya-browser reya-browser secret add NAME --domains SITE`.

**Chrome's sandbox.** Chrome isolates its renderers with user, PID and network namespaces. Docker's default
seccomp profile refuses the calls that create them, and Chrome then does not start (`its sandbox could not
start`). `docker/seccomp-chrome.json` is Docker's default profile (from moby, Apache-2.0) with one rule added that
allows `clone` and `unshare` with namespace flags; nothing else changes. The trade-off: every process in the
container may create user namespaces, which exposes more of the kernel to code running there, in return for
keeping Chrome's renderer sandbox, so that a compromised page is still confined inside the container. Hosts that
restrict unprivileged user namespaces further (Ubuntu 23.10 and later, with
`kernel.apparmor_restrict_unprivileged_userns=1`) also refuse them inside containers; allow them with that sysctl
set to 0 or with an AppArmor profile for the container that permits `userns`. The alternatives are worse:
`seccomp=unconfined` lifts every seccomp restriction, and running the container as root makes the service add
`--no-sandbox` (it warns, and pages can detect it). The project has no setting that turns the sandbox off for a
normal user.

**Shared memory.** Docker gives a container 64 MB of `/dev/shm`. Below 512 MiB the service adds
`--disable-dev-shm-usage`, which works but is one more thing pages can notice, so the compose file sets
`shm_size: 1gb`.

**Headed sessions.** Sessions are headless unless asked otherwise (there is no display in the container). With
`REYA_BROWSER_BROWSER_HEADLESS=false` or `REYA_BROWSER_DISPLAY_MODE=virtual`, the service starts Xvfb itself, as
on any Linux server.

**Building.** `docker build -t reya-browser .` builds for the machine's architecture;
`docker buildx build --platform linux/amd64,linux/arm64 .` builds both. `VERSION`, `COMMIT` and `DATE` build
arguments stamp the version; never pass a secret as a build argument, since build arguments stay in the image's
history. `docker/smoke-test.sh IMAGE` starts an image with the network opt-in and checks it end to end; CI runs it.

### Remote access and API keys

With the defaults the service listens on loopback and a Unix socket, and nothing below changes anything. To let
agents on other machines use it, give each one an API key and turn on TLS:

```bash
reya-browser key create ci-runner --expires 90d --cidr 10.20.0.0/16 --max-sessions 2
reya-browser key create scraper --tools open,snapshot,read,click --out /secure/place/scraper.key
reya-browser key list                     # ids, names, status, expiry and limits; never a key
reya-browser key rotate ci-runner         # a new secret for the same key id
reya-browser key revoke scraper           # refused from now on
reya-browser key test --url https://browser.example.com:9333 --key-file scraper.key
```

```toml
[server]
bind = "0.0.0.0"
allow_remote = true                     # with api_token and operator_token (or their files) set
tls_cert = "/etc/reya-browser/cert.pem" # PEM; reloaded when the files change
tls_key = "/etc/reya-browser/key.pem"
allowed_hosts = ["browser.example.com"] # the Host clients use
key_rate = 600                          # requests per minute per key, unless the key sets its own
```

**Keys.** A key looks like `rbk_<16 hex id>_<43 characters>`: 256 random bits after a public id. It is shown
once, when it is made or rotated, on stdout alone (or written to a new `0600` file with `--out`); the service keeps
only its SHA-256 digest in `api-keys.json` in the data directory (`0600`; a key file others can read, or a link,
turns every key off until it is fixed). Agents send it as `Authorization: Bearer <key>`, the same header as the
token. Client commands read it from `--key-file`, `REYA_BROWSER_KEY_FILE` or `REYA_BROWSER_KEY`, never from the
command line. Key ids appear in logs, the action log's caller, events and metrics; the keys themselves nowhere.

**What a key may do.** Every key has the agent role: the agent routes and tools, never the operator's (dashboard
sign-in, secret answers, recordings, replays, metrics, webhooks, stop) and never anything about keys, which only
`reya-browser key` on the service's machine manages, nor replay scripts, which this machine's agents share.
Restrictions, all optional: `--expires` (`30d`, `12h`, a date or an RFC 3339 time), `--cidr` (addresses or
networks it is accepted from; a request whose client address cannot be established is refused), `--tools`
(within `mcp.tools`, in batches too), `--profiles` (persistent profiles it may use, or `*`; by default a key gets
throwaway sessions only), `--secrets` (the only vault secrets it may describe, request and type; it may then not
list the vault; by default all), `--rate`, and its share of the service: `--max-sessions` (default half of `sessions.max`), `--max-clients` and
`--max-streams` (default a quarter of the service's). All keys together leave a quarter of the sessions, clients
and event streams (at least one) to callers on this machine. A key's limits are read from the key file on each
request. Files in `uploads.allowed_roots` can be uploaded by keys' agents too; leave it empty when serving keys.

**Keys are kept apart.** Sessions made with a key belong to it: to other keys and to this machine's agent token
they do not exist (`SESSION_NOT_FOUND`), in every route and tool, lists included. Clients belong to the credential
that made them. At the session limit a key makes room only among its own idle sessions, and this machine's callers
only among sessions of no key. Session names are shared, so a name another key uses (including `default`) is
reported as taken. The operator (CLI, dashboard) sees every session and the key that made it.

**Revoking, rotating, expiry.** The running service sees changes to the key file at once. A revoked or expired
key's next request is refused, its running calls are cancelled, its clients and event streams end and its sessions
close. A rotated key's old secret stops working, and the calls and event streams made with it end; its clients and
sessions stay, for the new secret (a client id alone is no credential). If the key file cannot be read (a wrong
mode or owner, a damaged file), every key is refused until it is fixed, but nothing is ended: `reya-browser
status`, `doctor` and the log say why.

**Transport.** A listener beyond loopback must use TLS (`server.tls_cert` and `server.tls_key`, TLS 1.2 or later)
or say `server.insecure_remote = true`, which the service logs loudly at start; otherwise it does not start, and
plain-HTTP requests from other machines get `TLS_REQUIRED`. Behind a reverse proxy, list it in
`server.trusted_proxies`. Every request from a listed proxy counts as remote, with or without forwarding headers
(local clients use the Unix socket or another loopback address). The client's address is the right-most
`X-Forwarded-For` entry that is not itself a trusted proxy (ports and `[IPv6]` are understood), else the
`Forwarded` header's `for=`, else `X-Real-IP`; when none can be read the address is unknown, keys restricted by
`--cidr` are refused, and such requests are counted apart for lockouts. HTTPS is what `X-Forwarded-Proto` (else
`Forwarded` `proto=`) says, and the service cannot tell the proxy's value from one the client sent, so the proxy
must set or overwrite it (nginx: `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;`, which overwrites). Forwarding headers from any other peer are not
believed: the request counts as remote, and its client is the peer, or unknown when the peer is on this machine.
Without forwarding headers, a connection from a loopback address that is not a listed proxy is local, so a tunnel
that ends on this machine (`ssh -L`, `kubectl port-forward`, a proxy in TCP mode) gives its users local trust;
declare such a forwarder's address in `server.trusted_proxies` or do not run one.

**Tokens from other machines.** The agent token is accepted from other machines only with
`server.agent_token_remote = true`, the operator token only with `server.operator_remote = true`; otherwise
they get `REMOTE_KEY_REQUIRED` and `OPERATOR_LOCAL_ONLY`. Requests from this machine work as before.

**Limits.** Each key has a request budget (`RATE_LIMITED`, with `Retry-After`). A source address (an IPv6 /64)
that sends 10 refused credentials in 10 minutes is locked for 15 minutes: its refused credentials are answered
`AUTH_LOCKED`. A valid key or token from that address still works, so a guesser behind the same NAT or container
gateway locks nobody out (keys hold 256 random bits, so a lock only limits noise, not a feasible search; tokens
need 16 characters at least, and long random ones are best). This machine is never locked. Past 300 refusals a
minute in all, failing requests are answered `AUTH_LOCKED` too. Every refused
credential gets the same `UNAUTHORIZED` answer, whether it was unknown, wrong, revoked or expired; the reason is
in the log, the `auth.failed` event and `reya_api_auth_refused_total`.

**Events and metrics.** `key.created`, `key.rotated`, `key.revoked`, `key.expired` (from a running service),
`auth.failed` (per source, at most once a minute) and `auth.locked`; they carry ids, names and addresses only and
can be sent to webhooks. Metrics: `reya_api_keys_active`, `reya_api_key_requests_total{key}`,
`reya_api_auth_refused_total{reason}`, `reya_api_rate_limited_total{scope}`. `GET /v1/auth` tells a caller which
credential it used and, for a key, its limits. `reya-browser doctor` checks these settings, the key file and the
certificate's expiry.

**The dashboard** stays on this machine's loopback listener, and requests through a trusted proxy count as remote.
Serving it to other machines needs `dashboard.allow_remote = true`, and then TLS: the sign-in link is made with
the operator token on the service's machine. Over HTTPS (the service's own, or a trusted proxy's) its cookie is
`Secure` and the live view connects with `wss://`.

### Several machines behind one address

One service, the **front**, can place its agents' sessions on other services, the **nodes**, and forward every
call about a session to the node that runs it. Agents keep talking to the front alone: the same HTTP API, MCP
tools and SDKs, with nothing to know about nodes. With no node configured nothing of this exists and nothing
changes.

A node is an ordinary service set up for remote access (see above: TLS, `server.bind`, `server.allow_remote`) with
a **front key** made on it. On each node:

```bash
reya-browser key create front-1 --front --out /secure/place/front-1.key
reya-browser start
```

Copy the key file to the front (keep it `0600`), with the node's CA certificate if its certificate is not signed by
a CA the front trusts. On the front:

```bash
reya-browser node add node-1 --url https://node-1.example.com:9333 --key-file front-1.key --ca-file node-1-ca.pem \
  --labels region=eu --dashboard-url https://node-1.example.com:9333/dashboard
reya-browser node add node-2 --url https://node-2.example.com:9333 --key-file front-2.key --weight 2 --max-sessions 8
reya-browser node list                # state, sessions, labels; never a key
reya-browser stop && reya-browser start   # the first node makes the running service a front
```

```toml
[cluster]
local = true            # the front may run sessions itself too (default true); false: nodes only
health_interval = "5s"  # how often each node is checked, 1s to 5m
```

`reya-browser node -h` lists every flag. `node test NAME` calls the node with its key and says what it answers.
`node drain NAME` stops new sessions on a node (its sessions run on) and `node undrain NAME` lifts it; `node remove
NAME` refuses while the node holds sessions of this front, or cannot be asked, unless `--force`; a removed node's
routes go and the front ends the clients it had there. A running front picks up these changes at once; adding the
first node, or removing the last, takes effect when it restarts. Only the background service (`reya-browser start`,
whose HTTP API agents use) is a front: a stdio `reya-browser mcp` process runs its own browsers and never reaches
nodes.

**One key per front.** Each front needs front keys of its own. A front sends a random id of its own (the
`Reya-Front` header; kept in its data directory as `front-id`), and a node refuses a second front on the same key
with `FRONT_KEY_IN_USE` (409) while the first used it in the last 10 minutes or holds sessions there. Fronts do not
chain: a service that has nodes refuses a front key with `FRONT_KEY_IN_USE` too.

**The node's key** is copied into the front's data directory (`nodes/<name>.key`, `0600`, in a `0700` folder; a file
others can read, or a link, is refused) and is printed, logged and returned by nothing. It is sent only to the
node's address: over HTTPS (TLS 1.2 or later, the system's CAs plus `--ca-file`; there is no way to skip
verification), or plain HTTP to a loopback address, or to another address only with `--insecure-http`. Redirects
are not followed and no proxy from the environment is used.

**Placement.** `POST /v1/sessions` on a front also takes `"node"` (a node's name, or `"local"` for the front itself)
and `"node_labels"` (`{"region":"eu"}`: only nodes with these labels). Otherwise, and for sessions an unnamed call
or a default name creates, the front picks among the nodes that are up, not draining, match the labels, can run a
window when one is asked for, and have room, the one with the fewest sessions for its weight and capacity. A
persistent profile goes to the node that has it (or that `--profiles` pins it to), and nowhere else. With
`cluster.local = true` the front runs the session itself when no node fits and no labels were asked for. When
nothing fits the call fails with `NO_NODE_AVAILABLE` and says why (unreachable, draining, full, no matching
labels, no window possible). A session never moves: when its node does not answer, calls fail with
`NODE_UNREACHABLE` and the session is not made again elsewhere. Concurrent creates are counted as they are placed,
so neither a key's limit nor a session name can be passed by racing.

**Routing.** Every call about a session, over HTTP or MCP, batches and replay runs included, runs on its node and
its result comes back as the node gave it, errors included; a cancelled call is cancelled on the node. Unnamed
calls go where the caller's last session is. `GET /v1/sessions` and `session(action="list")` ask every node and
name each session's node (`"node"`); when a node does not answer, its sessions are missing, the list says so in
`unreachable_nodes` and a `cluster.partial` notice. Profile lists do the same. Event streams through the front
relay the node's events with the node's ids as cursors (`Last-Event-ID` resumes); when the connection to a node
drops the relay resumes after the last event it passed on, and when the node restarted or stays unreachable the
stream ends with an `event: gap` saying why. Calls that name no session and make none (`secret`, `record`,
`human`, events) follow the session they name, or the caller's last one, and never make a session. With
`cluster.local = false` the front answers nothing from its own vault, profiles, replay library or sessions: only
session and profile lists are its own (merged from the nodes), and a call that names no session of the caller's
on a node gets `SESSION_NOT_FOUND`.

**Bounds.** A result larger than 64 MiB is refused with `RESULT_TOO_LARGE`, and the front holds at most 512 MiB of
node answers at once (beyond that calls get `SERVICE_UNAVAILABLE`; retry). A node answer that sends nothing for 2
minutes, or an event stream silent (pings included) for 90 seconds, is dropped as a failed node. A forwarded call
with no deadline of its own ends after 30 minutes. A relayed event line may be at most 1 MiB and an event 4 MiB;
past that the stream from that node is treated as failed. Text a node reports (states, names, versions, errors) is
stripped of control characters before it is shown or logged, and sessions whose names or ids carry them are not
routed.

**Tenancy.** The front applies its own keys' tools, profiles, secrets and session limits, across all nodes (a
key's `--max-sessions` counts its sessions everywhere; by default half of the nodes' and the front's capacity).
To a node, every call of the front comes with the front key and a `Reya-Tenant` header: `local` for the front's
own machine's agents, else the id of the front's API key. The node keeps each tenant apart as it keeps keys
apart (the node's tenant is the front key's id and the label), and counts them together against the front key's
own limits: sessions share the front key's bound, while its clients and event streams are shared out per tenant
(each tenant gets at most the key's own client or stream limit, and the other tenants always leave room for
`local`: a quarter of that limit, at least one). On the
front, one tenant may hold at most 64 clients per node. Only a key made with `--front` may send the header, and it must: any other credential that sends
it, and a front key that sends none or one that is not 1-64 characters of `a-z`, `0-9`, `_` and `-`, gets
`TENANT_NOT_ALLOWED`. A front key has the agent role and nothing more. One API key's sessions do not exist for
another key or for the front's agent token, by name or id, on the front as on its nodes. When a key of the front
is revoked, expires or is removed, its sessions on every node are closed too (retried until the node answers), and
a rotated key's calls in flight end.

**What stays on the node.** Browsers, profiles, the vault and host secrets, downloads, recordings, traces,
replays, human takeover, secret requests and the live view are the node's, with its operator. Secret
placeholders are resolved on the node: the front never sees a value. A secret request waits for the node's
operator; the front's operator routes for a session on a node (hand-over of secrets, pause, resume, takeover,
handback, close) answer `SESSION_ON_NODE` with the node's name and dashboard, since operator actions are never
sent to a node with the front's (agent) key. `reya-browser node list`, `reya-browser status` and the operator's
`/health` (its `cluster` member) show each node's state and the front's sessions waiting there for a person or a
secret. Recording and replay calls run on the session's node, with that node's replay library; the front's own
library is used only by sessions the front runs itself. Every operator route under `/v1/sessions/{id}` answers
`SESSION_ON_NODE` for a session on a node.

**Health.** The front checks each node every `cluster.health_interval` with its key (`GET /v1/auth`, which tells a
front key the node's sessions, limit and the sessions it runs for the front). A node is down after two failed
checks in a row and up again after two good ones; while it is down the checks back off up to a minute. When a
node's service restarts its sessions are gone: calls naming them fail with `SESSION_NOT_FOUND` saying so. A front
that restarts finds its sessions again on the nodes (from the nodes' first answers only, and only for keys it
still has; sessions of keys it no longer has are closed); the sessions of agents that were connected when it stopped
are closed with their clients, as on a single service, and released sessions stay.

**Events and metrics.** `node.up`, `node.down`, `node.draining` and `node.restarted` (they name the node and carry
counts and reasons; agents never see them; they can be sent to webhooks). Metrics, on the front's operator-only
`/metrics`: `reya_node_up{node}`, `reya_node_draining{node}`, `reya_node_sessions{node}`,
`reya_node_calls_total{node,outcome}`, `reya_node_errors_total{node,kind}`,
`reya_node_health_checks_total{node,outcome}`, `reya_node_call_duration_seconds{node}` and
`reya_node_conflicts_total{node}`. A node's report is believed only about itself: a session it claims that the
front routes to another node (same id or name for that key) is ignored, logged as a warning and counted in
`reya_node_conflicts_total`.

**Dashboard.** The front's dashboard lists the sessions on nodes ("On nodes": session, node, state, tenant) with a
link to each node's dashboard (`--dashboard-url`); live view, takeover and secrets for them are on that node's
dashboard.

**Limits.** Progress notifications and questions to a person (MCP elicitation) of a forwarded call are not
relayed: a forwarded call runs as the node's HTTP API runs it, and a call that needs a person waits for the node's
operator or fails with the node's error.
At most 64 nodes. An `api-keys.json` that holds a front key cannot be read by releases from before front keys.

### Dashboard and live view

The background service serves a small web dashboard on its loopback listener (`/ui` on the service's TCP port).
It is plain HTML, CSS and JavaScript built into the binary. It loads nothing from other hosts and needs no build step.
It is the operator's side of the service, for the person at the machine. Agents cannot open it.

```bash
reya-browser dashboard --open          # open the dashboard in your default browser
reya-browser dashboard work --open     # open it on the session "work"
reya-browser dashboard                 # print the sign-in link (only to a terminal)
reya-browser dashboard --signout       # sign every browser out
```

- **Sessions:** every session with its profile, engine, proxy, state, pause and its reason, the agent that holds it,
  and a small picture of its tab.
- **Live view:** watch a session's tab as it happens, in a headless session too. **Take over** pauses the session
  for you, so agents are refused while you work. Your mouse, wheel, keys and pasted text then go to the page.
  **Hand back** resumes the session.
  - **A session that is already paused:** taking control (of a sign-in an agent asked you to finish, say) keeps
    that pause, and its waiting agent carries on once you hand it back. From then on the pause is yours: the
    agent cannot resume it, cancel it or close the session under you.
  - **Privacy:** with `live.private_takeover` the pause also hides the page from agents until it ends.
  - **Letting go without handing back:** if you release control, or close the dashboard, the session stays
    paused, with nobody in control, until someone resumes it. The dashboard, the `session pause` command and the
    agent's `human` status all say so.
  - **`hitl.max_pause`:** when it is set, it bounds such a pause as it bounds others. An expired pause that the
    agent started is lifted; an expired takeover lets the session close once it is idle. A pause never expires
    while a person is in control of it.
- **Secret requests:** answer an agent's request for a secret. The value goes from the form straight to the vault
  (or the session's in-memory secrets) and is never shown again.
- **Vault:** add, change and delete secrets and the sites each may be typed on. No page shows a stored value.

How it is kept from agents:

- **Sign-in:** a browser signs in with a link that works once, within two minutes. Only the operator token makes
  that link, and agents never hold it. The link is printed only to a terminal, or opened in your browser with `--open`.
- **Cookie:** the sign-in sets an HttpOnly, SameSite=Strict cookie for `/ui`. The service keeps its digest in memory
  only, so restarting the service signs every browser out.
- **No tokens:** every dashboard route refuses bearer tokens, the agent token and the operator token alike.
- **Other web pages:** requests from other pages are refused, using `Origin`, `Sec-Fetch-Site` and a custom header.
- **Connections:** the dashboard answers only connections to the loopback listener, unless
  `dashboard.allow_remote = true`.
- **Frames:** live frames go only to the dashboard's WebSocket. They are not events, they are not stored, and no
  tool or agent route returns them.

The live view uses the browser's own screencast, with each frame acknowledged at the configured rate. It does not
resize the page, focus the window or run any script in the page. Configuration:

```toml
[dashboard]
enabled = true          # serve /ui on the service's TCP listener
allow_remote = false    # serve it on non-loopback listeners too

[live]
fps = 10                # frames per second at most (1-30)
quality = 60            # JPEG quality (10-95)
max_width = 1280        # frame size bound, in pixels
max_height = 800
max_viewers = 5         # viewers of one session
private_takeover = true # events captured while you have a session are kept from agents
```

### Webhooks

The service can send selected events to HTTP endpoints you configure, for example to page you when an agent is
waiting for a person. Endpoints are configuration only: no agent tool, agent route or agent command can add,
change, list or test them, and the service has no route that changes them.

```toml
[webhooks]
urls = ["https://hooks.example.com/reya"]   # https (http only to loopback unless allow_http); no user:pass@
events = ["session.*", "stealth.wall"]       # names or globs; empty means the default set
allow_http = false
timeout = "10s"          # one attempt, answer included (1s-60s)
max_attempts = 8         # tries per event (1-20)
queue_size = 1000        # events waiting per endpoint (1-100000)
```

Events that can be sent: `session.created`, `session.ready`, `session.closed`, `session.crashed`, `session.paused`,
`session.resumed`, `session.pause_expired`, `stealth.wall` (a CAPTCHA, bot check or sign-in wall), `download.done`,
`download.failed`, `secret.requested`, `secret.provided`, `display.failed`, `browser.crashed`, `browser.restarted`,
`browser.unresponsive`, `tab.crashed`, `profile.force_closed`, and for API keys `key.created`, `key.rotated`,
`key.revoked`, `key.expired`, `auth.failed`, `auth.locked`, and for a front `node.up`, `node.down`,
`node.draining`, `node.restarted`. The default set is `session.ready`,
`session.closed`, `session.crashed`, `session.paused`, `session.resumed`, `session.pause_expired`,
`stealth.wall`, `download.done`, `secret.requested`, `display.failed` and `browser.crashed`. High-volume events
(network, console, tabs, leases) cannot be chosen; a pattern that selects nothing that can be sent is refused.

Each delivery is a `POST` whose body is the event exactly as the event bus stored it
(`{"seq","session","tab","type","ts","data"}`), with every secret value already replaced by `[secret:NAME]`; it is
masked once more just before it is sent. Events captured while a person had a session under a private pause are
never sent. Headers:

| header | value |
|---|---|
| `Reya-Signature` | `t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>." + body)>` |
| `Reya-Event-Type` | the event type, or `webhook.test` |
| `Reya-Event-Id` | `<run>-<seq>`, unique across restarts of the service |
| `Reya-Delivery` | random id of the delivery, the same on every retry of it |
| `Reya-Attempt` | attempt number, from 1 |
| `Reya-Webhook-Id` | the endpoint's id (`wh_…`, derived from its URL) |

To verify, compute the HMAC over the exact body bytes with the endpoint's secret, compare it in constant time with
every `v1` value, and refuse times more than five minutes from your clock. Every endpoint has its own secret,
derived from a random key the service keeps in `webhook-key` (mode 0600) in its data directory:

```bash
reya-browser webhook list          # endpoint ids, scheme and host, events
reya-browser webhook secret ID     # the endpoint's secret (whsec_…), for its receiver
reya-browser webhook rotate        # new key: every endpoint's secret changes from its next delivery
reya-browser webhook test ID       # send a signed webhook.test through the running service
```

Secrets are printed only by `webhook secret`; they never appear in logs, errors, `doctor` output or any API answer.
The service shows an endpoint's URL as scheme and host only, since paths and queries often hold tokens;
`config show` hides a URL's user info and query string.

Delivery:

- **Never in the way:** events go into a bounded queue per endpoint and are sent by one worker per endpoint, in
  order. A full queue drops the event and counts it; publishing events and agents' calls never wait for a webhook.
- **Retries:** network errors, timeouts, `408`, `425`, `429` and `5xx` are retried after `1s, 2s, 4s, …` (doubling,
  at most 5 minutes, ±20%), or after `Retry-After` when the endpoint sends one (also at most 5 minutes), until
  `max_attempts`. Other answers are final: `2xx` is delivered, any other `4xx` is refused.
- **Redirects** are never followed: a `3xx` answer is a failed delivery, so an endpoint cannot send deliveries on
  to another host.
- **Answers:** at most 64 KiB of an answer is read, then the connection is dropped; `timeout` bounds the whole
  attempt, so a slow or endless answer cannot hold a worker.
- **Stopping:** a stopping service stops reading events, sends what is queued for up to five seconds without
  further retries, then cancels what is in flight and counts the rest as abandoned. Queues live in memory: events
  not delivered when the service stops are not sent after a restart.
- **Proxies:** deliveries honour the standard `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` variables of the service.

An operator can see each endpoint's counts and last error with `GET /v1/webhooks`, and send a test with
`POST /v1/webhooks/{id}/test`; both take the operator token.

### Metrics

`GET /metrics` (also `/v1/metrics`) on the service's listener returns Prometheus text format 0.0.4. It takes the
**operator token**, like the other operator routes: the agent token is refused, and so are requests without a
token. Metrics say nothing an agent needs, and the loopback port can also be reached by other local users and by
pages in the browser. A Prometheus job on this machine can read the token from the token file (`reya-browser paths`
shows the data directory):

```yaml
scrape_configs:
  - job_name: reya-browser
    static_configs: [{ targets: ["127.0.0.1:9333"] }]
    authorization: { credentials_file: /path/to/data/operator-token }
```

Families (label values come only from fixed sets; anything else is counted as `other`, and no label ever holds a
URL, a session or profile name, or a secret):

| metric | type | labels |
|---|---|---|
| `reya_build_info` | gauge | `version`, `goos`, `goarch` |
| `reya_start_time_seconds` | gauge | |
| `reya_sessions` | gauge | `state` (`starting`, `ready`, `crashed`, …) |
| `reya_sessions_paused`, `reya_session_limit`, `reya_browser_processes` | gauge | |
| `reya_sessions_started_total`, `reya_sessions_crashed_total` | counter | |
| `reya_sessions_closed_total` | counter | `reason` (`requested`, `idle`, `evicted`, `crashed`, `owner_gone`, `daemon_stop`, `killed`) |
| `reya_pauses_total` | counter | `by` (`agent`, `operator`, `auto`) |
| `reya_pauses_expired_total`, `reya_secret_requests_total`, `reya_display_failures_total` | counter | |
| `reya_walls_total` | counter | `kind` |
| `reya_downloads_total` | counter | `outcome` (`done`, `failed`) |
| `reya_browser_crashes_total`, `reya_browser_restarts_total`, `reya_tab_crashes_total` | counter | |
| `reya_tool_calls_total` | counter | `tool`, `outcome` (`ok`, `error`) |
| `reya_tool_call_duration_seconds` | histogram (5 ms to 30 s) | `tool` |
| `reya_errors_total` | counter | `code` (error codes such as `TIMEOUT`) |
| `reya_webhook_deliveries_total` | counter | `outcome` (`ok`, `retry`, `failed`, `dropped`, `abandoned`) |
| `reya_webhook_endpoints`, `reya_webhook_queue_depth` | gauge | |
| `reya_events_total`, `reya_metrics_events_missed_total`, `reya_webhook_events_missed_total` | counter | |
| `reya_go_goroutines`, `reya_go_heap_bytes` | gauge | |
| `reya_pool_browsers` | gauge | `state` (`ready`, `starting`) |
| `reya_pool_target` | gauge | |
| `reya_pool_hits_total` | counter | |
| `reya_pool_misses_total` | counter | `reason` (`profile`, `settings`, `empty`, `changed`, `unusable`) |
| `reya_pool_discarded_total` | counter | `reason` (`max_age`, `crashed`, `unresponsive`, `shrink`, `changed`, `stopping`) |
| `reya_pool_launches_total` | counter | `outcome` (`ok`, `failed`) |
| `reya_node_up`, `reya_node_draining`, `reya_node_sessions` | gauge | `node` (a front's nodes) |
| `reya_node_calls_total` | counter | `node`, `outcome` (`ok`, `error`, `refused`, `unreachable`, `cancelled`) |
| `reya_node_errors_total` | counter | `node`, `kind` |
| `reya_node_health_checks_total` | counter | `node`, `outcome` (`ok`, `failed`) |
| `reya_node_call_duration_seconds` | histogram | `node` |

Tool calls are counted for calls served by the background service's HTTP API; a `reya-browser mcp` process runs its
own browser service and has no metrics endpoint.

### Warm pool

Starting a browser takes from a few hundred milliseconds to a few seconds. With a warm pool the service keeps
browsers started ahead of time, and a new session gets one at once:

```toml
[pool]
size = 2                  # browsers kept ready; 0 (the default) turns the pool off
max_age = "10m"           # a pooled browser is replaced this long after it started
min_free_memory_mb = 1024 # below this much free memory the pool ends its browsers, one at a time, and starts none
```

Only a session whose browser would be started exactly as the pooled ones were gets one: a throwaway profile,
headless (`browser.headless = true`, or `auto` on a machine without a display), the default engine and window, no
proxy (and no `proxy.default`), and no locale, time zone or download folder of its own. A session with a saved
profile never does, since its profile folder is what it is; neither does a session that asks for anything else
decided when the browser starts. Those sessions start their own browser as before. With the pool off nothing
changes.

A pooled browser has been started and has done nothing else: no page was opened or visited, nothing was attached
to it, it belongs to no agent and has seen no secret. When it is handed out it gets its session's setup (tabs,
recording, the session's own secrets and input) as a new browser would, and it carries a persona of its own made
the way a new session's is. Pages cannot tell a pooled browser from a new one: a page's clock starts at its own
navigation, and storage, history, permissions and the window are those of a new browser.

Pooled browsers count against `sessions.max`: the pool fills only what the running sessions leave free and gives
a browser up before a new session would go over the limit. It never holds a session back: it starts one browser
at a time, waits while any session's browser is starting and for a moment after, and backs off after failures.
Pooled browsers are checked for health, replaced when they crash or reach `max_age`, ended when the service stops
and, like any session's browser, ended by the next start's clean-up if the service died. `reya-browser status`
and `doctor` show the pool, and the `reya_pool_*` metrics count hand-outs and misses. Only the background service
(`reya-browser daemon`) runs a pool: a `reya-browser mcp` process that runs its own service, a one-shot `tool`
call, `login` and `replay` start their browsers as before.

### Action log and traces

Every command an agent sends to a session is written to that session's action log. Each entry holds the tool and
action, the arguments as sent, a short summary of the result (its notices, the snapshot's size, a little text),
the time taken, the tab, the address before and after, and how each element it acted on can be found again (test
id, label, placeholder, name, text, a CSS path, an XPath, its frame and shadow hosts, and its place on the screen).
Small screenshots before and after each action that changes the page are optional.

Everything in the log goes through the same masking as what agents see, before it is written. A secret typed as
`<secret>NAME</secret>` is stored as that placeholder, never as its value. Screenshots are taken through the masked
screenshot path; when it cannot mask a page, the entry says the picture was skipped. While a person has a session
under a private pause (signing in, or holding a takeover), entries record only the tool, its arguments and that
the page was private: no address, title, target or picture.

```toml
[record]
enabled = true          # write the action log
thumbs = "off"          # off | after | both: screenshots after (and before) page-changing actions
locators = true         # find-again data for each element an action targets
retention_days = 7      # recordings older than this are deleted (0 keeps them)
max_session_mb = 256    # a session's log stops growing past this; a record.limit event says so
export_max_mb = 1024    # largest trace archive
keep_network = "meta"   # off | meta | bodies: the network log saved beside the recording when a session ends
```

Recordings live under `<data>/recordings/<session-id>/`: `meta.json`, `actions.jsonl` (one entry per line),
`thumbs/` and, after the session ends, `network.har`. Folders are `0700` and files `0600`.

A trace is one zip of a session's action log, screenshots, network log (HAR, masked) and events, with a
`manifest.json`:

```bash
reya-browser trace list
reya-browser trace log work --last 20
reya-browser trace export work --out run.reyatrace.zip   # --bodies adds text response bodies; --no-thumbs
```

With the background service running, `trace export` asks it, so a live session's network log and events are
included, and every entry is masked again on the way out (a secret added since the entry was written is hidden
too). Otherwise it reads the files on disk as they are: they were masked when they were written, but without the
service nothing masks them again. The operator API has the same:
`GET /v1/recordings`, `GET /v1/sessions/{id}/actions?last=N` (or `?after=SEQ&limit=N`),
`GET /v1/sessions/{id}/thumbs/{file}` and `POST /v1/sessions/{id}/export` (a zip; `?bodies=true`, `?thumbs=false`).
All take the operator token. The dashboard's session page shows the log as it grows.

Agents get two actions of the `record` tool: `record` (or `action: "log"`) returns the last entries of their
session, and `action: "export"` writes a trace into the session's export folder and returns its path. Each logged
command is also published as an `action.done` event, kept apart from the session's other events: event
streams carry it only when it is asked for by name (`types: ["action.done"]`). Error codes:
`RECORDING_UNAVAILABLE` (the log is off or there is no recording), `RECORDING_LIMIT`, `TRACE_TOO_LARGE`,
`EXPORT_PATH_DENIED`, `EXPORT_FAILED`.

What a person does in the live view during a takeover is not logged.

#### DOM recording

A session can also record what its tabs show, as [rrweb](https://github.com/rrweb-io/rrweb) events (2.3.1,
vendored; MIT), and the dashboard's session page replays it. It is off by default. One setting chooses what a
recording shows of the page; `thumbs` keeps working on its own and then only picks after or before-and-after:

```toml
[record]
visual = "dom"          # off | screenshots | dom | both (unset: screenshots when thumbs is after or both)
dom_rate_kb = 256       # events kept per second, per session, averaged over 16 s; the rest is dropped with a marker
dom_max_mb = 256        # a session's compressed DOM recording stops here; a record.limit event says so
```

The operator can turn it on or off for a running session: `reya-browser trace dom work on|off` (no argument shows
its state), `POST /v1/sessions/{id}/recording` with `{"dom": true}`, or the dashboard's switch. Agents have no
parameter for it, and their `record` exports leave it out.

The recorder runs in Reya Browser's isolated world of each page, never the page's own, and sends its batches
through a binding that exists only in that world; it adds no global, attribute, node, message or request a page
could see (`reya-browser doctor --stealth --record-dom` checks this). Same-origin frames are recorded with their
page; cross-origin frames show empty. Every input value is replaced by asterisks before it leaves the page, fields
for passwords, one-time codes and card numbers, and every field a secret is typed into, are left out whole (a
blank box, with everything inside them), and canvas, images and fonts are not copied; while DOM recording is on, a
secret is not typed into a field that could not be left out. Every batch is masked like the action log (whole
values, their encodings, and the starts and ends of typed secrets) before it is written, and again when it is read
or exported; text a page splits across elements (a key shown in groups, a code in separate boxes) is checked
joined, with and without its spaces, and hidden whole. A private pause stops the recorders from the moment it
starts: the recording shows a gap, and resumes from a fresh snapshot. Other pauses change nothing. A page too large
to snapshot within the batch limit is not recorded (a `reya.dropped` marker says so) until it navigates.
Page text holding a secret the masker only learns later stays on disk as it was written until retention deletes
it; it is masked whenever the service reads or exports it.

Batches are stored as gzip-compressed JSON lines under `dom/` in the recording's folder (same modes and retention),
are included in trace exports as `dom/<tab>.jsonl` (`--no-dom`, `?dom=false` to leave them out), and are read with
`GET /v1/sessions/{id}/dom?after=SEQ&tab=T`. Markers in the stream (rrweb custom events) note agent commands
(`reya.action`), private pauses (`reya.gap`), dropped events (`reya.dropped`) and the size limit (`reya.limit`).
Resource hints (`<link rel=preconnect>`, `dns-prefetch`, `prefetch`, `preload` and the like) and `<meta http-equiv>`
are taken out when batches are stored and again by the player, which runs its two scripts by nonce only, so a replay
makes the operator's browser contact no recorded site. Events (the operator's only: agents' event streams and
webhooks never carry them): `record.started`, `record.stopped`, `record.dropped`, and `record.limit` with
`"kind": "dom"`. Error code: `RECORDING_NOT_ACTIVE` (the session records no DOM, or is not running).

### Replay scripts

A task an agent did once can be kept as a replay script and run again without a model. A script is a small JSON
file made from a session's action log: the commands that changed the page (open, click, fill, act, wait, tabs,
dialog) that succeeded, in order. Reads, failed commands, commands made under a private pause, `eval` and the
other tools are left out. Each step holds the tool, its arguments, how to find its element again, and the address
the page reached:

```json
{
  "format": "reya-replay",
  "version": 1,
  "name": "app.test/invoices",
  "params": [{ "name": "email", "example": "ops@app.test" }],
  "secrets": ["APP_PASSWORD"],
  "steps": [
    { "id": "s1", "tool": "open", "args": { "url": "https://app.test/login" },
      "expect": { "url": "https://app.test/login" } },
    { "id": "s2", "tool": "fill", "args": { "value": "{{email}}" },
      "target": { "role": "textbox", "name": "Email",
        "locators": { "tag": "input", "testid": { "attr": "data-testid", "value": "email" },
                      "label": "Email", "css": "#email", "unique": { "css": true } } } },
    { "id": "s3", "tool": "fill", "args": { "value": "<secret>APP_PASSWORD</secret>" },
      "target": { "role": "textbox", "name": "Password", "locators": { "tag": "input", "css": "#pw" } } },
    { "id": "s4", "tool": "click", "target": { "role": "button", "name": "Sign in" },
      "expect": { "url": "https://app.test/home" } }
  ]
}
```

**Parameters.** When saving, `params` maps a name to a value as it was typed; every use of that value becomes
`{{name}}`, and a run must give a value for it. A value that is a secret placeholder (`<secret>NAME</secret>`)
makes a secret parameter, which a run must fill with a secret reference too, never a value.

**Secrets.** A script names secrets and never holds their values: a secret typed as `<secret>NAME</secret>` is
kept as that placeholder, and a save is refused if any value in the range was hidden by the masker (a secret typed
as text), if a parameter value is a secret, or if the finished file holds anything the masker would hide. At run
time a secret is expanded only where the step itself allows it, under the secret's site rules, as if the caller
had sent the step. A value given for an ordinary parameter that the masker recognises is refused, and a step whose
arguments (after parameters are filled in) hold a value the masker recognises stops the run: a placeholder is the
only way a script types a secret. Files are checked both as written and as decoded, so no escape gets a secret's
value past the check, and a key given twice in any object is refused.

**Finding elements again.** Each step's element is looked for, read-only, in the page's isolated world, with
several strategies in this order: test id, accessibility role and name, label, placeholder, `name` attribute, the
selector the agent used, CSS path, visible text, XPath. A strategy counts only when it finds exactly one visible
element (not transparent, off the page or clipped away); strategies vote with weights (test id and role 3; label,
placeholder, name, selector 2; the CSS path and text 2 when they were unique when recorded, else 1; XPath 1).
Strategies built from the same recorded fact (a test id or id, and the CSS path and XPath made from it; the text
and a `text=` selector) count once. The element with the most weight wins if it has enough (3, or all that was
available) and a clear lead (1.5 times the next). It is `exact` when the first strategy the step had agrees,
`fallback` (healed) when only others do. Only elements of the recorded document count: the top document, or for
an element recorded in a frame, a frame of the same origin. The winner must still fit what was recorded about it:
its role and accessible name (or its text, when no role was recorded); an element whose test id now sits on a
different control is offered as a candidate, not acted on. When nothing fits the step waits and looks again until
`record.replay_timeout_ms`; nothing is clicked or typed until the element is found, and no step that acts is ever
repeated. Selectors from a script file must have the shape the recorder writes, and recorded text is compared as
text, never built into a selector.

**Running.** Each step is sent through the same tool dispatch as the agent's own calls, as the same caller: the
tool filter, the session lease, pacing, pauses, secret rules and wall detection all apply, and every step is
written to the action log (marked as a replay). A run stops at the first step that cannot go on and says which
step and why: the element was not found or more than one matched (with the candidates seen), the page is not on
the address the recording reached, a wall, a pause, a secret it may not use, a dialog, or the step's own error.
The result says whether the failed step acted (`acted`; `may_have_acted` when it was sent and failed on the way,
such as a navigation that timed out after the request went out) and lists the steps not run, never one that ran or
may have, so the agent can look at the page and carry on by hand. Events of a run are filed under its session only
once the caller holds that session.

Agents use two more actions of the `record` tool: `action: "save"` with `name` (and `last`, `params`) writes a
script into the export folder (`<export>/replays/<name>.json`) of a session the agent drives, and `action: "run"`
with `name` and `params` runs one. A run takes the library's script of that name; a script in the session's own
folder is used when the library has none, or when the name asks for it with `./` (`./app.test/invoices`), and only
for the agent that holds the session. The result's `source` says which. The operator's library is
`<data>/replays/`:

```bash
reya-browser replay save work app.test/invoices --param email=ops@app.test --last 6
reya-browser replay list
reya-browser replay show app.test/invoices
reya-browser replay import ./invoices.json --name app.test/invoices   # check a file and add it
reya-browser replay run app.test/invoices --param email=ops@app.test
reya-browser replay delete app.test/invoices
```

Names are lowercase with at most one `/` (such as `site/task`); nothing is overwritten without `--force`. Files
are `0600` in `0700` folders, and no name, folder or file on the way may lead outside the library. The operator
API has `GET /v1/replays`, `GET|PUT|DELETE /v1/replays/{name}` (`PUT ?force=true` replaces) and
`POST /v1/sessions/{id}/replay` (`{"name", "description", "from", "to", "last", "params", "force"}`), all with the
operator token. Running a script is a tool call, made with the agent token like any other.

A script file is checked strictly whenever it is read: format and version, known fields only, at most
`record.replay_max_steps` steps and 1 MiB, known step tools, each step's arguments checked by the tool's own
rules, parameters declared and used.

```toml
[record]
replay_timeout_ms = 10000   # how long a step looks for its element or its address
replay_max_steps = 200      # longest script that is saved or run (at most 1000)
```

Events: `replay.started`, `replay.step`, `replay.healed`, `replay.failed`, `replay.done`. Error codes:
`REPLAY_NOT_FOUND`, `REPLAY_EXISTS`, `REPLAY_SCRIPT_INVALID`, `REPLAY_PARAM_MISSING`, `REPLAY_PARAM_INVALID`,
`REPLAY_LOCATOR_NOT_FOUND`, `REPLAY_LOCATOR_AMBIGUOUS`, `REPLAY_UNEXPECTED_PAGE`, `REPLAY_SECRET_DENIED`,
`REPLAY_PAUSED`, `REPLAY_WALL`, `REPLAY_STEP_FAILED`.

## SDKs

Client libraries for the agent API live in [`sdk/`](sdk): [Python](sdk/python) (sync and asyncio, standard
library only, Python 3.10+) and [TypeScript](sdk/typescript) (ESM with types, Node.js 18+, no runtime
dependencies). Both are named `reya-browser` but are **not on PyPI or npm yet**: install them from this
repository. Each tool the service serves is a typed method, generated from the service's tool catalog
(`go generate ./sdk/...`; CI fails when the generated code is stale). They cover what the agent token may do;
operator functions stay with the CLI. From another machine they take an API key and the service's `https://`
address (see each SDK's "Remote use with an API key").

## Responsible use

Reya Browser is for automating your own accounts and workflows, testing, research and accessibility. Read the
[acceptable use policy](ACCEPTABLE_USE.md) before you use it.

## License

[Apache-2.0](LICENSE)

IP Geolocation by DB-IP (https://db-ip.com): the country database used to match a proxied session's time zone and
language to its exit country is DB-IP's IP to Country Lite (CC BY 4.0); `reya-browser licenses` prints the notices.
A proxied session learns its exit address from the proxy check (`proxy.check_url`, by default https://api.ipify.org).
When that gives none, it asks your own `proxy.check_url` if you set one; otherwise, only with `geo.mode = "auto"` and
`proxy.check` not off, it asks the public echo services https://api.ipify.org and https://checkip.amazonaws.com
through the proxy. With `geo.mode = "offline"`, or `proxy.check = "off"` and no `proxy.check_url`, nothing is asked.
