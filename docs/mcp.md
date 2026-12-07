# MCP server

This page covers `reya-browser mcp`, the Model Context Protocol server MCP clients start: its
flags and settings, how it runs its browsers, what it sends to the client, and how results and
errors appear. `reya-browser setup` adds the server to the MCP clients on this machine
([cli.md](cli.md#setup)); client set-up snippets for doing it by hand are in
[getting-started.md](getting-started.md#connect-an-mcp-client).

## How it runs

The client starts `reya-browser mcp` as a child process and talks to it over stdin and stdout
(newline-delimited JSON-RPC, the protocol's stdio transport). Standard output carries only
protocol messages; diagnostics go to standard error or to `--log-file`.

There is no URL and no port: the server does not listen on the network, and a client that only
takes a URL cannot use it. Started by hand in a terminal, the command prints a note saying so
and how to add it to a client, then waits for a client on standard input.

The process runs its own browser engine, with the configuration, vault and profiles of the data
directory. It does not use the background service, even when one runs: sessions it starts belong
to this client alone and are closed when the client disconnects (sessions released with
`session` `{"action":"release"}` excepted). Agents that need to share sessions, or that should
reach multi-node setups, the dashboard, metrics or the warm pool, use the background service's
HTTP API or the SDKs instead ([http-api.md](http-api.md), [sdks.md](sdks.md)).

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

`--headless` and `--headed` together, or `--secrets-file` with `--secrets-fd`, are usage errors
(exit status 2). The secrets hand-over is described in [secrets.md](secrets.md).

A flag overrides the configuration file and environment for this process.

## Settings

| Key | Default | What it does |
|---|---|---|
| `mcp.tools` | `all` | `all` or a comma-separated list of tool names to expose |
| `mcp.tool_prefix` | empty | prepended to every tool name; at most 48 letters, digits, `_` or `-` |
| `mcp.structured` | `false` | add the JSON result envelope as `structuredContent` |
| `mcp.max_tokens` | `3000` | default cap on returned observation text (1 to 20000) |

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
  client gave a progress token. Secret values are masked in progress messages.
- **Cancellation.** `notifications/cancelled` stops the call it names.

The server implements `initialize`, `ping`, `tools/list`, `tools/call`, progress notifications and
cancellation. It offers no resources or prompts, and it does not ask the user questions through
the client (elicitation): when a tool needs a person (a secret, a sign-in, a CAPTCHA), the person
answers in the CLI or the dashboard (see [human-in-the-loop.md](human-in-the-loop.md)).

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
[concepts.md](concepts.md#sessions).
