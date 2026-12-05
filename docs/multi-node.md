# Several machines behind one address

This page covers running several services behind one address: one service, the **front**, places
its agents' sessions on other services, the **nodes**, and forwards every call about a session to
the node that runs it. Agents keep talking to the front alone, with the same HTTP API, MCP tools and
SDKs, and need to know nothing about nodes. With no node configured, none of this exists and
nothing changes.

## Set up a node

A node is an ordinary service set up for remote access (TLS, `server.bind`, `server.allow_remote`;
see [remote-access.md](remote-access.md)) with a **front key** made on it. On each node:

```bash
reya-browser key create front-1 --front --out /secure/place/front-1.key
reya-browser start
```

Copy the key file to the front (keep it `0600`), with the node's CA certificate if the node's
certificate is not signed by a CA the front trusts.

## Add nodes to the front

On the front:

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

`reya-browser node add` takes:

| flag | meaning |
|---|---|
| `--url` | the node's address, `https://host:port` |
| `--key-file` | a file (mode `0600`) holding the node's front key |
| `--ca-file` | PEM certificates to trust for the node |
| `--labels` | labels sessions can ask for, `k=v,...` |
| `--weight` | the node's share of new sessions, 1 to 100 (default 1) |
| `--max-sessions` | the front's sessions on the node at most (default the node's limit) |
| `--profiles` | persistent profiles that live on the node; their sessions go there |
| `--dashboard-url` | where the node's dashboard is, shown next to its sessions |
| `--insecure-http` | allow `http://` to a host that is not loopback (the key crosses the network unencrypted) |
| `--json` | print the node and the check as JSON |

Other commands (see [cli.md](cli.md#node)):

- `reya-browser node test NAME` calls the node with its key and says what it answers.
- `reya-browser node drain NAME` stops new sessions on a node (its sessions run on);
  `reya-browser node undrain NAME` lifts it.
- `reya-browser node remove NAME` refuses while the node holds sessions of this front, or cannot be
  asked, unless `--force`. A removed node's routes go, and the front ends the clients it had there.

A running front picks up these changes at once. Adding the first node, or removing the last, takes
effect when the front restarts. Only the background service (`reya-browser start`, whose HTTP API
agents use) is a front: a stdio `reya-browser mcp` process runs its own browsers and never reaches
nodes.

## One key per front

Each front needs front keys of its own. A front sends a random id of its own in the `Reya-Front`
header (kept in its data directory as `front-id`), and a node refuses a second front on the same key
with `FRONT_KEY_IN_USE` (409) while the first used it in the last 10 minutes or holds sessions there.
Fronts do not chain: a service that has nodes refuses a front key with `FRONT_KEY_IN_USE` too.

## The node's key

The key is copied into the front's data directory (`nodes/<name>.key`, `0600`, in a `0700` folder; a
file others can read, or a link, is refused). Nothing prints, logs or returns it. It is sent only to
the node's address:

- over HTTPS (TLS 1.2 or later, the system's CAs plus `--ca-file`; there is no way to skip
  verification), or
- over plain HTTP to a loopback address, or to another address only with `--insecure-http`.

Redirects are not followed and no proxy from the environment is used.

## Placement

`POST /v1/sessions` on a front also takes `"node"` (a node's name, or `"local"` for the front
itself) and `"node_labels"` (`{"region": "eu"}`: only nodes with these labels). Otherwise, and for
sessions an unnamed call or a default name creates, the front picks among the nodes that are up,
not draining, match the labels, can run a window when one is asked for, and have room: the one with
the fewest sessions for its weight and capacity.

- A persistent profile goes to the node that has it (or that `--profiles` pins it to), and nowhere
  else.
- With `cluster.local = true` the front runs the session itself when no node fits and no labels were
  asked for.
- When nothing fits, the call fails with `NO_NODE_AVAILABLE` and says why (unreachable, draining,
  full, no matching labels, no window possible).
- A session never moves. When its node does not answer, calls fail with `NODE_UNREACHABLE`, and the
  session is not made again elsewhere.
- Concurrent creates are counted as they are placed, so neither a key's limit nor a session name can
  be passed by racing.

## Routing

Every call about a session, over HTTP or MCP, batches and replay runs included, runs on its node,
and its result comes back as the node gave it, errors included. A cancelled call is cancelled on the
node. Unnamed calls go where the caller's last session is.

- `GET /v1/sessions` and `session` with `action: "list"` ask every node and name each session's
  node (`"node"`). When a node does not answer, its sessions are missing, and the list says so in
  `unreachable_nodes` and a cluster.partial notice. Profile lists do the same.
- Event streams through the front relay the node's events, with the node's ids as cursors
  (`Last-Event-ID` resumes). When the connection to a node drops, the relay resumes after the last
  event it passed on; when the node restarted or stays unreachable, the stream ends with an
  `event: gap` saying why.
- Calls that name no session and make none (`secret`, `record`, `human`, events) follow the session
  they name, or the caller's last one, and never make a session.
- With `cluster.local = false` the front answers nothing from its own vault, profiles, replay
  library or sessions. Only session and profile lists are its own (merged from the nodes), and a
  call that names no session of the caller's on a node gets `SESSION_NOT_FOUND`.

## Bounds

- A result larger than 64 MiB is refused with `RESULT_TOO_LARGE`. The front holds at most 512 MiB of
  node answers at once; beyond that calls get `SERVICE_UNAVAILABLE` (retry).
- A node answer that sends nothing for 2 minutes, or an event stream silent (pings included) for 90
  seconds, is dropped as a failed node.
- A forwarded call with no deadline of its own ends after 30 minutes.
- A relayed event line may be at most 1 MiB and an event 4 MiB; past that the stream from that node
  is treated as failed.
- Text a node reports (states, names, versions, errors) is stripped of control characters before it
  is shown or logged, and sessions whose names or ids carry them are not routed.
- At most 64 nodes.

## Tenancy

The front applies its own keys' tools, profiles, secrets and session limits, across all nodes. A
key's `--max-sessions` counts its sessions everywhere; by default it is half of the nodes' and the
front's capacity.

To a node, every call of the front comes with the front key and a `Reya-Tenant` header: `local` for
the front's own machine's agents, else the id of the front's API key. The node keeps each tenant
apart as it keeps keys apart, and counts them together against the front key's own limits:

- sessions share the front key's bound;
- clients and event streams are shared out per tenant: each tenant gets at most the key's own client
  or stream limit, and the other tenants always leave room for `local` (a quarter of that limit, at
  least one);
- on the front, one tenant may hold at most 64 clients per node.

Only a key made with `--front` may send the header, and it must. Any other credential that sends it,
and a front key that sends none or one that is not 1 to 64 characters of `a-z`, `0-9`, `_` and `-`,
gets `TENANT_NOT_ALLOWED`. A front key has the agent role and nothing more. One API key's sessions do
not exist for another key or for the front's agent token, by name or id, on the front as on its
nodes. When a key of the front is revoked, expires or is removed, its sessions on every node are
closed too (retried until the node answers), and a rotated key's calls in flight end.

## What stays on the node

Browsers, profiles, the vault and host secrets, downloads, recordings, traces, replays, human
takeover, secret requests and the live view belong to the node and its operator.

- Secret placeholders are resolved on the node: the front never sees a value.
- A secret request waits for the node's operator.
- The front's operator routes for a session on a node (hand-over of secrets, pause, resume,
  takeover, handback, close, and every other operator route under `/v1/sessions/{id}`) answer
  `SESSION_ON_NODE` with the node's name and dashboard, since operator actions are never sent to a
  node with the front's agent key.
