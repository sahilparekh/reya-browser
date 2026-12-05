# Observability: metrics, webhooks and events

This page covers what the background service tells you about itself: Prometheus metrics, webhooks
that send selected events to your endpoints, and the event log that agents and operators read.
For the action log of what agents did, see [recording.md](recording.md).

## Metrics

`GET /metrics` (also `/v1/metrics`) on the service's listener returns Prometheus text format 0.0.4.
It takes the **operator token**, like the other operator routes: the agent token, API keys and
requests without a token are refused. Metrics say nothing an agent needs, and the loopback port can
also be reached by other local users and by pages in the browser.

A Prometheus job on this machine can read the token from the token file (`reya-browser paths` shows
the data directory):

```yaml
scrape_configs:
  - job_name: reya-browser
    static_configs: [{ targets: ["127.0.0.1:9333"] }]
    authorization: { credentials_file: /path/to/data/operator-token }
```

To check by hand:

```bash
DATA=$(reya-browser paths | awk '/^data/ {sub(/^data +/, ""); print}')
curl -s -H "Authorization: Bearer $(cat "$DATA/operator-token")" http://127.0.0.1:9333/metrics
```

Families (label values come only from fixed sets; anything else is counted as `other`, and no label
ever holds a URL, a session or profile name, or a secret):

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
| `reya_api_keys_active` | gauge | |
| `reya_api_key_requests_total` | counter | `key` (the key id) |
| `reya_api_auth_refused_total` | counter | `reason` |
| `reya_api_rate_limited_total` | counter | `scope` (`key`, `source`, `global`) |
| `reya_node_up`, `reya_node_draining`, `reya_node_sessions` | gauge | `node` (a front's nodes) |
| `reya_node_calls_total` | counter | `node`, `outcome` (`ok`, `error`, `refused`, `unreachable`, `cancelled`) |
| `reya_node_errors_total` | counter | `node`, `kind` |
| `reya_node_health_checks_total` | counter | `node`, `outcome` (`ok`, `failed`) |
| `reya_node_call_duration_seconds` | histogram | `node` |
| `reya_node_conflicts_total` | counter | `node` |

Tool calls are counted for calls served by the background service's HTTP API. A `reya-browser mcp`
process runs its own browser service and has no metrics endpoint. The `reya_pool_*` families are
described in [warm-pool.md](warm-pool.md), the `reya_api_*` families in
[remote-access.md](remote-access.md), and the `reya_node_*` families in
[multi-node.md](multi-node.md).

## Webhooks

The service can send selected events to HTTP endpoints you configure, for example to page you when
an agent is waiting for a person. Endpoints are configuration only: no agent tool, agent route or
agent command can add, change, list or test them, and the service has no route that changes them.

To set them up, add them to `config.toml` and restart the service:

```toml
[webhooks]
urls = ["https://hooks.example.com/reya"]   # https (http only to loopback unless allow_http); no user:pass@
events = ["session.*", "stealth.wall"]       # names or globs; empty means the default set
allow_http = false
timeout = "10s"          # one attempt, answer included (1s-60s)
max_attempts = 8         # tries per event (1-20)
queue_size = 1000        # events waiting per endpoint (1-100000)
```

Then give each receiver its signing secret:

```bash
reya-browser webhook list          # endpoint ids, scheme and host, events
reya-browser webhook secret ID     # the endpoint's secret (whsec_…), for its receiver
reya-browser webhook rotate        # new key: every endpoint's secret changes from its next delivery
reya-browser webhook test ID       # send a signed webhook.test through the running service
```

### Events that can be sent

`session.created`, `session.ready`, `session.closed`, `session.crashed`, `session.paused`,
`session.resumed`, `session.pause_expired`, `stealth.wall` (a CAPTCHA, bot check or sign-in wall),
`download.done`, `download.failed`, `secret.requested`, `secret.provided`, `display.failed`,
`browser.crashed`, `browser.restarted`, `browser.unresponsive`, `tab.crashed`,
`profile.force_closed`; for API keys `key.created`, `key.rotated`, `key.revoked`, `key.expired`,
`auth.failed`, `auth.locked`; and for a front `node.up`, `node.down`, `node.draining`,
`node.restarted`.

The default set, used when `webhooks.events` is empty, is `session.ready`, `session.closed`,
`session.crashed`, `session.paused`, `session.resumed`, `session.pause_expired`, `stealth.wall`,
`download.done`, `secret.requested`, `display.failed` and `browser.crashed`.

High-volume events (network, console, tabs, leases) cannot be chosen. A pattern that selects
nothing that can be sent is refused.

### Deliveries

Each delivery is a `POST` whose body is the event exactly as the event bus stored it
(`{"seq","session","tab","type","ts","data"}`), with every secret value already replaced by
`[secret:NAME]`; it is masked once more just before it is sent. Events captured while a person had
a session under a private pause are never sent. Headers:

| header | value |
|---|---|
| `Reya-Signature` | `t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>." + body)>` |
| `Reya-Event-Type` | the event type, or `webhook.test` |
| `Reya-Event-Id` | `<run>-<seq>`, unique across restarts of the service |
| `Reya-Delivery` | random id of the delivery, the same on every retry of it |
| `Reya-Attempt` | attempt number, from 1 |
| `Reya-Webhook-Id` | the endpoint's id (`wh_…`, derived from its URL) |

To verify a delivery, compute the HMAC-SHA256 over the exact body bytes with the endpoint's secret,
compare it in constant time with every `v1` value, and refuse times more than five minutes from your
clock. In Python:

```python
import hashlib, hmac, time

def verify(secret: bytes, header: str, body: bytes) -> bool:
    parts = [p.split("=", 1) for p in header.split(",")]
    t = next(v for k, v in parts if k == "t")
    if abs(time.time() - int(t)) > 300:
        return False
    want = hmac.new(secret, t.encode() + b"." + body, hashlib.sha256).hexdigest()
    return any(hmac.compare_digest(want, v) for k, v in parts if k == "v1")
```

Use the whole string that `reya-browser webhook secret ID` prints, `whsec_` included, as the HMAC key.

Every endpoint has its own secret, derived from a random key the service keeps in `webhook-key`
(mode `0600`) in its data directory. Secrets are printed only by `reya-browser webhook secret`;
they never appear in logs, errors, `reya-browser doctor` output or any API answer. The service
shows an endpoint's URL as scheme and host only, since paths and queries often hold tokens.

How deliveries behave:

- **Never in the way.** Events go into a bounded queue per endpoint and are sent by one worker per
  endpoint, in order. A full queue drops the event and counts it. Publishing events and agents'
  calls never wait for a webhook.
- **Retries.** Network errors, timeouts, `408`, `425`, `429` and `5xx` are retried after 1 s, 2 s,
  4 s, … (doubling, at most 5 minutes, ±20%), or after `Retry-After` when the endpoint sends one
  (also at most 5 minutes), until `max_attempts`. Other answers are final: `2xx` is delivered, any
  other `4xx` is refused.
- **Redirects** are never followed: a `3xx` answer is a failed delivery, so an endpoint cannot send
  deliveries on to another host.
- **Answers.** At most 64 KiB of an answer is read, then the connection is dropped. `timeout` bounds
  the whole attempt, so a slow or endless answer cannot hold a worker.
- **Stopping.** A stopping service stops reading events, sends what is queued for up to five seconds
  without further retries, then cancels what is in flight and counts the rest as abandoned. Queues
  live in memory: events not delivered when the service stops are not sent after a restart.
- **Proxies.** Deliveries honour the standard `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` variables
  of the service.

An operator can see each endpoint's counts and last error with `GET /v1/webhooks`, and send a test
with `POST /v1/webhooks/{id}/test`; both take the operator token (see
[http-api.md](http-api.md#operator-routes)).

## Events

Everything notable that happens in the service is published once on its event bus: a tab opened, a
dialog shown, a download finished, a browser crashed, a session paused, a key revoked. Agent
notices, the `events` tool, event streams, webhooks, metrics and the recorder all read from it.

Every event has the same envelope:

| field | meaning |
|---|---|
| `seq` | global sequence number, from 1, one per stored event; a single cursor works across sessions |
| `session` | the session id, or empty for service-wide events |
| `tab` | the tab id (`t1`, `t2`, …), when the event concerns one |
| `type` | a dotted name such as `tab.opened` |
| `ts` | when the event was stored |
| `data` | the event's payload (JSON) |

Event types come in families. Among them: `session.*` (`session.created`, `session.ready`,
`session.paused`, `session.closed`, …), `tab.*` (`tab.opened`, `tab.closed`, `tab.crashed`),
`dialog.*`, `download.*`, `lease.*`, browser events (`browser.crashed`, `browser.restarted`,
`browser.unresponsive`), network events (one per request, response and failure), `secret.*`,
`stealth.wall`, recording events (`record.started`, `record.limit`, …), `replay.*`, and the
service-wide `key.*`, `auth.*`, `node.*` and display events (`display.failed`). The envelope is stable; the payloads of
individual types may still change (see [versioning.md](versioning.md)).

### Reading events

- **Agents** get recent events as notices on each tool result (the `notices` field of the envelope,
  with a `cursor`). To catch up on what they missed, they call the `events` tool with `since` set to
  the last cursor, optional `types` globs (`tab.*`, `download.done`) and `wait_ms` (up to 60000) to
  wait for new events. See [tools.md](tools.md#events).
- **Programs** stream one session's events over Server-Sent Events: `GET /v1/events?session=NAME`
  or `GET /v1/sessions/{id}/events`, resuming with `Last-Event-ID`. See
  [http-api.md](http-api.md#events).
- **Operators** get selected events pushed to their endpoints with [webhooks](#webhooks).

### Who sees what

- Agents read the events of their own sessions only. Service-wide events (`key.*`, `auth.*`,
  `node.*`) never reach agents.
- Events captured while a person had a session under a private pause are kept from agents and from
  webhooks; only the operator's readers get them. An agent's event stream carries only the pause and
  resume events until such a pause ends.
- DOM recording events (`record.started`, `record.stopped`, `record.dropped`, and `record.limit`
  for DOM recordings) are the operator's only.
- `action.done` (one per logged agent command) is kept apart from the session's other events, in a
  ring of its own, so a busy action log never pushes other events out. Only the `events` tool
  (`POST /v1/events` over HTTP) returns it, and only when it asks for that type by name:
  `types: ["action.done"]`. An empty type list, or `*`, leaves it out. The SSE streams
  (`GET /v1/events`, `GET /v1/sessions/{id}/events`) never carry it, even with `types=action.done`;
  operators read the action log with `reya-browser trace log`.
- Every string in an event is masked before it leaves the service, so a secret value never
  appears.

Events are kept in memory in bounded rings per session. A reader whose cursor has fallen out of what
is kept is told so with a gap rather than silently missing events. Nothing of the event log survives
a restart of the service.
