# SDKs

This page introduces the Python and TypeScript clients for the background service's agent API:
what they cover, how to install them, and how they stay in step with the
service. Each SDK's own README is the full reference.

| | Python | TypeScript |
|---|---|---|
| Reference | [sdk/python/README.md](../sdk/python/README.md) | [sdk/typescript/README.md](../sdk/typescript/README.md) |
| Runtime | Python 3.10 or later, standard library only | Node.js 18 or later, ESM with type declarations, no runtime dependencies |
| Style | `Client` (synchronous) and `AsyncClient` (asyncio) | `ReyaBrowser` (promises) |
| Package name | `reya-browser` | `reya-browser` |

## Install

The SDKs are client libraries only: they do not contain the `reya-browser` program or the MCP
server. Install the program first ([getting-started.md](getting-started.md)); `pip install
reya-browser` alone gives an MCP client nothing to start.

Both SDKs are published under the name `reya-browser`, at the same version as the service they
were built from.

Python:

```bash
pip install reya-browser
```

TypeScript:

```bash
npm install reya-browser
```

The npm package is not published yet (the Python one is). Until it is, install the TypeScript
SDK from a checkout as described below.

Either can also be installed from a checkout of this repository (`pip install ./sdk/python`, or
`npm ci && npm pack` in `sdk/typescript`).

Both talk to the background service, so start it first:

```bash
reya-browser start
```

## A first call

Python ([example](../sdk/python/README.md#example)):

```python
from reya_browser import Client

with Client(name="my-agent") as rb:
    with rb.create_session(name="demo", headless=True) as s:
        r = s.open(url="https://example.com")
        print(r.title)
        print(r.snapshot.text if r.snapshot else "")
```

TypeScript ([example](../sdk/typescript/README.md#example)):

```ts
import { ReyaBrowser } from "reya-browser";

const rb = new ReyaBrowser({ name: "my-agent" });
try {
  const s = await rb.createSession({ name: "demo", headless: true });
  const r = await s.open({ url: "https://example.com" });
  console.log(r.title, r.snapshot?.text);
  await s.close();
} finally {
  await rb.close();
}
```

## What they do

- **Every tool is a typed method.** `open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`,
  `screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`,
  `session`, `profile`, `secret`, `human` and `record`, with typed arguments and result types.
- **Connection and credentials.** They find the running service and its agent token the way the
  CLI does, introduce themselves as an API client (the `X-Reya-Client` handshake), and end the
  client when closed, which closes the sessions it still holds. The Python client also takes
  the service's Unix socket (`unix:///path/to/rb.sock`, or by default when the service runs on
  this machine), which stays local behind a proxy on the same machine. See "Connecting" in each README
  ([Python](../sdk/python/README.md#connecting), [TypeScript](../sdk/typescript/README.md#connecting)).
- **Remote use.** From another machine they take an API key and the service's `https://` address,
  verify TLS (with an extra CA file if needed), and refuse to send a credential over plain HTTP to
  another host. See "Remote use with an API key"
  ([Python](../sdk/python/README.md#remote-use-with-an-api-key),
  [TypeScript](../sdk/typescript/README.md#remote-use-with-an-api-key)) and
  [remote-access.md](remote-access.md).
- **Errors.** A failed call raises (Python) or rejects with (TypeScript) an error carrying the
  service's `code`, message and `hint`, with subclasses for timeouts, cancellation, connection,
  authentication, rate limits and forbidden resources. Read-only and idempotent calls refused with
  `RATE_LIMITED` are retried after the service's Retry-After, within limits. See "Calls, results
  and errors" ([Python](../sdk/python/README.md#calls-results-and-errors),
  [TypeScript](../sdk/typescript/README.md#calls-results-and-errors)) and [errors.md](errors.md).
- **Event streams.** A session's events as a live stream, with gaps reported. A stream needs the
  `events` tool: the service must serve it (`mcp.tools`), and an API key with a tool list must
  include it, or the stream is refused with `TOOL_DISABLED`.
- **Secrets.** They never accept, send or log a secret value: a secret argument is a placeholder
  (`secret_ref("NAME")` in Python, `secretRef("NAME")` in TypeScript, both giving
  `<secret>NAME</secret>`). See [secrets.md](secrets.md).

## Not covered

The SDKs cover only what the agent token may do. Operator functions (providing secrets, taking
over a session, dashboard links, webhooks, the recordings and replay-library routes, forced closes,
stopping the service) take the operator token and are not part of them; use the `reya-browser`
CLI. The agent's own `record` tool is included. The TypeScript client cannot use the Unix socket
and connects over TCP.

## Generated from the registry

The tool methods, argument types, result types, the list of error codes and the set of retryable
tools are generated from the service's own tool registry, so an SDK matches the service built from
the same commit. The generator also writes `sdk/catalog.json`, the machine-readable list of served
tools and error codes. After changing a tool, regenerate from the repository root:

```bash
go generate ./sdk/...        # or: go run ./sdk/gen
```

CI runs `go run ./sdk/gen -check`, which fails when a generated file is out of date. Never edit
the generated files by hand. How SDK versions will track service versions is described in
[versioning.md](versioning.md).
