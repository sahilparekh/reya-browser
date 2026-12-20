# Remote access and API keys

This page covers letting agents on other machines use the service: API keys, TLS, reverse
proxies, rate limits and lockouts, and what that exposure means. With the defaults the service
listens on loopback and a Unix socket only, and nothing on this page changes anything.

The service drives a browser that holds your sign-ins. Anyone who reaches the API with a valid
credential can act as you on the sites those profiles are signed in to. Read
[Threat model](#threat-model) before you open the service to a network.

## Quick setup

To let agents on other machines in, give each one an API key and turn on TLS:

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

A non-loopback `server.bind` is refused unless `server.allow_remote = true` and both tokens are set
explicitly (`server.api_token` or `server.api_token_file`, and `server.operator_token` or
`server.operator_token_file`). Restart the service after changing these settings. Every key is in
[configuration.md](configuration.md#server).

## Keys

A key looks like `rbk_<16 hex id>_<43 characters>`: 256 random bits after a public id. It is shown
once, when it is made or rotated, on stdout alone, or written to a new `0600` file with `--out`.
The service keeps only its SHA-256 digest, in `api-keys.json` in the data directory (`0600`). A key
file that others can read, or a symbolic link, turns every key off until it is fixed.

Agents send the key as `Authorization: Bearer <key>`, the same header as the token. Client
commands read it from `--key-file`, `REYA_BROWSER_KEY_FILE` or `REYA_BROWSER_KEY`, never from the
command line; `reya-browser key test` also takes the address from `--url` or `REYA_BROWSER_URL`, and
extra CA certificates from `--ca` or `REYA_BROWSER_CA_FILE`. Key ids appear in logs, the action
log's caller, events and metrics; the keys themselves appear nowhere.

The SDKs take a key and the service's `https://` address; see [sdks.md](sdks.md).

## What a key may do

Every key has the agent role: the agent routes and tools. A key never reaches the operator routes
(dashboard sign-in, secret answers, recordings, replays, metrics, webhooks, stopping the service),
never anything about keys (only `reya-browser key` on the service's machine manages them), and
never the replay library.

Restrictions, all optional, set with `reya-browser key create`:

| flag | meaning | default |
|---|---|---|
| `--expires` | when the key stops working: `30d`, `12h`, a date such as `2027-01-31`, or an RFC 3339 time | never |
| `--cidr` | addresses or networks the key is accepted from, comma-separated; a request whose client address cannot be established is refused | any address |
| `--tools` | tools it may call, within `mcp.tools` (in batches too) | all the service serves |
| `--profiles` | persistent profiles it may open or manage, or `*` | none: throwaway sessions only |
| `--secrets` | the only vault secrets it may describe, request and type; it may then not list the vault | all |
| `--rate` | requests per minute | `server.key_rate` (600) |
| `--max-sessions` | sessions open at once | half of `sessions.max`, at least one |
| `--max-clients` | API clients at once | a quarter of the service's |
| `--max-streams` | event streams at once | a quarter of the service's |
| `--front` | a key for a front service (see [multi-node.md](multi-node.md)) | off |

The event streams (`GET /v1/events` and `GET /v1/sessions/{id}/events`) carry what the `events`
tool reads, so a key needs `events` in its `--tools` list (when it has one), and the service must
serve the tool (`mcp.tools`), or a stream is refused with `TOOL_DISABLED`.

`--secrets` limits the secrets a key's calls name. Secrets the operator's configuration uses on
its own are not limited by it: a persistent profile's stored proxy secret, and
`proxy.default_secret`, still apply to the sessions such a key opens.

All keys together leave a quarter of the sessions, clients and event streams (at least one) to
callers on the service's own machine. A key's limits are read from the key file on each request.

Files in `uploads.allowed_roots` can be uploaded by keys' agents too: leave it empty when serving
keys.

## Keys are kept apart

Sessions made with a key belong to it. To other keys and to this machine's agent token they do not
exist (`SESSION_NOT_FOUND`), in every route and tool, lists included. Clients belong to the
credential that made them. At the session limit a key makes room only among its own idle
sessions, and this machine's callers only among sessions of no key. Session names are shared, so a
name another key uses (including `default`) is reported as taken. The operator (CLI, dashboard)
sees every session and the key that made it.

## Revoking, rotating and expiry

The running service sees changes to the key file at once.

- A revoked or expired key's next request is refused, its running calls are cancelled, its clients
  and event streams end, and its sessions close.
- A rotated key's old secret stops working, and the calls and event streams made with it end. Its
  clients and sessions stay, for the new secret (a client id alone is no credential).
- If the key file cannot be read (a wrong mode or owner, a damaged file), every key is refused
  until it is fixed, but nothing is ended. `reya-browser status`, `reya-browser doctor` and the log
  say why.

## Transport

A listener beyond loopback must use TLS (`server.tls_cert` and `server.tls_key`, TLS 1.2 or later)
or set `server.insecure_remote = true`, which the service logs loudly at start. Otherwise it does
not start, and plain-HTTP requests from other machines get `TLS_REQUIRED`. The certificate and key
files are read again when they change, so a renewed certificate needs no restart.

### Behind a reverse proxy

List the proxy's address or network in `server.trusted_proxies`. Every request from a listed proxy
counts as remote, with or without forwarding headers (local clients use the Unix socket or another
loopback address). For a proxy on the service's own machine, see
[A proxy on this machine](#a-proxy-on-this-machine-tailscale-serve).

- **Client address.** The right-most `X-Forwarded-For` entry that is not itself a trusted proxy
  (ports and `[IPv6]` are understood), else the `Forwarded` header's `for=`, else `X-Real-IP`. When
  none can be read the address is unknown: keys restricted by `--cidr` are refused, and such
  requests are counted apart for lockouts.
- **HTTPS.** What `X-Forwarded-Proto` (else `Forwarded` `proto=`) says. The service cannot tell the
  proxy's value from one the client sent, so the proxy must set or overwrite it. For nginx:

  ```nginx
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header X-Forwarded-Proto $scheme;
  ```

- **Other peers.** Forwarding headers from any other peer are not believed: the request counts as
  remote, and its client is the peer, or unknown when the peer is on this machine.
- **Tunnels.** Without forwarding headers, a connection from a loopback address that is not a
  listed proxy is local. A tunnel that ends on this machine (`ssh -L`, `kubectl port-forward`, a
  proxy in TCP mode) therefore gives its users local trust. Declare such a forwarder's address in
  `server.trusted_proxies`, or do not run one.

### A proxy on this machine (Tailscale Serve)

A proxy that runs on the service's machine connects from `127.0.0.1`, the address local programs
use too. Listing it makes every TCP request from loopback remote, so local programs move to the
Unix socket, which is always local. With [Tailscale Serve](https://tailscale.com/kb/1312/serve)
ending TLS:

```sh
tailscale serve --bg --https=8444 http://127.0.0.1:9333
```

```toml
[server]
trusted_proxies = ["127.0.0.1", "::1"]
allowed_hosts = ["mac.example.ts.net", "mac.example.ts.net:8444"]   # the name the proxy is reached by

[dashboard]
allow_remote = true
```

- **The proxy.** Serve sets `X-Forwarded-For` and `X-Forwarded-Proto: https`, so the service knows
  the page is HTTPS: the dashboard's cookie is `Secure` and the live view connects with `wss://`.
  Without the proxy listed, the service takes the page for plain HTTP and the live view is refused
  (`FORBIDDEN_ORIGIN`).
- **Local programs.** The `reya-browser` CLI already uses the socket. The Python SDK uses it when
  no address is given, or with `REYA_BROWSER_URL=unix:///path/to/rb.sock` (see
  [sdks.md](sdks.md#what-they-do)). Other programs connect to the socket and send the same
  requests, with the token as before (curl: `--unix-socket <run directory>/rb.sock http://localhost/v1/version`).
  A plain `http://127.0.0.1:9333` request now gets `TLS_REQUIRED`.
- **The dashboard on the machine itself.** `http://127.0.0.1:9333/ui/` still opens there with
  `dashboard.allow_remote = true`; the proxy's HTTPS address works too.
- **A sign-in link shown in another page.** A program that shows the person the dashboard's
  sign-in link in its own web page, on another port of the same host, needs
  `dashboard.login_same_site = true`: see [The dashboard](#the-dashboard).

## Tokens from other machines

The agent token is accepted from other machines only with `server.agent_token_remote = true`, the
operator token only with `server.operator_remote = true`. Otherwise they get
`REMOTE_KEY_REQUIRED` and `OPERATOR_LOCAL_ONLY`. Requests from this machine work as before.

## Limits

- **Request budget.** Each key has a budget of requests per minute (`--rate`, else
  `server.key_rate`). Past it requests get `RATE_LIMITED` with a `Retry-After` header.
- **Lockout.** A source address (an IPv4 address, or an IPv6 /64) that sends 10 refused
  credentials in 10 minutes is locked for 15 minutes: its refused credentials are answered
  `AUTH_LOCKED`. A valid key or token from that address still works, so a guesser behind the same
  NAT or container gateway locks nobody out. This machine is never locked.
- **Global.** Past 300 refusals a minute in all, failing requests are answered `AUTH_LOCKED` too.
- **One answer.** Every refused credential gets the same `UNAUTHORIZED` answer, whether it was
  unknown, wrong, revoked or expired. The reason is in the log, the `auth.failed` event and the
  `reya_api_auth_refused_total` metric.

Keys hold 256 random bits, so a lockout only limits noise; it does not stop a feasible search.
Tokens need 16 characters at least: use long random ones.

## Events and metrics

Events: `key.created`, `key.rotated`, `key.revoked`, `key.expired` (seen by a running service),
`auth.failed` (per source, at most once a minute) and `auth.locked`. They carry ids, names and
addresses only, and can be sent to webhooks.

Metrics: `reya_api_keys_active`, `reya_api_key_requests_total{key}`,
`reya_api_auth_refused_total{reason}` and `reya_api_rate_limited_total{scope}` (`key`, `source`,
`global`). See [observability.md](observability.md).

`GET /v1/auth` tells a caller which credential it used and, for a key, its limits.
`reya-browser doctor` checks these settings, the key file and the certificate's expiry.

## The dashboard

The dashboard stays on this machine's loopback listener, and requests through a trusted proxy
count as remote. Serving it to other machines needs `dashboard.allow_remote = true`, and then TLS.
The sign-in link is still made with the operator token on the service's machine
(`reya-browser dashboard`). Over HTTPS (the service's own, or a trusted proxy's) its cookie is
`Secure` and the live view connects with `wss://`. See
[human-in-the-loop.md](human-in-the-loop.md).

The sign-in link works when it is opened directly (typed, pasted, or opened by a program), and is
refused when it is followed from a web page: a page must not sign a browser in to a dashboard of its
choosing. `dashboard.login_same_site = true` also accepts a click on a page of the dashboard's own
site, for a program that shows the link in its own page (say on `https://mac.example.ts.net:8443`,
with the dashboard on port 8444). Pages on other sites are still refused, and the link still
works once, within two minutes.

"The same site" is the same scheme and registrable domain, whatever the port: every page on
`*.example.com` for a dashboard on `dash.example.com`. Turn the option on only when all of those
are yours. On a Tailscale name it is your own tailnet (`ts.net` is on the Public Suffix List, so
`example.ts.net` is the site), which includes every machine in it and any shared into it.

## Threat model

In plain words, this is what remote access exposes and what protects it.

- **What an attacker wants.** The browser profiles hold your sign-ins, and the vault holds
  passwords that can be typed into allowed sites. A caller with a valid credential can drive the
  browser as you. No tool returns a secret's value (see the limits in [secrets.md](secrets.md#what-never-reaches-the-model)),
  but an agent can still use a secret on its allowed sites.
- **Credentials.** The agent token and API keys drive the browser. The operator token also hands
  over secrets, takes sessions over, reads recordings and stops the service. Keep the operator
  token on the service's machine: leave `server.operator_remote` off.
- **On the wire.** Without TLS, tokens and keys cross the network in clear text. Use
  `server.insecure_remote` only on a network you trust end to end, such as a container network
  published on the host's loopback.
- **Scope a key down.** Give each agent its own key with an expiry, `--cidr`, the tools it needs,
  no persistent profiles unless needed, and only the secrets it needs. Revoke it when it is done.
- **Proxies and tunnels.** A trusted proxy decides the client address and whether a request was
  HTTPS. A tunnel that ends on this machine looks local unless you list it in
  `server.trusted_proxies`.
- **Pages in the browser.** Pages the browser visits can send requests to loopback. The `Host` and
  `Origin` checks, and the bearer token every route needs, keep them out; do not add page origins to
  `server.allowed_origins`.
- **What is not covered.** The service does not defend against someone who controls the service's
  machine or account, or who can read its data directory.

See [security.md](security.md) for the whole security model and a hardening checklist.
