# Reya Browser

**A lightweight, stealthy, multi-session browser that AI agents can drive.**
One Go binary. Uses the Chrome you already have. Secrets are typed for the model, not shown to it.

Agents use it over MCP, over a local HTTP API, or from the command line, on macOS, Linux and Windows (Apple Silicon,
Intel, x86_64, ARM64). Windows support is new; see [Windows](#windows) for what differs there.

> **Pre-alpha.** Under active development. No release has been tagged yet: the first will be v0.1.0. Until then,
> build from source.

## Install

From source (Go 1.26 or later):

```bash
git clone https://github.com/sahilparekh/reya-browser.git
cd reya-browser
go build -o reya-browser ./cmd/reya-browser
./reya-browser doctor            # checks the browser, caches, configuration and vault
```

Once a release exists, the install script downloads it, checks its SHA-256 against the release's `checksums.txt`
and installs the binary:

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
```

Reya Browser drives the Google Chrome or Chromium already installed. On a host without one, run
`reya-browser browser install` to cache Chrome for Testing. Details: [docs/getting-started.md](docs/getting-started.md).

### Windows

From source, in PowerShell: `go build -o reya-browser.exe ./cmd/reya-browser`. Once a release exists, `install.ps1`
downloads the `.zip` for your architecture, checks its SHA-256 against `checksums.txt`, installs `reya-browser.exe` to
`%LOCALAPPDATA%\Programs\reya-browser` and adds that folder to your user `PATH` (no administrator rights):

```powershell
irm https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.ps1 | iex
```

What differs on Windows:

- **Folders:** configuration in `%APPDATA%\reya-browser`, everything else (profiles, vault, cache, logs, the control
  socket) in `%LOCALAPPDATA%\reya-browser`. `REYA_BROWSER_HOME` still overrides both.
- **Browsers:** Google Chrome, Chrome Beta and Chromium are found in Program Files and `%LOCALAPPDATA%` (Microsoft
  Edge is used only when `REYA_BROWSER_CHROME_PATH` names `msedge.exe`); the version is read from the executable's
  version information, never by running it. `reya-browser browser install` caches Chrome for Testing (`win64`, and
  `win-arm64` where it is published).
- **Privacy of files:** token, key, vault and log files and the data folders get an access list that admits only you,
  SYSTEM and Administrators; a file anyone else can reach, or that belongs to another user, is refused (or made
  private, where Unix would tighten its mode). The vault key lives in Windows Credential Manager.
- **Processes:** each browser runs in a job object, so it ends with the service even if the service is killed. The
  service stops through its API (`reya-browser stop`), Ctrl-C or Ctrl-Break; `stop --force` terminates it.
- **Background service:** `reya-browser service install` registers a Scheduled Task that starts at your logon (not a
  Windows service, which could not show a headed browser).
- **Self-update** moves the running `reya-browser.exe` aside to `reya-browser.exe.old` and puts the new one in place;
  installs from Scoop, WinGet or Chocolatey are left to their package manager.

Known limits: there is no virtual display (headed sessions use your desktop; `display.mode = "virtual"` is ignored),
`--secrets-fd` is Unix-only (use `--secrets-file`), importing cookies from your everyday Chrome is not supported, and
Windows support is new and has seen little use: please report what breaks.

## Quick start

Add it to the MCP clients on this machine (Claude Code, Claude Desktop, Codex, Gemini CLI, Cursor, VS Code,
Windsurf, Zed, Kiro): `setup` finds them, shows what it will change, and asks once.

```bash
reya-browser setup
```

Or add it to one client yourself. In Claude Code:

```bash
claude mcp add reya-browser -- reya-browser mcp
```

Then ask the agent to open a page: it gets tools such as `open`, `snapshot`, `click`, `fill` and `batch`, and reads
pages as compact accessibility snapshots with `@eN` refs. There is no URL or port to enter: the client starts
`reya-browser mcp` itself. Codex (`codex mcp add reya-browser -- reya-browser mcp`), Gemini CLI
(`gemini mcp add reya-browser reya-browser mcp`), Claude Desktop, Cursor, VS Code and other clients are set up the
same way: see [docs/getting-started.md](docs/getting-started.md#connect-an-mcp-client).

From the command line, each tool is a command:

```bash
reya-browser open https://example.com
reya-browser batch --args '{"steps":[{"tool":"open","args":{"url":"https://example.com"}},{"tool":"snapshot"}]}'
```

For several agents sharing one browser service, start the background service and use its HTTP API or an
[SDK](docs/sdks.md):

```bash
reya-browser start
reya-browser status
```

The token to send and the routes to call are in [docs/getting-started.md](docs/getting-started.md#over-http) and
[docs/http-api.md](docs/http-api.md).

## Features

- **Agent-first tools:** a small set of MCP tools with compact snapshots, stable `@eN` refs and one round trip per
  action and observation. [Tools](docs/tools.md), [concepts](docs/concepts.md), [MCP](docs/mcp.md).
- **Multi-session:** isolated sessions and persistent named profiles that stay signed in across runs, with leases so
  agents never take over each other's browsers. [Concepts](docs/concepts.md#sessions).
- **One point of contact per session:** network traffic, console, downloads and events, queryable live or exported
  as HAR. [Observability](docs/observability.md).
- **Secrets stay out of the model's context:** agents type `<secret>NAME</secret>`; the value comes from an
  encrypted local vault, is typed only on allowed sites, and is masked in output, including screenshots; a value that turns up
  outside the sites it is allowed on is withheld, counted, and locks the secret when it happens again. Use long random
  values: one short enough to list can be found by guessing, and text a page draws into a canvas, an image or a
  video is not masked.
  [Secrets](docs/secrets.md).
- **Popups, Google sign-in (FedCM), uploads, downloads and dialogs** handled through the DevTools protocol, with no
  OS screen automation. [Tools](docs/tools.md).
- **Stealth measures:** real Chrome, clean protocol use, a consistent identity, human-like input, and per-session
  proxies whose exit country sets the session's time zone and language. [Stealth](docs/stealth.md).
- **Polite by default:** requests are paced per site and back off when a site answers 429 or 503. CAPTCHAs, bot
  checks and login walls are recognised and handed to a person, never bypassed. [Stealth](docs/stealth.md),
  [human in the loop](docs/human-in-the-loop.md).
- **Human in the loop:** pause, live view, takeover and resume for CAPTCHAs, two-factor steps and sign-ins, from a
  local dashboard or the command line. [Human in the loop](docs/human-in-the-loop.md).
- **Recording and replay:** a masked action log, trace archives, optional screenshots or DOM recording, and replay
  scripts that run a recorded task again without a model. [Recording](docs/recording.md).
- **Operations:** a background service under launchd or systemd, self-update with checksum verification, metrics,
  signed webhooks, a warm pool of started browsers, and a container image. [Service](docs/service.md),
  [observability](docs/observability.md), [warm pool](docs/warm-pool.md), [Docker](docs/docker.md).
- **Remote agents and several machines:** TLS, scoped API keys, and a front that places sessions on other machines.
  [Remote access](docs/remote-access.md), [several machines](docs/multi-node.md).
- **SDKs:** Python and TypeScript clients generated from the tool registry. [SDKs](docs/sdks.md).

## Documentation

Everything is in [docs/](docs/README.md): guides, the [command line](docs/cli.md), every
[configuration key](docs/configuration.md), [tool](docs/tools.md) and [error code](docs/errors.md),
[troubleshooting](docs/troubleshooting.md), and the [stability promise](docs/versioning.md). Changes are listed in
[CHANGELOG.md](CHANGELOG.md).

## Docker

The image (`Dockerfile`), `compose.yaml` and the opt-in `compose.expose.yaml` are described in
[docs/docker.md](docs/docker.md): how to start it, reach the API from the host, handle the tokens and the vault key,
and why it uses its own seccomp profile for Chrome's sandbox.

## Security

The service listens on loopback and a Unix socket only unless you configure otherwise, every request needs a token,
and agents never hold the operator token that hands secrets over, takes sessions over or stops the service. No tool
returns a secret's value, and the limits of that are written down ([Secrets](docs/secrets.md#what-never-reaches-the-model)). CAPTCHAs and bot checks are handed to a person: the project has no solver and does not
circumvent them. The full model and a hardening checklist: [docs/security.md](docs/security.md). To report a
vulnerability, see [SECURITY.md](SECURITY.md).

## Responsible use

Reya Browser is for automating your own accounts and workflows, testing, research and accessibility. Read the
[acceptable use policy](ACCEPTABLE_USE.md) before you use it. Contributions: [CONTRIBUTING.md](CONTRIBUTING.md).

## Licence

[Apache-2.0](LICENSE)

IP Geolocation by DB-IP (https://db-ip.com): the country database used to match a proxied session's time zone and
language to its exit country is DB-IP's IP to Country Lite (CC BY 4.0); `reya-browser licenses` prints the notices.
A proxied session learns its exit address from the proxy check (`proxy.check_url`, by default https://api.ipify.org).
When that gives none, it asks your own `proxy.check_url` if you set one; otherwise, only with `geo.mode = "auto"` and
`proxy.check` not off, it asks the public echo services https://api.ipify.org and https://checkip.amazonaws.com
through the proxy. With `geo.mode = "offline"`, or `proxy.check = "off"` and no `proxy.check_url`, nothing is asked.
