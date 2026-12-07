# HTTP API

This page describes the HTTP API of the background service: how to authenticate, open a client,
call tools, manage sessions, stream events, and use the operator routes. Every route, its method
and the credential it takes are listed here; error codes are in [errors.md](errors.md) and tool
arguments in [tools.md](tools.md).

The service (`reya-browser start` or `reya-browser daemon`) serves the API on a Unix socket in its
run directory and on `server.bind`:`server.port` (`127.0.0.1:9333` by default). Every tool runs
through one route, `POST /v1/{tool}`, on the same registry and caller identity the MCP server uses,
so a call answers the same over both. The [Python and TypeScript SDKs](sdks.md) wrap this API.

## Finding the service

`reya-browser status` prints where the service listens and where its token files are (never the
token values). `reya-browser paths` prints the data and run directories:

```bash
DATA=$(reya-browser paths | awk '/^data/ {sub(/^data +/, ""); print}')
RUN=$(reya-browser paths | awk '/^run/ {sub(/^run +/, ""); print}')
TOKEN=$(cat "$DATA/api-token")          # the agent token
```

The Unix socket is `rb.sock` in the run directory unless `server.socket` names another path. Its
file mode (`0600`, in a `0700` directory) is what guards it.

## Authentication

Every request needs a bearer token, `/health` included:

```
Authorization: Bearer <token>
```

There are three kinds of credential:

| credential | where it comes from | what it may do |
|---|---|---|
| agent token | `api-token` in the data directory (or `server.api_token`, `server.api_token_file`, `REYA_BROWSER_API_TOKEN`) | tool calls, sessions, event streams: the agent routes |
| operator token | `operator-token` in the data directory (or `server.operator_token`, `server.operator_token_file`, `REYA_BROWSER_OPERATOR_TOKEN`) | the operator routes: secrets hand-over, pause and takeover, recordings, replays, metrics, webhooks, stopping the service |
| API key | `reya-browser key create` (see [remote-access.md](remote-access.md)) | the agent routes, within the key's restrictions |

The service generates both token files on first start (mode `0600`). Tokens must be at least 16
characters and must differ. A route that takes the operator token refuses the agent token with
`OPERATOR_ONLY`; a route that takes the agent token refuses the operator token with `AGENT_ONLY`.
Every refused or missing credential gets the same `UNAUTHORIZED` answer (status 401, with a
`WWW-Authenticate: Bearer realm="reya-browser"` header).

Other checks every request passes:

- **Host.** On TCP the `Host` header must be `localhost`, a loopback address, or a name listed in
  `server.allowed_hosts`; otherwise the answer is `FORBIDDEN_ORIGIN`. This defends against DNS
  rebinding. Requests on the Unix socket may carry any `Host`.
- **Origin.** A request that carries an `Origin` header is refused with `FORBIDDEN_ORIGIN` unless
  that origin is listed in `server.allowed_origins` (empty by default). A request whose
  `Sec-Fetch-Site` is anything but `none` is refused too. Pages in the driven browser can reach
  loopback addresses; these checks keep them out. No CORS headers are ever sent.
- **Remote callers.** From another machine the agent token needs `server.agent_token_remote` and
  the operator token `server.operator_remote`; see [remote-access.md](remote-access.md).

Every response carries `X-RB-API: 1` (the API version), `Cache-Control: no-store` and
`X-Content-Type-Options: nosniff`.

`GET /v1/auth` tells a caller which credential it used:

```json
{"ok": true, "changed": false, "data": {"credential": "agent_token", "remote": false, "tls": false}}
```

For an API key, `credential` is `"key"` and `key` holds the key's id, name and limits.

## Clients

Agent routes that act on sessions need a client id. A client is one agent's connection: the
sessions it creates are leased to it, and they close when the client ends or stays idle too long.

1. `POST /v1/clients` with an empty body or `{"name": "my-agent"}`. The answer holds the id:

   ```json
   {"ok": true, "changed": false,
    "data": {"client": "…", "owner": "…", "header": "X-Reya-Client", "idle_timeout_s": 900}}
   ```

2. Send the id in the `X-Reya-Client` header on every later request.
3. `POST /v1/clients/{id}/ping` keeps an idle client alive. Any request with the header does too.
4. `DELETE /v1/clients/{id}` ends the client when you are done.

A client that sends nothing for 15 minutes expires. A route that needs a client and gets none
answers `CLIENT_REQUIRED` (400); an id that was never issued, has expired or was ended answers
`CLIENT_UNKNOWN` (404). Sessions the old client held are closed: start a new client. A client
belongs to the credential that made it.

## Calling tools

`POST /v1/{tool}` runs one tool. The body is the tool's argument object as JSON (see
[tools.md](tools.md)); send `Content-Type: application/json` with any non-empty body.