- `reya-browser node list`, `reya-browser status` and the operator's `/health` (its `cluster`
  member) show each node's state and the front's sessions waiting there for a person or a secret.
- Recording and replay calls run on the session's node, with that node's replay library. The front's
  own library is used only by sessions the front runs itself.

## Health

The front checks each node every `cluster.health_interval` with its key (`GET /v1/auth`, which tells
a front key the node's sessions, limit and the sessions it runs for the front). A node is down after
two failed checks in a row and up again after two good ones; while it is down the checks back off up
to a minute.

When a node's service restarts, its sessions are gone: calls naming them fail with
`SESSION_NOT_FOUND` saying so. A front that restarts finds its sessions again on the nodes (from the
nodes' first answers only, and only for keys it still has; sessions of keys it no longer has are
closed). The sessions of agents that were connected when it stopped are closed with their clients,
as on a single service, and released sessions stay.

## Events and metrics

Events: `node.up`, `node.down`, `node.draining` and `node.restarted`. They name the node and carry
counts and reasons; agents never see them; they can be sent to webhooks.

Metrics, on the front's operator-only `/metrics`: `reya_node_up{node}`, `reya_node_draining{node}`,
`reya_node_sessions{node}`, `reya_node_calls_total{node,outcome}`, `reya_node_errors_total{node,kind}`,
`reya_node_health_checks_total{node,outcome}`, `reya_node_call_duration_seconds{node}` and
`reya_node_conflicts_total{node}`. A node's report is believed only about itself: a session it claims
that the front routes to another node (same id or name for that key) is ignored, logged as a warning
and counted in `reya_node_conflicts_total`. See [observability.md](observability.md#metrics).

## Dashboard

The front's dashboard lists the sessions on nodes ("On nodes": session, node, state, tenant) with a
link to each node's dashboard (`--dashboard-url`). Live view, takeover and secrets for them are on
that node's dashboard.

## Limits

- Progress notifications of a forwarded call are not relayed. A forwarded call runs as the node's HTTP API runs it, and a call that needs a person waits
  for the node's operator or fails with the node's error.
- An `api-keys.json` that holds a front key cannot be read by releases from before front keys.
