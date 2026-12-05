# Reya Browser documentation

This is the documentation of Reya Browser: a single binary that AI agents use to drive Chrome over MCP, HTTP or the command line, on macOS and Linux (Windows support is new: see [Windows](windows.md)). Start with the first two pages, then read the guides for what you need; the reference pages list every tool, command, setting and error code.

## Reading order

1. [Getting started](getting-started.md): install, connect an MCP client (Claude Code, Claude Desktop, Cursor, Codex, VS Code), and a first session from MCP, the command line and HTTP.
2. [Concepts](concepts.md): the service, sessions, tabs, profiles, snapshots and refs, results, the operator and the agent, events.

## Guides

- [MCP server](mcp.md): `reya-browser mcp`, its flags and settings, what clients receive.
- [HTTP API](http-api.md): every route, authentication, clients, errors, event streams, with curl examples.
- [Secrets](secrets.md): the vault, placeholders, site rules, host secrets, secret requests, masking, and what never reaches the model.
- [Human in the loop](human-in-the-loop.md): pauses, takeover, the live view and dashboard, signing in, and CAPTCHAs and bot checks (handed to a person, never solved).
- [Stealth](stealth.md): what it does and does not do, `reya-browser doctor --stealth`, headed or headless, acceptable use.
- [Recording and replay](recording.md): the action log, traces, screenshots and DOM recording, replay scripts, privacy.
- [The background service](service.md): start and stop, running under launchd or systemd, directories, self-update and the update check.
- [Remote access and API keys](remote-access.md): TLS, keys, limits, reverse proxies, threat model.
- [Several machines](multi-node.md): a front that places sessions on nodes.
- [Warm pool](warm-pool.md): browsers started ahead of time.
- [Windows](windows.md): installing with `install.ps1`, where files live, what differs, what fails closed, known limits.
- [Docker](docker.md): the image, compose files, reaching the API, tokens, the vault key, Chrome's sandbox.
- [Observability](observability.md): metrics, webhooks and events.
- [SDKs](sdks.md): the Python and TypeScript clients.
- [Troubleshooting](troubleshooting.md): `reya-browser doctor` and fixes for common errors.
- [Security](security.md): the security model, trust boundaries and a hardening checklist.

## Reference

- [Tools](tools.md): every tool, its arguments, examples and the result envelope (generated).
- [Command line](cli.md): every command, subcommand and flag.
- [Configuration](configuration.md): every key with its type, default and environment variable (generated).
- [Error codes](errors.md): every code, its HTTP status and retry advice (generated).
- [Versioning and stability](versioning.md): what is covered by semantic versioning, stability levels, deprecation.
- [api/surface.json](api/surface.json): the machine-readable public surface, generated from the code.

The generated pages and `api/surface.json` are written by `go run ./docs/gen` and checked in CI; a test in `docs/gen` checks that links, anchors, commands, configuration keys and error codes named in these pages exist.

## Spelling and terms

The documentation uses British spelling. Terms: **service** (the background `reya-browser daemon` with its HTTP API), **session** (one browser with its own profile), **tab**, **profile** (throwaway or persistent), **vault** (the encrypted secret store), **operator** (the person at the machine, with the operator token), **agent** (a model or program with the agent token or an API key), **node** and **front** (services in a [multi-node](multi-node.md) setup).