```bash
CLIENT=$(curl -s --unix-socket "$RUN/rb.sock" -H "Authorization: Bearer $TOKEN" \
  -X POST http://localhost/v1/clients | jq -r .data.client)

curl -s --unix-socket "$RUN/rb.sock" \
  -H "Authorization: Bearer $TOKEN" -H "X-Reya-Client: $CLIENT" \
  -H 'Content-Type: application/json' \
  -d '{"url": "https://example.com"}' \
  http://localhost/v1/open
```

Over TCP the same call is:

```bash
curl -s -H "Authorization: Bearer $TOKEN" -H "X-Reya-Client: $CLIENT" \
  -H 'Content-Type: application/json' -d '{"url": "https://example.com"}' \
  http://127.0.0.1:9333/v1/open
```

The answer is the result envelope (described in [concepts.md](concepts.md#results)):

```json
{"ok": true, "session": "default", "tab": "t1", "url": "https://example.com/",
 "title": "Example Domain", "changed": true, "cursor": 12,
 "snapshot": {"kind": "full", "refs": 1, "text": "…", "truncated": false}}
```

A failed call has `"ok": false` and an `error` object with `code`, `message` and `hint`. A
screenshot's image rides in an `image` member (`{"mime": "image/png", "data": "<base64>"}`).

To get the compact text rendering agents read over MCP instead of JSON, add `?format=text` or send
`Accept: text/plain`. The error code is then in the `X-Reya-Error` header (it is set on every
failed answer).

`?format=mcp` is the form `reya-browser mcp --service` uses. The answer
(`Content-Type: application/x-ndjson`, with an `X-Reya-Format: mcp` header) is one JSON object per
line: zero or more `{"progress": {"progress": N, "total": N, "message": "…"}}` lines while the call
runs (messages masked), then `{"text": "…", "result": {…}}` with the text rendering and the JSON
envelope (with `image` for a screenshot). Once a progress line has been sent the status is 200,
whatever the call's outcome; the result line says how it ended. Refusals before a call runs (a
missing token, an unknown client) come in this form too, with their usual status.

`GET /v1/tools` lists the tools this credential may call, with their input schemas and
annotations, as `data.tools`. `POST /v1/events` is the `events` tool; `GET /v1/events` is the
event stream (see [Events](#events)).

A call ends when the client disconnects, when its client is ended, when the service stops, and
after 30 minutes at most (`TIMEOUT`).

## Sessions

These routes are thin aliases for the `session` tool and answer with its envelope:

| method and path | credential | what it does |
|---|---|---|
| `GET /v1/sessions` | agent, client required | `session` with `action: "list"` |
| `POST /v1/sessions` | agent, client required | `session` with `action: "create"`; the body holds the other `session` arguments, such as `{"name": "a", "profile": "acme"}` |
| `GET /v1/sessions/{id}` | agent, client required | `session` with `action: "get"` (by id or name) |
| `DELETE /v1/sessions/{id}` | agent (client required) or operator | close the session |

With the agent token, `DELETE` closes the session under the caller's lease. With the operator
token it is a person's close; `?force=true` closes a session that a live agent holds. An agent
that sends `force=true` gets `OPERATOR_ONLY`.

On a front (see [multi-node.md](multi-node.md)), `POST /v1/sessions` also takes `"node"` (a node's
name, or `"local"`) and `"node_labels"` (an object such as `{"region": "eu"}`).

```bash
curl -s -H "Authorization: Bearer $TOKEN" -H "X-Reya-Client: $CLIENT" \
  -H 'Content-Type: application/json' -d '{"name": "work", "profile": "acme"}' \
  http://127.0.0.1:9333/v1/sessions
```

## Events

`GET /v1/events?session=NAME` and `GET /v1/sessions/{id}/events` stream one session's events as
Server-Sent Events. Both take the agent token or an API key and need a client id. They carry what
the `events` tool reads, so the tool must be served (`mcp.tools`) and, for an API key with a tool
list, be in it (`reya-browser key create --tools …,events`); otherwise they answer `TOOL_DISABLED`.

| parameter | meaning |
|---|---|
| `session` | the session, by name or id (`/v1/events` only) |
| `since` | resume after this event number |
| `Last-Event-ID` header | the same as `since`; sent by SSE clients that reconnect |
| `types` | comma-separated type globs, such as `tab.*,download.done` |
| `tab` | only events of this tab |

Each event is sent with its sequence number as the SSE id and its envelope as data:

```
id: 42
data: {"seq":42,"session":"…","tab":"t1","type":"tab.opened","ts":"2026-01-01T10:00:00Z","data":{…}}
```

Without a cursor the stream starts with the next event. With one, it first sends the stored events
after the cursor, then live ones, with no gaps or repeats. Two named events can appear:

- `event: gap` with `{"oldest": N, "dropped": M}` when events after the cursor are no longer kept
  (or the cursor is from before a restart of the service).
- `event: end` with `{"reason": "…"}` as the last thing sent. Reasons are `session closed`,
  `session leased to another agent`, `service stopping`, `client ended`, `closed` and
  `key no longer valid`.

A comment line `: ping` is sent every 20 seconds. Every string in an event is masked before it is
sent, so a secret value never appears. Events captured before the service learned a value (a secret
added or provided while the session ran) are left out, of the replay and of the live stream, without
a `gap` event; see [secrets.md](secrets.md#when-the-service-learns-a-value). While a person holds the
session under a private pause, the stream carries only the pause and resume events. With `sessions.private_reads`, a stream of a
session that another live agent leases is refused (`SESSION_LEASED`) or ends.

```bash
curl -sN -H "Authorization: Bearer $TOKEN" -H "X-Reya-Client: $CLIENT" \
  "http://127.0.0.1:9333/v1/events?session=work&types=tab.*,download.*"
```

Event types and payloads are described in [observability.md](observability.md#events).

## Service routes

| method and path | credential | answer |
|---|---|---|
| `GET` or `HEAD /health`, `/v1/health` | agent, operator or API key | plain JSON (not an envelope): `service`, `version`, `api`, `pid`, `uptime_s`, `listeners`, `sessions`; `api_keys_error` when the key file cannot be read; `cluster` for the operator on a front. An API key gets only `service`, `version` and `api`. |
| `GET /v1/version` | agent, operator or API key | `data.version`, `data.api` |
| `GET /v1/auth` | agent or API key | see [Authentication](#authentication) |
| `GET /v1/tools` | agent or API key | the tools this credential may call |
| `POST /v1/admin/shutdown` | operator | stop the service; `?if_idle=1` stops it only when no session exists (`API_BUSY`, 409, otherwise) |

## Operator routes

These take the operator token only. Agents never hold it. Every operator route under
`/v1/sessions/{id}` answers `SESSION_ON_NODE` on a front when the session runs on a node.

**Human in the loop** (see [human-in-the-loop.md](human-in-the-loop.md)):

| method and path | body | what it does |
|---|---|---|
| `POST /v1/sessions/{id}/pause` | `{"reason": "…", "private": true}`, both optional | pause the session; `data.paused` describes the pause |
| `POST /v1/sessions/{id}/resume` | none | end a pause; `data.resumed` |
| `POST /v1/sessions/{id}/takeover` | `{"reason": "…"}`, optional | pause and bring the window to the front |
| `POST /v1/sessions/{id}/handback` | none | end the takeover |
| `GET /v1/profiles/{name}/check?site=HOST[&cookie=NAME]` | none | is the profile still signed in to the site (from cookie names and expiry only) |

**Secrets** (see [secrets.md](secrets.md)):

| method and path | body | what it does |
|---|---|---|
| `GET /v1/secrets/requests` | none | open secret requests from agents: `data.requests`, `data.count`; each request's `sites` have their hosts in ASCII (punycode) form, `page_origin` and `own_sites` are as the request was made, and `page_moved` with `current_origin` say the session's page has moved since |
| `POST /v1/secrets/requests/{id}` | `{"value": "…", "domains": ["site"]}` | answer a request; without `domains` only the requested site that is the page's own https origin when the request was made is taken, and the answer is refused (`SECRET_SCOPE_INVALID`) if the session's page has moved since |
| `PUT /v1/sessions/{id}/secrets` | a JSON list of `{"name", "value", "kind", "domains", "any_domain", "embed_origins"}` | replace the session's host secrets (needs `secrets.source` `host` or `vault+host`, else `HOST_SECRETS_OFF`) |
| `DELETE /v1/sessions/{id}/secrets` | none | forget the session's host secrets |

Answers name secrets and count them; they never echo a value.

**Recordings and replays** (see [recording.md](recording.md)):

| method and path | what it does |
|---|---|
| `GET /v1/recordings` | list recordings |
| `GET /v1/sessions/{id}/actions` | action log entries: `?last=N`, or `?after=SEQ&limit=N` (limit at most 1000) |
| `GET /v1/sessions/{id}/thumbs/{file}` | one stored screenshot |
| `POST /v1/sessions/{id}/export` | a trace archive (zip); `?bodies=true`, `?thumbs=false`, `?dom=false` |
| `GET /v1/sessions/{id}/recording` | DOM recording state of a running session |
| `POST /v1/sessions/{id}/recording` | `{"dom": true}` or `{"dom": false}` turns DOM recording on or off |
| `GET /v1/sessions/{id}/dom` | DOM recording batches: `?after=SEQ`, `?tab=T`, `?max_kb=N` (default 4096, at most 32768) |
| `GET /v1/replays` | list replay scripts |
| `GET /v1/replays/{name}` | one script |
| `PUT /v1/replays/{name}` | store the body as a script; `?force=true` replaces one |
| `DELETE /v1/replays/{name}` | delete a script |
| `POST /v1/sessions/{id}/replay` | save a script from the session's action log: `{"name", "description", "from", "to", "last", "params", "force"}` |

**Telemetry** (see [observability.md](observability.md)):

| method and path | what it does |
|---|---|
| `GET` or `HEAD /metrics`, `/v1/metrics` | Prometheus text format |
| `GET /v1/webhooks` | configured endpoints with their counts and last error |
| `POST /v1/webhooks/{id}/test` | send a signed `webhook.test` event; `WEBHOOK_NOT_FOUND` (404) for an unknown id |

**Dashboard:** `POST /v1/dashboard/login` (optional body `{"session": "name or id"}`) makes a
one-time sign-in link (`data.url`, `data.expires_s`); `POST /v1/dashboard/signout` signs every
browser out. `reya-browser dashboard` uses them. The dashboard itself under `/ui` refuses every
bearer token; see [human-in-the-loop.md](human-in-the-loop.md).

## Errors

Every error answer is an envelope with `"ok": false` and `error.code`, `error.message` and
`error.hint`. The code is also in the `X-Reya-Error` header.

The HTTP status says whether the request itself worked. When a tool ran and the page did not
cooperate (an element not found, a wait that timed out), the status is **200** with `ok: false`:
read `error.code`. Codes about the request, the caller or the service get their own status:

| status | codes |
|---|---|
| 400 | `INVALID_PARAMS`, `CLIENT_REQUIRED` |
| 401 | `UNAUTHORIZED` |
| 403 | `FORBIDDEN_ORIGIN`, `OPERATOR_ONLY`, `AGENT_ONLY`, `HUMAN_ONLY`, `TOOL_DISABLED`, `TLS_REQUIRED`, `REMOTE_KEY_REQUIRED`, `OPERATOR_LOCAL_ONLY`, `PROFILE_NOT_ALLOWED`, `TENANT_NOT_ALLOWED` |
| 404 | `UNKNOWN_TOOL`, `SESSION_NOT_FOUND`, `CLIENT_UNKNOWN`, `ROUTE_NOT_FOUND` |
| 405 | `METHOD_NOT_ALLOWED` (with an `Allow` header) |
| 408 | `TIMEOUT` |
| 409 | `SESSION_LEASED`, `SESSION_EXISTS`, `PROFILE_IN_USE`, `HOST_SECRETS_OFF`, `SESSION_PAUSED`, `SESSION_NOT_PAUSED`, `SESSION_HEADLESS`, `FRONT_KEY_IN_USE`, `SESSION_ON_NODE` |
| 413 | `BODY_TOO_LARGE` |
| 415 | `UNSUPPORTED_MEDIA_TYPE` |
| 429 | `API_BUSY`, `SESSION_LIMIT`, `RATE_LIMITED`, `AUTH_LOCKED` |
| 500 | `INTERNAL` |
| 501 | `NOT_IMPLEMENTED` |
| 502 | `NODE_UNREACHABLE` |
| 503 | `SERVICE_UNAVAILABLE`, `SESSION_SHUTTING_DOWN`, `NO_NODE_AVAILABLE` |

Recording and replay routes map their own codes too: `RECORDING_UNAVAILABLE` and
`REPLAY_NOT_FOUND` are 404, `RECORDING_NOT_ACTIVE` and `REPLAY_EXISTS` 409, `TRACE_TOO_LARGE` 413,
`EXPORT_FAILED` 500, and `REPLAY_SCRIPT_INVALID`, `REPLAY_PARAM_INVALID` and
`REPLAY_PARAM_MISSING` 400.

`RATE_LIMITED` and `AUTH_LOCKED` carry a `Retry-After` header. A call cancelled because the service
is stopping answers `SERVICE_UNAVAILABLE` (retry once it is back); a call cancelled because its
client was ended answers `CANCELLED` with status 409. Every code is listed in
[errors.md](errors.md).

## Limits

| limit | value | answer when passed |
|---|---|---|
| request body of a tool call or session create | 4 MiB | `BODY_TOO_LARGE` |
| body of a secrets hand-over or secret answer | 256 KiB | `BODY_TOO_LARGE` |
| calls running at once | 64 | `API_BUSY` |
| clients at once | 256 | `API_BUSY` |
| event streams at once | 32 | `API_BUSY` |
| one call's duration | 30 minutes | `TIMEOUT` |
| client idle time | 15 minutes | the client expires (`CLIENT_UNKNOWN`) |

API keys have a share of the clients, streams and sessions and a request budget of their own; see
[remote-access.md](remote-access.md#limits).
