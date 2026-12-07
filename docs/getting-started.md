# Getting started

This page takes you from nothing to a first browser session: install the binary, connect an MCP
client (Claude Code, Claude Desktop, Cursor, Codex or VS Code), then drive the same browser from
the command line and over HTTP.

Reya Browser runs on macOS and Linux (Apple Silicon, Intel, x86_64, ARM64). Windows support is new and
not covered here: the README's [Windows](../README.md#windows) section lists what differs there.

## Install

### With the install script

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
```

The script downloads the release archive for your OS and architecture from GitHub Releases,
checks its SHA-256 against the release's `checksums.txt`, and installs the binary into
`~/.local/bin` (or `/usr/local/bin` when that is not writable, asking for sudo). Nothing else on
the system is changed. Options:

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh -s -- --version v0.1.0 --dir ~/bin
```

`REYA_BROWSER_VERSION`, `REYA_BROWSER_INSTALL_DIR` and `REYA_BROWSER_REPO` do the same as
`--version`, `--dir` and a different `owner/name` repository.

> **No release is tagged yet.** The first will be v0.1.0. Until then the script stops with "no
> published release found", and the script has not been run against a real release. Build from
> source instead.

### From source

You need Go 1.26 or later.

```bash
git clone https://github.com/sahilparekh/reya-browser.git
cd reya-browser
go build -o reya-browser ./cmd/reya-browser
./reya-browser version
```

Put the binary somewhere on your PATH, or use its absolute path in the client configurations
below.

### A browser

Reya Browser drives the Google Chrome or Chromium already installed on the machine (version 128
or later). On a host without one, cache Chrome for Testing:

```bash
reya-browser browser install
```

Then check the setup:

```bash
reya-browser doctor
```

Every check should say `OK` or `SKIP`. See [troubleshooting.md](troubleshooting.md) when one fails.

## Connect an MCP client

`reya-browser mcp` serves the browser tools over MCP on stdin and stdout. **There is no URL and
no port to enter anywhere.** You do not start the server yourself: you tell the client the
command, and the client starts it as a child process whenever it needs it. Each such process runs
its own browser sessions and ends them when the client disconnects (see [mcp.md](mcp.md)).

Every client needs the same two things, whatever its settings look like:

| | |
|---|---|
| Command | `reya-browser` |
| Arguments | `mcp` |

If you run `reya-browser mcp` by hand in a terminal, it prints a short note saying this and then
waits for a client; press Ctrl+C to leave.

