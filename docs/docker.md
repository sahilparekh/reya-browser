# Docker

This page covers running Reya Browser in a container: what the image holds, how to start it with
Compose, how agents reach the API, and how tokens, the vault key, Chrome's sandbox and shared memory
are handled. The image and compose files are in the repository root (`Dockerfile`, `compose.yaml`,
`compose.expose.yaml`) and in `docker/`. No image is published yet: build it yourself.

## What the image holds

- the `reya-browser` binary, built from source;
- Debian's Chromium (the same package on amd64 and arm64);
- Xvfb for headed sessions;
- fonts (Latin, CJK, colour emoji);
- `tini` as process 1, which forwards signals and reaps orphaned browser processes.

The service runs as the unprivileged user `rb` (uid 10001). Everything it keeps is in the volume
`/data` (`REYA_BROWSER_HOME`): `config.toml`, the token files, the vault, profiles, recordings and
logs, in a `0700` directory. Nothing secret is in the image. The container's command is
`reya-browser daemon`, and its health check runs `reya-browser status`.

## Start it with Compose

```bash
mkdir -p secrets && (umask 077 && head -c 32 /dev/urandom | base64 > secrets/vault-key)
sudo chown 10001:10001 secrets/vault-key       # Linux hosts only; see "Vault key" below
docker compose up -d --build                   # compose.yaml: nothing published
docker compose exec reya-browser reya-browser status
docker compose exec reya-browser reya-browser doctor
```

Stop it with `docker compose stop`, which asks the service to close its sessions and stop.
`compose.yaml` gives it 90 seconds (`stop_grace_period`) for that. `reya-browser stop` inside the
container also ends the service and the container with it, but the compose file's
`restart: unless-stopped` then starts it again.

## Start it with docker run

A container started with `docker run` needs the same settings as `compose.yaml`:

- `--shm-size=1g`;
- `--security-opt seccomp=docker/seccomp-chrome.json`. Docker reads the profile on the client, so
  give a path on the machine where you run `docker`. (In `compose.yaml` the relative path is
  resolved by the compose client against the compose file's directory.)
- a volume on `/data`. A host directory mounted there must belong to uid 10001; the entrypoint stops
  with a message saying so otherwise.
- the vault key file, mounted and named with `REYA_BROWSER_VAULT_KEY_FILE` (see [Vault key](#vault-key));
- `--stop-timeout 90`, so sessions can close before Docker kills the service.

```bash
docker build -t reya-browser .
docker run -d --name reya-browser \
  --shm-size=1g \
  --security-opt seccomp="$PWD/docker/seccomp-chrome.json" \
  --stop-timeout 90 \
  -v reya-data:/data \
  -v "$PWD/secrets/vault-key:/run/secrets/reya_vault_key:ro" \
  -e REYA_BROWSER_VAULT_KEY_FILE=/run/secrets/reya_vault_key \
  reya-browser
```

This assumes `secrets/vault-key` was made as in the Compose steps above (on Linux, owned by uid
10001).

## Reaching the API

The service listens on loopback and checks the `Host` header, and in a container that loopback is
the container's own. A port published with `-p` arrives on the container's network interface, not on
its loopback, so with the defaults nothing outside the container reaches the API. There are three
ways in.

### 1. Inside the container (the default)

`docker compose exec reya-browser reya-browser …` runs any command.
`docker compose exec -T reya-browser reya-browser mcp` serves MCP on stdin and stdout to a client on
the host:

```bash
claude mcp add reya-browser -- docker compose -f /path/to/compose.yaml exec -T reya-browser reya-browser mcp
```

Like `reya-browser mcp` anywhere, it runs its own browser sessions in that process.

### 2. Published to the host's loopback (opt-in)

```bash
docker compose -f compose.yaml -f compose.expose.yaml up -d
```

This makes the service listen on the container's interface (`server.bind = "0.0.0.0"`,
`server.allow_remote = true`) and publishes it as `127.0.0.1:9333` on the host only. The service
accepts that only with both tokens set explicitly, so the opt-in names two token files, which the
image's entrypoint creates on first start (random, `0600`, never printed).

- Every request still needs a token.
- The `Host` header must be a loopback name, which is what a client on the host sends, or
  `reya-browser`, which `server.allowed_hosts` adds for agents on the compose network
  (`http://reya-browser:9333`). Any container on that network can connect and try; none gets in
  without the agent token.
- To the service these requests come from other machines, so the opt-in also sets
  `server.insecure_remote` (plain HTTP, acceptable on the host's loopback and a private compose
  network) and `server.agent_token_remote` (the agent token is accepted from there).
- The operator token is not accepted through the port: run operator commands with
  `docker compose exec`.
- The dashboard stays refused on this listener unless you also set
  `REYA_BROWSER_DASHBOARD_ALLOW_REMOTE=true`.

`compose.expose.yaml` includes an example agent container (profile `example-agent`) that mounts the
agent token read-only and calls `/v1/health`:

```bash
docker compose -f compose.yaml -f compose.expose.yaml run --rm agent
```

Publishing on `0.0.0.0` or on another machine's network is possible, and it puts a browser that holds
your sign-ins one credential away from that network. Use API keys and TLS for that; see
[remote-access.md](remote-access.md).

### 3. Host networking (Linux)

With `network_mode: host` the container's loopback is the host's, and the defaults work unchanged:
the same exposure as installing the binary on the host.

## Tokens

Without the opt-in, the service creates `api-token` (the agent token) and `operator-token` in `/data`
on first start, `0600`, owned by `rb`.

With the opt-in, the agent token is `/agent-token/agent-token`, in a volume of its own that an agent
container can mount read-only without seeing `/data`. That container must run as uid 10001 to read the
file; see the example `agent` service in `compose.expose.yaml`. The operator token is
`/data/operator-token`.

The operator rarely needs the operator token itself: `stop`, `dashboard`, `secret provide`,
`session pause` and the other `session` operator commands, and `webhook` commands run inside the
container read it there:

```bash
docker compose exec reya-browser reya-browser stop
```

To copy the agent token to a client on the host, this prints it to your terminal only:

```bash
docker compose exec reya-browser cat /agent-token/agent-token
```

Tokens are never build arguments, environment variables or image layers, and the service never
writes them to its log (`docker logs`). Passing a token as `REYA_BROWSER_API_TOKEN` also works, but
environment variables show in `docker inspect`; prefer the files.

## Vault key

Without an OS keyring, the vault takes its key from `REYA_BROWSER_VAULT_KEY_FILE`, which
`compose.yaml` points at a secret mounted from `secrets/vault-key`. Keep the key off the data volume
(the vault refuses a key file inside the data directory): a backup of `/data` alone then holds only
ciphertext.

The service accepts the file only when it belongs to `rb` with mode `0600` or `0400`, or to root
without write access for group or others (in a directory only root or `rb` can write). Without Swarm,
Compose mounts a file-backed secret straight from the host file, and the `uid`, `gid` and `mode` given
in `compose.yaml` may be ignored: on Linux the file in the container keeps the host file's owner and
mode. So on Linux give the host file to uid 10001 yourself (`sudo chown 10001:10001 secrets/vault-key`,
mode `0600` or `0400`). Docker Desktop shows a bind-mounted file as the container user's.

To store secrets:

```bash
docker compose exec reya-browser reya-browser secret add NAME --domains SITE
```

See [secrets.md](secrets.md).

## Chrome's sandbox

Chrome isolates its renderers with user, PID and network namespaces. Docker's default seccomp
profile refuses the calls that create them, and Chrome then does not start (`its sandbox could not
start`). `docker/seccomp-chrome.json` is Docker's default profile (from moby, Apache-2.0) with one
rule added that allows `clone` and `unshare` with namespace flags; nothing else changes.

The trade-off: every process in the container may create user namespaces, which exposes more of the
kernel to code running there, in return for keeping Chrome's renderer sandbox, so that a compromised
page is still confined inside the container.

Hosts that restrict unprivileged user namespaces further (Ubuntu 23.10 and later, with
`kernel.apparmor_restrict_unprivileged_userns=1`) also refuse them inside containers. Allow them with
that sysctl set to 0, or with an AppArmor profile for the container that permits `userns`:

```bash
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
```

The alternatives are worse: `seccomp=unconfined` lifts every seccomp restriction, and running the
container as root makes the service add `--no-sandbox` (it warns, and pages can detect it). The
project has no setting that turns the sandbox off for a normal user.

## Shared memory

Docker gives a container 64 MB of `/dev/shm`. Below 512 MiB the service adds
`--disable-dev-shm-usage`, which works but is one more thing pages can notice, so the compose file
sets `shm_size: 1gb`.

## Headed sessions

Sessions are headless unless asked otherwise (there is no display in the container). With
`REYA_BROWSER_BROWSER_HEADLESS=false` or `REYA_BROWSER_DISPLAY_MODE=virtual`, the service starts Xvfb
itself, as on any Linux server. See [stealth.md](stealth.md) for when a headed browser helps.

## Building

```bash
docker build -t reya-browser .                                  # for this machine's architecture
docker buildx build --platform linux/amd64,linux/arm64 -t reya-browser .   # both
```

`VERSION`, `COMMIT` and `DATE` build arguments stamp the version. Never pass a secret as a build
argument: build arguments stay in the image's history.

`docker/smoke-test.sh IMAGE` starts an image with the network opt-in and checks it end to end (it
needs `docker`, `curl` and `jq`). CI builds the image and runs it; the image is never pushed.
