# Contributing

Thanks for helping build Reya Browser.

## Development

Requirements: Go 1.26+, Google Chrome or Chromium (for integration tests), macOS or Linux.

```bash
go build ./cmd/reya-browser
go vet ./...
go test ./...
```

## Ground rules

- **Lightweight:** no CGO (`CGO_ENABLED=0`); think twice before adding a dependency. The binary budget is ≤ 25 MB.
- **Stealth-safe CDP:** never call `Runtime.enable`, `Console.enable` or `Debugger.enable` in default modes. Run our JS
  in isolated worlds.
- **Secrets:** a secret value must never appear in a tool result, log, snapshot, screenshot, HAR or error. Add a test
  when you touch an output path.
- **Agent surface:** keep the MCP tool count small. Every error carries a stable `code` and an actionable `hint`.
- **Tests:** unit tests need no browser. Integration tests use the local multi-host fixture site, never live websites
  (live-site tests are tagged `external`).
- **Before a release:** run `go test ./...` on a Mac. GitHub tests each pull request on Linux and Windows only.
- Commits: small and focused, with a clear message.

By contributing you agree your contributions are licensed under the [Apache-2.0 License](LICENSE).
