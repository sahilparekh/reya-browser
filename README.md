# Reya Browser

**A lightweight, stealthy, multi-session browser that AI agents can drive.**
One Go binary. Uses the Chrome you already have. Secrets never reach the model.

> ⚠️ **Pre-alpha.** Under active development; nothing below is usable yet.

## What it will do

- **Agent-first interface:** an MCP server with a small set of tools (`open`, `snapshot`, `click`, `fill`, `batch` …),
  compact accessibility snapshots with stable `@eN` refs, and one round trip per action → observation.
- **Multi-session:** isolated sessions and persistent named profiles that stay logged in across runs, with leases so
  agents never take over each other's browsers.
- **Single point of contact:** each session's network traffic, console, downloads and events, queryable live or exported as HAR.
- **Secrets stay out of context:** agents type `<secret>NAME</secret>`. The real value comes from an encrypted local
  vault, is typed only on allowed sites, and is masked in every output, including screenshots.
- **Popups, Google sign-in (FedCM), uploads, downloads and dialogs** handled through CDP, with no OS screen automation.
- **Stealthy by design:** real Chrome, clean CDP usage, consistent identity, human-like input, per-session proxies.
- **Human in the loop:** pause, live view, takeover and resume for CAPTCHAs, 2FA and logins.
- **macOS and Linux** (Apple Silicon, Intel, x86_64, ARM64).

## Install (planned)

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
claude mcp add reya-browser -- reya-browser mcp
```

## Build from source

```bash
go build ./cmd/reya-browser
go test ./...
```

## Responsible use

Reya Browser is for automating your own accounts and workflows, testing, research and accessibility. Read the
[acceptable use policy](ACCEPTABLE_USE.md) before you use it.

## License

[Apache-2.0](LICENSE)
