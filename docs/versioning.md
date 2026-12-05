# Versioning and stability

This page says which parts of Reya Browser are a promise from v0.1.0 on, what may change and with what notice, and how the project keeps itself to that promise. It is for people who build agents, scripts and integrations on Reya Browser, and for contributors who change its public surface.

No release has been tagged yet. The first will be v0.1.0; everything below applies from that release.

## Version numbers

Releases follow [Semantic Versioning](https://semver.org): `MAJOR.MINOR.PATCH`.

- **Before 1.0 (0.x)**, a minor release (0.1 to 0.2) may break a stable surface. It does so only when the change is needed, says so in [CHANGELOG.md](../CHANGELOG.md) under a "Breaking" heading with what to do instead, and, where the old form can be kept working for a while, deprecates it first (see [Deprecation](#deprecation)). A patch release (0.1.0 to 0.1.1) never breaks a stable surface.
- **From 1.0**, stable surfaces break only in a major release.
- Additions (a new tool, argument, error code, route, key or flag) can come in any minor release. Clients must ignore what they do not know: unknown result fields, unknown event types, unknown error codes (treat them as a failure and show the hint).

`reya-browser version` prints the binary's version; `GET /v1/version` returns the service's version and its HTTP API version (`api`, also sent as the `X-RB-API` header of every response). The API version changes only when the HTTP API breaks.

## Stability levels

Every public surface has one of three levels.

- **Stable:** covered by the rules above. Breaking it needs a changelog entry and, before 1.0, at least a minor release; after 1.0, a major release.
- **Experimental:** usable, documented, and recorded in the surface snapshot, but it may change or go away in any minor release, with a changelog entry and no deprecation period. Do not build anything you cannot easily change on it.
- **Internal:** not a promise at all. It may change in any release, including a patch, without notice. Everything under `internal/` in the Go module is internal, as are the dashboard's pages and their JSON.

Wording is never covered: error `message` and `hint` text, help text, log lines and the human-readable output of commands may change in any release. Branch on codes and JSON fields, not on text.

## What each surface is

| Surface | Level | Notes |
|---|---|---|
| Tool names (MCP, HTTP `POST /v1/{tool}`, `reya-browser <tool>`) | stable | [tools.md](tools.md) |
| Tool argument names, types, allowed values, required arguments, bounds | stable | the input schemas in [api/surface.json](api/surface.json) |
| Tool hints (read-only, destructive, idempotent) | stable | the SDKs repeat rate-limited calls of read-only and idempotent tools |
| Result envelope fields (`ok`, `session`, `tab`, `url`, `title`, `changed`, `cursor`, `notices`, `snapshot`, `data`, `text`, `artifacts`, `image`, `error`) and their types | stable | [tools.md](tools.md#result-envelope) |
| The members of each tool's `data` and the content of `text` | experimental | not described by a schema yet |
| The text rendering agents read over MCP and the command line | experimental | its layout is tuned for models and changes |
| Error codes and the HTTP status each is sent with | stable | [errors.md](errors.md) |
| The "Retry" advice in [errors.md](errors.md) | experimental | derived from the HTTP status |
| HTTP routes, methods and the credential each takes | stable | except the rows below; [http-api.md](http-api.md) |
| `/v1/dashboard/login`, `/v1/dashboard/signout`, the dashboard under `/ui` | internal | used by `reya-browser dashboard` and the dashboard itself |
| Operator routes for recordings, DOM recordings and replays (`/v1/recordings`, `/v1/sessions/{id}/actions`, `/thumbs/…`, `/export`, `/recording`, `/dom`, `/replay`, `/v1/replays…`) | experimental | the recording formats are still settling |
| Request headers `Authorization`, `X-Reya-Client`; response header `X-RB-API` | stable | |
| Front-to-node headers `Reya-Front`, `Reya-Tenant` | experimental | [multi-node.md](multi-node.md) |
| Event envelope (`seq`, `session`, `tab`, `type`, `ts`, `data`) and server-sent events framing (`id`, `event: gap`, `event: end`) | stable | [observability.md](observability.md#events) |
| Event types that webhooks can send, and the default webhook set | stable | [observability.md](observability.md#webhooks) |
| Other event types, and every event's `data` members | experimental | |
| Webhook delivery: headers, signature scheme, retry rules | stable | |
| CLI commands, subcommands, flags and documented exit codes | stable | except the rows below; [cli.md](cli.md) |
| `reya-browser node`, `trace dom`, `replay`, `profile cookies --format json` | experimental | |
| JSON printed by `--json` on commands that are not tool commands | experimental | tool commands print the stable result envelope |
| Configuration keys, their types and the environment variable of each | stable | except the rows below; [configuration.md](configuration.md) |
| `cluster.*`, `pool.*`, `record.visual`, `record.dom_rate_kb`, `record.dom_max_mb`, `record.replay_*`, `sessions.engine` | experimental | |
| Default values of configuration keys | stable, with care | a default may change in a minor release before 1.0, listed under "Breaking" |
| Environment variables that are not keys (`REYA_BROWSER_HOME`, `REYA_BROWSER_NO_UPDATE_CHECK`, `REYA_BROWSER_VAULT_KEY`, `REYA_BROWSER_VAULT_KEY_FILE`, `REYA_BROWSER_KEY`, `REYA_BROWSER_KEY_FILE`, `REYA_BROWSER_URL`, `REYA_BROWSER_CA_FILE`, `REYA_BROWSER_CHROME_PATH`, `REYA_BROWSER_REPO`, `REYA_BROWSER_INSTALL_DIR`) | stable | |
| `REYA_BROWSER_VERBOSE` | experimental | debug output only |
| `config.toml` | stable | its keys, as above |
| Token files (`api-token`, `operator-token`: one line, mode `0600`) and their location in the data directory | stable | |
| The JSON file of `reya-browser mcp --secrets-file` | stable | [secrets.md](secrets.md) |
| Replay script files (`"format": "reya-replay"`, `"version": 1`) | experimental | the version field will let later releases read version 1 files |
| Trace archives, recordings on disk (`meta.json`, `actions.jsonl`, `dom/`), cookie export JSON | experimental | |
| The vault file, `api-keys.json`, `nodes.json`, profile folders, `update-check.json`, `webhook-key` | internal | managed by the commands; do not edit them |
| Prometheus metric names and labels | experimental | [observability.md](observability.md#metrics) |
| The Python and TypeScript SDKs | see [SDK versions](#sdk-versions) | |

### Open questions for the maintainer

These were marked experimental because the right level is not clear yet. Each should be decided before v0.1.0 or soon after:

- **Tool `data` shapes.** They are the most useful part of many results, but no schema describes them. Either publish per-tool output schemas and make them stable, or keep them experimental through 0.x.
- **Metrics.** Dashboards and alerts break when names change; promoting the `reya_*` families to stable would help operators.
- **Replay script format version 1.** Scripts are files people keep; a stable format would let them rely on it.
- **Recording and replay operator routes**, and **trace archive layout**.
- **Multi-node (`node` commands, `cluster.*`, front-to-node headers).**
- **The warm pool (`pool.*`).**
- **`sessions.engine`.** Only `"chrome"` exists; the key is kept for engines that may come later.
- **Batch step numbers.** A `batch` result's `data.steps[].step` and the `BATCH_ABORTED` message count steps from 0, while progress messages count from 1 (see [tools.md](tools.md#tools)). The wire value should be fixed one way before it is promised.
- **Event types other than the webhook set**, which the snapshot finds in the code on a best-effort basis.

## Deprecation

When a stable surface is to be removed or changed:

1. The release that deprecates it keeps it working and says so in CHANGELOG.md under "Deprecated", with the replacement.
2. Where the service can tell that the deprecated form was used, it says so: a notice on the tool result, a warning when the configuration is loaded, or a line on standard error from the command.
3. It is removed no earlier than the next minor release before 1.0, and the next major release after 1.0. The removal is listed under "Breaking" (or "Removed").

A configuration key that is no longer used may be kept as an accepted key that does nothing, with a warning when it is set, so existing files still load. `policy.pause_on_captcha` is an example: it has no effect, and setting it prints a warning that names `walls.on_detect` instead.

## SDK versions

The Python and TypeScript SDKs in `sdk/` are generated from the same tool registry as the service, and are versioned with it: SDK version X.Y.Z is built from the service at X.Y.Z and covers exactly its tools. An SDK works with a service of the same minor version; with a newer service it keeps working for everything it knows (new tools and fields are ignored), and with an older service a call to a tool the service lacks fails with `UNKNOWN_TOOL`. Both SDKs check the HTTP API version the service reports (the `X-RB-API` header) and refuse a service with another one with `SERVICE_VERSION_MISMATCH`. The SDKs are not on PyPI or npm yet, and their package versions are still `0.0.0`: the release that publishes them sets them to the service's version. See [sdks.md](sdks.md).

## How the promise is enforced

The public surface is recorded in [api/surface.json](api/surface.json): the tools with their full input schemas, the result envelope, the error codes with their HTTP statuses, event types, HTTP routes with their methods and credentials, configuration keys with types, defaults and environment variables, other environment variables, and the CLI commands with their flags and exit codes. It is generated from the code by `go run ./docs/gen`, which also writes the generated tables in [tools.md](tools.md), [errors.md](errors.md) and [configuration.md](configuration.md).

CI runs two checks:

1. `go run ./docs/gen -check` fails when the snapshot or those tables differ from the code: run `go run ./docs/gen` and commit the result.
2. On a pull request, `go run ./docs/gen -compare <the base branch's surface.json>` classifies every difference as **breaking** (a tool, argument, field, error code, route, key, environment variable, command, flag or exit code removed or renamed; a type narrowed; a new required argument; a narrower range or fewer allowed values; a credential, HTTP status or default changed), **additive** (something new), or **other** (descriptions, and the experimental event list). It fails while a breaking change is not acknowledged.

To acknowledge an intended breaking change, add the change id the check prints (for example `tool:click:arg:button:removed`) to [api/breaking-changes.txt](api/breaking-changes.txt) in the same pull request, and describe the change in CHANGELOG.md. The file is emptied after each release.

Changes to experimental surfaces that the snapshot records (for example an experimental configuration key or CLI command) are classified like any other; acknowledge them the same way, and say in the changelog that the surface was experimental.

The check covers the shape of the surface, not behaviour: a tool that keeps its arguments but does something different is still a breaking change, and needs the same changelog entry.
