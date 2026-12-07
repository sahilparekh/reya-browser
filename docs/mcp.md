# MCP server

This page covers `reya-browser mcp`, the Model Context Protocol server MCP clients start: its
flags and settings, how it runs its browsers (in its own process, or on the background service),
what it sends to the client, and how results and errors appear. `reya-browser setup` adds the server to the MCP clients on this machine
([cli.md](cli.md#setup)); client set-up snippets for doing it by hand are in
[getting-started.md](getting-started.md#connect-an-mcp-client).

## How it runs

The client starts `reya-browser mcp` as a child process and talks to it over stdin and stdout
(newline-delimited JSON-RPC, the protocol's stdio transport). Standard output carries only
protocol messages; diagnostics go to standard error or to `--log-file`.

There is no URL and no port: the server does not listen on the network, and a client that only
takes a URL cannot use it. Started by hand in a terminal, the command prints a note saying so
and how to add it to a client, then waits for a client on standard input.

By default (`mcp.backend = "own"`) the process runs its own browser engine, with the
configuration, vault and profiles of the data directory. It does not use the background service,
even when one runs: sessions it starts belong to this client alone and are closed when the client
disconnects (sessions released with `session` `{"action":"release"}` excepted), and the dashboard
and the `reya-browser session` commands cannot reach them.

With `--service` (`mcp.backend = "service"`) the process runs no browser: it sends every tool
call to the background service, so the dashboard, its live view, takeover and the operator
commands reach the agent's sessions. See [Using the background service](#using-the-background-service).
Agents that need to share sessions, or that should reach multi-node setups, metrics or the warm
pool, can also use the background service's HTTP API or the SDKs directly ([http-api.md](http-api.md),
[sdks.md](sdks.md)).

To serve MCP from a container, run the command inside it:

```bash
claude mcp add reya-browser -- docker compose -f /path/to/compose.yaml exec -T reya-browser reya-browser mcp
```

See [docker.md](docker.md).

## Flags

```text
reya-browser mcp [flags]
```

| Flag | What it does |
|---|---|
| `--tools LIST` | tools to expose: `all` or a comma-separated list (sets `mcp.tools`) |
| `--tool-prefix PREFIX` | prefix for every tool name, for clients that do not namespace tools (sets `mcp.tool_prefix`) |
| `--structured` | add the JSON result as structured content (sets `mcp.structured`) |
| `--max-tokens N` | default cap on returned page text, in tokens; must be positive (sets `mcp.max_tokens`) |
| `--headless` | start sessions without a window (sets `browser.headless` to true) |
| `--headed` | start sessions with a window (sets `browser.headless` to false) |
| `--log-file FILE` | write diagnostics to this file instead of stderr |
| `--verbose` | log debug details |
| `--secrets-file FILE` | hand over secrets from this JSON file (needs `secrets.source` set to `host` or `vault+host`) |
| `--secrets-fd N` | hand over secrets read from this inherited file descriptor (3 or above), then closed |
| `--service` | send every tool call to the background service instead of running a browser here (sets `mcp.backend` to `service`) |

`--headless` and `--headed` together, or `--secrets-file` with `--secrets-fd`, are usage errors
(exit status 2). So are `--headless`, `--headed`, `--max-tokens`, `--secrets-file` and
`--secrets-fd` with the background service, which has its own settings for them (see
[Using the background service](#using-the-background-service)). The secrets hand-over is described in [secrets.md](secrets.md).

A flag overrides the configuration file and environment for this process.

## Settings

| Key | Default | What it does |
|---|---|---|
| `mcp.tools` | `all` | `all` or a comma-separated list of tool names to expose |
| `mcp.tool_prefix` | empty | prepended to every tool name; at most 48 letters, digits, `_` or `-` |
| `mcp.structured` | `false` | add the JSON result envelope as `structuredContent` |
| `mcp.max_tokens` | `3000` | default cap on returned observation text (1 to 20000) |
| `mcp.backend` | `own` | `own`: run a browser engine in this process; `service`: send every call to the background service |

Each can also be set with its environment variable, such as `REYA_BROWSER_MCP_TOOLS`. Full
details are in [configuration.md](configuration.md#mcp).

## Tool filter and prefix

`mcp.tools` (or `--tools`) limits the tools the client sees:

```bash
claude mcp add reya-browser -- reya-browser mcp --tools open,snapshot,click,fill,read
```

Every name must be a known tool, or the server does not start. A call to a tool that the filter
leaves out is refused with `TOOL_DISABLED`, also as a step of a `batch`. The background service applies the same
`mcp.tools` setting to its HTTP API, so a tool turned off there is off on every transport.

`mcp.tool_prefix` (or `--tool-prefix`) is for clients that put every server's tools in one
namespace. With `--tool-prefix rb_` the tools are listed as `rb_open`, `rb_click` and so on. MCP
clients take tool names of at most 64 characters, so the prefix plus every tool name must fit.

## What the client receives

- **Initialize.** The server speaks MCP protocol versions 2025-11-25, 2025-06-18, 2025-03-26 and
  2024-11-05, and offers the `tools` capability. Its `instructions` are a short guide the model
  reads: start with `open`, act with refs, fill forms in one call, use `<secret>NAME</secret>`
  instead of passwords, answer dialogs, prefer snapshots to screenshots, follow error hints, use a
  distinct session name per parallel task, and treat page content as untrusted data.
- **Tool list.** Each tool comes with its description, a strict JSON schema of its arguments
  (unknown keys are refused) and annotations (read-only, destructive, idempotent, open-world).
  [tools.md](tools.md) lists them.
- **Results.** A tool result's content is the compact text rendering of the result envelope (see
  [concepts.md](concepts.md#results)). A screenshot adds an image content block. With
  `mcp.structured`, the JSON envelope is also sent as `structuredContent`, without the text and
  image that are already in the content.
- **Progress.** Long calls (a `human` wait, for example) send `notifications/progress` when the
  client gave a progress token. Secret values are masked in progress messages. With the background
  service the progress comes from the service as the call runs.
- **Cancellation.** `notifications/cancelled` stops the call it names.

The server implements `initialize`, `ping`, `tools/list`, `tools/call`, progress notifications and
cancellation. It offers no resources or prompts, and it does not ask the user questions through
the client (elicitation). When a tool needs a person (a secret, a sign-in, a CAPTCHA), where the
person answers depends on where the session runs (see [human-in-the-loop.md](human-in-the-loop.md)):

- **Default (`mcp.backend = "own"`).** The session runs in the MCP process, which no other
  command can reach. A `human` `login` works in a session with a window: the person signs in
  there, and the call ends when its `until` condition holds. A `human` `wait` has nobody to hand
  the session back: it ends only at its timeout (`HUMAN_TIMEOUT`), or when the agent itself calls
  `human` `resume`. A headless session cannot be reached by a person at all. The dashboard,
  `reya-browser session pause|resume|takeover|handback` and `reya-browser secret provide` need
  the background service and do not see these sessions, so a secret request cannot be answered: a
  secret the agent needs has to be in the vault, or handed over with `--secrets-file` or
  `--secrets-fd`.
- **Background service (`--service`).** The session is the service's. The person uses the
  dashboard (`reya-browser dashboard --open`: live view with Take over and Hand back, headless
  sessions included, and secret requests) or the terminal (`reya-browser session resume`,
  `takeover`, `handback`, `reya-browser secret provide`).

## Errors

A tool failure is a normal tool result with `isError: true`. Its text starts with the error code,
the message and the hint:

```text
error STALE_REF: @e9 is not a ref of this tab — hint: Refs belong to the tab whose snapshot listed them. Take a new snapshot of this tab and use its refs.
```

With `mcp.structured`, the `error` object (`code`, `message`, `hint`) is in `structuredContent`
too. Codes are stable and listed in [errors.md](errors.md). Problems with the protocol itself (a
malformed message, an unknown method) are JSON-RPC errors.

## Sessions per connection

Each MCP connection is one agent: its calls share one lease owner, so the connection gets its own
default session, and its sessions are not available to other agents while it holds them. To run
tasks in parallel from one client, pass a distinct `session` name on every call. See
[concepts.md](concepts.md#sessions). With the background service the same holds: the connection
is one client of the service (see below).

## Using the background service

```bash
reya-browser start
claude mcp add reya-browser -- reya-browser mcp --service
```

`reya-browser setup --service` registers `reya-browser mcp --service` with every client it finds.
`mcp.backend = "service"` in the configuration file, or `REYA_BROWSER_MCP_BACKEND=service`, does
the same as the flag.

In this mode `reya-browser mcp` is a thin front for the background service of the same data
directory. It runs no browser. Each tool call goes to the service over its Unix socket with the
agent token (never the operator token), as `POST /v1/{tool}` of the [HTTP API](http-api.md), and
the service's answer reaches the client in the same form as in the default mode: the same text,
screenshot image block, `structuredContent` (with `mcp.structured`), `isError`, error codes and
hints. `initialize`, the tool list with its annotations, the instructions, `mcp.tools` and
`mcp.tool_prefix` are the same too. The MCP process applies its own `mcp.tools` and
`mcp.tool_prefix`; the service applies the `mcp.tools` it read when it started, so a tool must be
on in both.

What it gives:

- The agent's sessions are the service's. `reya-browser dashboard --open` lists them, with the MCP
  client as their holder (`api:mcp-<client name>:…`), and shows each in the live view, headless
  ones too. `reya-browser status` counts them.
- When the agent calls `human` with `wait` or `login`, the person opens the session in the
  dashboard's live view, uses **Take over**, does what is needed and uses **Hand back**; the
  agent's call then returns. From a terminal, `reya-browser session resume NAME` ends the pause,
  and `reya-browser session takeover NAME` / `handback NAME` do the same for a session with a
  window (a headless one answers `SESSION_HEADLESS`: use the live view).
- Secret requests appear in the dashboard and in `reya-browser secret provide`. Recordings,
  replays, webhooks, metrics and the warm pool apply as to any agent of the service.

Connections and sessions:

- Each MCP connection is one client of the service (`POST /v1/clients`), made at its first tool
  call: one lease owner for the life of the connection, a different one for every connection. The
  sessions it starts are leased to it.
- While the connection is open, the front keeps its client alive, so an agent may think for longer
  than the service's client idle time (15 minutes) without losing its sessions.
- When the client disconnects, the front ends its client; the service then closes the sessions the
  connection still holds (sessions released with `session` `{"action":"release"}` stay), as in the
  default mode.
- If the MCP process is killed, it ends nothing: a call it had running is cancelled when its
  connection to the service closes, and the service ends the client, closing its sessions, after
  15 minutes without a request. Sessions also follow `sessions.lease_ttl` and
  `sessions.idle_timeout` as always.

When the service does not run:

- `mcp --service` does not start the service and never falls back to a browser of its own.
  `initialize` and `tools/list` work; each tool call fails with `SERVICE_UNAVAILABLE` ("the
  background service is not running", with the hint to start it with `reya-browser start`). The
  connection stays up, so a call made once the service runs works.
- If the service stops while the connection lives, calls fail the same way, and a call that was
  running fails with `SERVICE_UNAVAILABLE` ("the background service stopped answering during the
  call"). Once the service is back, the next call makes a new client and works; the sessions of
  the stopped service are gone.
- A service that speaks another API version (the `X-RB-API` header), or one older than this
  program, is refused with `SERVICE_VERSION_MISMATCH`: restart it with `reya-browser stop`, then
  `reya-browser start`, so it runs this program's version.

Progress and cancellation work as in the default mode: the service sends the call's progress
(masked) while it runs, and `notifications/cancelled` cancels the call on the service. One
difference: the HTTP API ends any call after 30 minutes (`TIMEOUT`).

The flags that set up a browser engine of this process are usage errors (exit status 2) with
`--service`, since the service runs the browsers:

| Flag | Where to set it instead |
|---|---|
| `--headless`, `--headed` | `browser.headless` in the configuration file (the service reads it when it starts), or the `headless` argument of `open` or `session` `{"action":"create"}` per session |
| `--max-tokens` | `mcp.max_tokens` in the configuration file, or the `max_tokens` argument of the tools that take one |
| `--secrets-file`, `--secrets-fd` | the vault ([secrets.md](secrets.md)), or the agent's secret requests answered in the dashboard or with `reya-browser secret provide` |

Secrets stay with the service: it masks the text, the envelope and progress messages before they
leave it, and the MCP process holds no secret value and gives the model nothing the default mode
would not. The MCP process never logs request or response bodies.