To let a person watch the agent's browser and take over when it asks for help (the dashboard's
live view, also for headless sessions, and `reya-browser session takeover`), run the tools on the
background service instead: start it with `reya-browser start`, and use the arguments
`mcp --service` (`reya-browser setup --service` registers them). The client still starts the
command; each call then goes to the service. See [mcp.md](mcp.md#using-the-background-service).

### The easy way: reya-browser setup

```bash
reya-browser setup
```

`setup` finds the MCP clients on this machine, shows what it will change, asks once, and then
adds the server to each. It registers the full path of the binary it runs as, so desktop apps
that do not see your shell's `PATH` still find it, and it writes Windows paths with the right
escaping. For each client it prints what it found, what it did and the file it changed:

```text
MCP server reya-browser: /Users/you/.local/bin/reya-browser mcp
  Claude Code              will add             claude mcp, user scope (~/.claude.json)
  Codex                    will add             ~/.codex/config.toml
  Cursor                   already set up       ~/.cursor/mcp.json
  Not found: Claude Desktop, Gemini CLI, VS Code, VS Code profile, VS Code Insiders profile, Windsurf, Zed, Kiro.
Make these changes? [y/N]
```

It changes only the `reya-browser` entry of each file: other servers, settings and comments stay
as they were, and the file is copied to `FILE.bak-TIME` beside it first. Running it again
changes nothing. Claude Code is set up with its own `claude mcp add --scope user` command.

| Client | File it changes (macOS and Linux; Windows) |
|---|---|
| Claude Code | `claude mcp add --scope user` |
| Claude Desktop | `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS), `~/.config/Claude/claude_desktop_config.json` (Linux); `%APPDATA%\Claude\claude_desktop_config.json` |
| Codex | `~/.codex/config.toml` (or under `CODEX_HOME`); `%USERPROFILE%\.codex\config.toml` |
| Gemini CLI | `~/.gemini/settings.json`; `%USERPROFILE%\.gemini\settings.json` |
| Cursor | `~/.cursor/mcp.json`; `%USERPROFILE%\.cursor\mcp.json` |
| VS Code | `~/.copilot/mcp-config.json` (or under `COPILOT_HOME`), where VS Code now keeps user MCP servers for Copilot; `%USERPROFILE%\.copilot\mcp-config.json` |
| VS Code profile | the profile `mcp.json` in VS Code's user folder (`servers` with `"type": "stdio"`), which VS Code's older editor-managed ("Local") MCP handling reads until February 2027: `~/Library/Application Support/Code/User/mcp.json` (macOS), `~/.config/Code/User/mcp.json` (Linux); `%APPDATA%\Code\User\mcp.json`. Set up whenever that folder exists, alongside the Copilot file above; VS Code Insiders' `Code - Insiders` folder is the `vscode-insiders-profile` client |
| Windsurf | `~/.config/devin/mcp_config.json` (Windsurf is now Devin Desktop); `%APPDATA%\devin\mcp_config.json` |
| Zed | `~/.config/zed/settings.json` (macOS and Linux only) |
| Kiro | `~/.kiro/settings/mcp.json`; `%USERPROFILE%\.kiro\settings\mcp.json` |

Other forms of the command:

```bash
reya-browser setup --list                      # the clients: found or not, set up or not, their files
reya-browser setup --dry-run                   # show what would change; change nothing
reya-browser setup --yes                       # do not ask (needed without a terminal)
reya-browser setup --client codex,cursor       # only these clients, found or not
reya-browser setup -- --headless               # flags for the server, after mcp in the entry
reya-browser setup --remove                    # take the entry out again
```

A file it cannot read faithfully (not valid JSON or TOML, or a JSON file with comments that its
client does not allow) is left alone, and `setup` prints the entry to paste by hand. A read-only
file is left alone too. Restart the clients afterwards, then ask the assistant: "Open
https://example.com and list its links".

The sections below show how to do the same by hand, client by client.

Clients that only take a URL (remote MCP servers) cannot use it: the server speaks the stdio
transport only. Programs that want an address to call use the background service's HTTP API
instead, which is not MCP (see [http-api.md](http-api.md)).

### If the client cannot find the command

First check that the program is installed: `reya-browser version` in a terminal must print a
version. The `reya-browser` packages on PyPI and npm are client libraries and do not install it;
use the installer or a release archive (see the top of this page).

Desktop applications often do not see your shell's `PATH`. Give the full path of the program in
place of `reya-browser`:

- macOS and Linux: the path that `command -v reya-browser` prints.
- Windows: the path that `where.exe reya-browser` prints. The installer puts it at
  `%LOCALAPPDATA%\Programs\reya-browser\reya-browser.exe`, which is
  `C:\Users\YOU\AppData\Local\Programs\reya-browser\reya-browser.exe`.

In a JSON file each backslash of a Windows path is written twice
(`"C:\\Users\\YOU\\AppData\\Local\\Programs\\reya-browser\\reya-browser.exe"`). In a TOML file put the path in
single quotes and write it as it is.

After changing a client's settings, restart the client (or reload its MCP servers), then check
its list of MCP servers or tools for `reya-browser`.

### Claude Code

```bash
claude mcp add reya-browser -- reya-browser mcp
```

That adds it to the current project. Add `--scope user` to have it in every project:

```bash
claude mcp add --scope user reya-browser -- reya-browser mcp
```

The Claude Code desktop app and editor extensions use the servers added this way. `claude mcp list`
shows whether the server connects.

### Claude Desktop

Add the server to `claude_desktop_config.json` (Settings, Developer, Edit Config opens it), then
quit and start the app again. The file is at
`%APPDATA%\Claude\claude_desktop_config.json` on Windows and
`~/Library/Application Support/Claude/claude_desktop_config.json` on macOS.

```json
{
  "mcpServers": {
    "reya-browser": {
      "command": "reya-browser",
      "args": ["mcp"]
    }
  }
}
```

### Codex

```bash
codex mcp add reya-browser -- reya-browser mcp
```

The command writes this entry to `~/.codex/config.toml` (on Windows
`C:\Users\YOU\.codex\config.toml`), which you can also edit by hand. The Codex command line, its
editor extension and its desktop app read the same file, so the server set up once is there in
all of them after a restart:

```toml
[mcp_servers.reya-browser]
command = "reya-browser"
args = ["mcp"]
```

With a full Windows path:

```toml
[mcp_servers.reya-browser]
command = 'C:\Users\YOU\AppData\Local\Programs\reya-browser\reya-browser.exe'
args = ["mcp"]
```

### Gemini CLI

```bash
gemini mcp add reya-browser reya-browser mcp
```

The first `reya-browser` is the name of the server, the second is the command. Add `--scope user`
to have it in every project. The command writes this to `settings.json` (`~/.gemini/settings.json`
for your user, `.gemini/settings.json` for a project):

```json
{
  "mcpServers": {
    "reya-browser": {
      "command": "reya-browser",
      "args": ["mcp"]
    }
  }
}
```

### Cursor

Cursor reads the same `mcpServers` format from its MCP configuration file (an mcp.json file, per
project or global; see Cursor's documentation):

```json
{
  "mcpServers": {
    "reya-browser": {
      "command": "reya-browser",
      "args": ["mcp"]
    }
  }
}
```

### VS Code

VS Code reads MCP servers from an mcp.json file (per workspace in `.vscode/mcp.json`, or in your
user settings; see the VS Code documentation):

```json
{
  "servers": {
    "reya-browser": {
      "type": "stdio",
      "command": "reya-browser",
      "args": ["mcp"]
    }
  }
}
```

### Other clients

Any client that can start a local (stdio) MCP server works. Look for "MCP servers" in its
settings and add a server with the command `reya-browser` and the single argument `mcp`. Most
clients that use a JSON file take the `mcpServers` block shown for Claude Desktop above.

Flags go after `mcp` as further arguments, for example `"args": ["mcp", "--headless"]`; see
[mcp.md](mcp.md#flags).

### First session

Ask the agent to open a page, for example "Open https://example.com and tell me what links it
has". The agent calls `open`, which starts a session and returns a text snapshot of the page:

```text
# Example Domain · https://example.com/ · t2 · snap 1 · interactive
# viewport 1360×773 · scroll 0/803 (top) · 1 refs
link "Learn more" @e1
```

`@e1` is a ref the agent passes to `click`, `fill` and the other tools. [concepts.md](concepts.md)
explains sessions, refs and results; [tools.md](tools.md) lists every tool.

## From the command line

Every tool is also a command. Without the background service, each command starts its own
browser session and ends it when the command exits:

```bash
reya-browser open https://example.com --headless
```

```text
ok · s_34mbxw/t2 · https://example.com/ · "Example Domain" · changed · cursor 68
! session.created: session "s_34mbxw" created (throwaway profile) and leased to you
snapshot full (1 refs):
# Example Domain · https://example.com/ · t2 · snap 1 · interactive
# viewport 1360×773 · scroll 0/803 (top) · 1 refs
link "Learn more" @e1
```

Because the session ends with the command, put several steps on one page into one `batch` call.
A batch observes once, at the end, so a later step targets an element by a selector, or by a ref
from a `snapshot` step earlier in the same batch:

```bash
reya-browser batch --headless --steps '[{"tool":"open","args":{"url":"https://example.com"}},{"tool":"snapshot"},{"tool":"click","args":{"target":"text=Learn more"}}]'
```

`--json` prints the result envelope instead of text. `reya-browser open --help` shows any tool's
flags; [cli.md](cli.md#tool-commands) has the rules.

## Over HTTP

The background service keeps sessions running between calls and serves several agents at once
over an HTTP API.

1. Start it:

   ```bash
   reya-browser start
   ```

   `start` prints where it listens (by default `http://127.0.0.1:9333` and a Unix socket) and
   where the token files are. Token values are never printed.

2. Read the agent token. It is `api-token` in the data directory, which `reya-browser paths`
   shows (`~/Library/Application Support/reya-browser` on macOS, `~/.local/share/reya-browser`
   on Linux):

   ```bash
   TOKEN=$(cat "$HOME/Library/Application Support/reya-browser/api-token")   # macOS
   TOKEN=$(cat "$HOME/.local/share/reya-browser/api-token")                  # Linux
   ```

3. Introduce your program as a client. Every request needs the bearer token, and every request
   with a body needs `Content-Type: application/json`:

   ```bash
   curl -s -X POST http://127.0.0.1:9333/v1/clients \
     -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
     -d '{"name":"my-agent"}'
   ```

   ```json
   {"ok":true,"changed":false,"data":{"client":"c_59d4f981508b09e835ef437352c4c91e","header":"X-Reya-Client","idle_timeout_s":900,"owner":"api:my-agent:30287:1"}}
   ```

4. Call a tool with `POST /v1/{tool}`, its arguments as the body and the client id in the
   `X-Reya-Client` header:

   ```bash
   CLIENT=c_59d4f981508b09e835ef437352c4c91e
   curl -s -X POST http://127.0.0.1:9333/v1/open \
     -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
     -H "X-Reya-Client: $CLIENT" \
     -d '{"url":"https://example.com","headless":true}'
   ```

   The answer is the JSON result envelope (see [concepts.md](concepts.md#results)), with the
   snapshot text in `snapshot.text`.

5. When you are done, end the client. The service closes the sessions it still holds:

   ```bash
   curl -s -X DELETE http://127.0.0.1:9333/v1/clients/$CLIENT -H "Authorization: Bearer $TOKEN"
   reya-browser stop
   ```

A client that makes no call for 15 minutes expires; `POST /v1/clients/{id}/ping` keeps it alive.
[http-api.md](http-api.md) covers every route, and [sdks.md](sdks.md) the Python and TypeScript
clients, which do the token and client handling for you.

To run the service at login, see [service.md](service.md). To reach it from other machines, see
[remote-access.md](remote-access.md).
