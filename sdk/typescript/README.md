# reya-browser (TypeScript)

TypeScript client for the [Reya Browser](https://github.com/sahilparekh/reya-browser) agent API:
ESM with type declarations, the global `fetch` of Node.js 18 or later, no runtime dependencies.

> **This package is only a client library.** It does not contain the `reya-browser` program, the
> browser engine or the MCP server. Install the program first
> ([instructions](https://github.com/sahilparekh/reya-browser#install)); MCP clients run
> `reya-browser mcp` from that program, not from this package.

Every tool the service serves (`open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`,
`screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`,
`session`, `profile`, `secret`, `human`, `record`) is a method with typed parameters. The methods
and result types are generated from the service's own tool catalog, so they match the service
built from the same commit.

## Install

```bash
npm install reya-browser
```

The package is not on npm yet. Until it is, build it from a checkout as described below.

Or from a checkout of this repository: `cd sdk/typescript && npm ci && npm pack`, then install the
`.tgz` it writes.

The service itself is the `reya-browser` binary; start it with `reya-browser start`.

## Example

```ts
import { ReyaBrowser, ReyaError, secretRef } from "reya-browser";

const rb = new ReyaBrowser({ name: "my-agent" });       // finds the service and its token
try {
  const s = await rb.createSession({ name: "demo", headless: true });
  const r = await s.open({ url: "https://example.com" });
  console.log(r.title, r.snapshot?.text);               // refs such as @e3 to act on
  try {
    await s.fill({ fields: { "@e3": "ops@acme.test", "@e4": secretRef("ACME_PASS") }, submit: "@e5" });
  } catch (e) {
    if (e instanceof ReyaError) console.log(e.code, e.detail, e.hint);
  }
  await s.close();
} finally {
  await rb.close();
}
```

## Connecting

`new ReyaBrowser({ baseUrl?, token?, tokenFile?, apiKey?, apiKeyFile?, caFile?, name?, timeoutMs?, fetch?, ... })`

- **Where:** `baseUrl`, else `REYA_BROWSER_URL`, else the address the running service recorded in
  its run directory (taken only when it is a loopback address), else `http://127.0.0.1:9333`.
  Plain `http://` is accepted only for this machine (`127.0.0.0/8`, `::1`, `localhost`): to
  anywhere else the credential would travel unencrypted, so use `https://` (see
  [Remote use](#remote-use-with-an-api-key)).
- **Token:** `token`, else `tokenFile`, else `REYA_BROWSER_API_TOKEN`, else the service's token file
  (`api-token` in its data directory: `~/Library/Application Support/reya-browser` on macOS,
  `${XDG_DATA_HOME:-~/.local/share}/reya-browser` on Linux, `$REYA_BROWSER_HOME` when set). The file
  is opened without following a symbolic link, checked through the open descriptor, read up to
  4 KiB, and refused when it is a link, not a regular file, open to other users or owned by
  someone else, as the service does. A token from any source must be one word of printable
  ASCII; anything else is refused (at the first call) without being shown. A
  `server.api_token_file` set in the service's configuration is not read: pass it as `tokenFile`.
- The client introduces itself on the first call and keeps that identity: sessions it creates are
  leased to it. `close()` ends it, and the service closes the sessions it still holds. A client
  idle for the service's limit (15 minutes by default) expires; `ping()` keeps it alive.

## Remote use with an API key

From another machine, use an API key the operator made for you (`reya-browser key create NAME
--out FILE`, optionally narrowed with `--tools`, `--profiles`, `--secrets` and limits) and the
service's `https://` address:

```ts
import { ReyaBrowser } from "reya-browser";

const rb = new ReyaBrowser({ baseUrl: "https://browser.internal:9333", apiKeyFile: "/home/me/.config/rb.key", caFile: "/etc/ssl/rb-ca.pem" });
console.log((await rb.whoami()).key); // id, name, expiry and restrictions; never the key itself
```

- **Credential order** (first found wins): the `apiKey`, `apiKeyFile`, `token` or `tokenFile`
  option (pass at most one; two is an `INVALID_PARAMS` error), then `REYA_BROWSER_KEY_FILE`, then
  `REYA_BROWSER_KEY`, then `REYA_BROWSER_API_TOKEN`, then the service's token file. An option
  always beats the environment. A key file is held to the token file's rules (owner-only, no
  symbolic link). A key must look like `rbk_<16 hex>_<43 characters>`; anything else, including a
  line break, is refused without being shown. The key is sent only in the `Authorization` header
  to the base URL: never on a redirect (redirects are not followed), never in `inspect`, an error
  or a log line. `rb.credential` says which kind is in use (`"key"` or `"token"`).
- **TLS:** `https://` is verified against Node's trusted certificates plus `caFile` (or
  `REYA_BROWSER_CA_FILE`), a PEM file, for a service whose certificate comes from a private CA.
  Verification, host name included, cannot be turned off; a failure rejects with
  `ReyaConnectionError`, code `TLS_UNTRUSTED`. With a CA file the client sends its requests
  through `node:https` (Node's `fetch` cannot take one), so `caFile` and a custom `fetch` cannot be
  combined. The service records only its host and port, so pass its `https://` URL: a plain
  `http://` request to its TLS port is answered with a hint to use `https://`.
- **Plain http:** to a host other than this machine the client refuses to send any credential
  (`ReyaAuthError`, `TLS_REQUIRED`), as the service refuses it. `dangerouslyAllowInsecureHttp: true`
  turns that off, for a network you fully trust; the credential then crosses it unencrypted.
- **Refusals:** `ReyaAuthError` for `UNAUTHORIZED`, `AUTH_LOCKED`, `TLS_REQUIRED`,
  `REMOTE_KEY_REQUIRED` and `OPERATOR_LOCAL_ONLY`; `ReyaRateLimitError` for `RATE_LIMITED`,
  `API_BUSY` and `SESSION_LIMIT`; `ReyaForbiddenError` for `PROFILE_NOT_ALLOWED` and
  `SECRET_NOT_ALLOWED`. `retryAfter` carries the service's Retry-After in seconds. A tool the key
  is not allowed is refused by the service, and its error is thrown as given.
- **Retries:** a read-only or idempotent call (`snapshot`, `read`, `screenshot`, ...; listed in
  `RETRYABLE_TOOLS`) or a GET (`whoami`, `version`, `listTools`) refused with `RATE_LIMITED` is
  repeated after its Retry-After, `rateLimitRetries: 2` times at most, when the wait is at most
  `maxRetryWaitMs: 10000` and fits in the call's timeout; the signal still aborts the wait.
  `rateLimitRetries: 0` turns it off. Nothing else is repeated: never `AUTH_LOCKED` or
  `UNAUTHORIZED`.
- **Revoked or rotated keys:** calls reject with `ReyaAuthError` (`UNAUTHORIZED`). An event stream
  the service ends because its key is no longer valid throws it too, with `endReason` set;
  nothing reconnects.

## Calls, results and errors

Each tool method resolves to a `Result` (`ok`, `session`, `tab`, `url`, `title`, `changed`,
`cursor`, `notices`, `snapshot`, `data` (tool-specific, `unknown`), `text`, `artifacts`, `image`
with base64 `data`) or rejects with a `ReyaError`: `code` (compare with `ErrorCode.STALE_REF` and
friends), `detail`, `hint`, `status` and, when the service answered, `result`.
`ReyaTimeoutError`, `ReyaCancelledError` and `ReyaConnectionError` are subclasses.
`call(tool, args)` is the untyped escape hatch; it takes only the tools listed in `TOOL_NAMES`.
Sessions are named by id (`s_xxxxxx`) or by 1-64 letters, digits, `_` or `-`; anything else is
refused before a request is made. Redirects are never followed.

- **Timeouts and cancellation:** every method takes `{ timeoutMs, signal }` as its last argument;
  they cover the introduction the first call makes. When the timeout runs out or the signal
  aborts, the request is abandoned and the service cancels the call.
- **Events:** `for await (const item of await session.streamEvents({ types: "download.*" }))`
  yields `{ kind: "event", event }` live (and `{ kind: "gap", gap }` when events were lost) until
  the service ends the stream; `endReason` says why.

## Secrets

The client never accepts, sends or logs a secret value. Arguments that take a secret take its
name as a placeholder: `secretRef("ACME_PASS")` is `<secret>ACME_PASS</secret>`, and the service
types the value from its vault on the sites the secret allows. The token is held in a private
field and kept out of `util.inspect`, `JSON.stringify` and error messages.

## Not covered

Only what the agent token may do. Operator functions (providing secrets, taking over a session,
dashboard links, webhooks, the recordings and replay-library routes, forced closes, stopping the
service) take the operator token and are not part of this client; use the `reya-browser` CLI.
The agent's own `record` tool (its action log, trace export, saving and running replay scripts)
is included, as the service serves it.
Unix sockets are not supported (the global `fetch` cannot reach them); the client uses the TCP
address.

## Development

```bash
cd sdk/typescript
npm ci
npm run typecheck
npm test                 # unit + integration
npm pack --dry-run       # what a publish would contain
```

The integration test builds the service from this repository (or uses `REYA_BROWSER_BIN`), runs
it on a temporary data directory and drives a headless browser; it is skipped without Go or a
browser, or with `REYA_SDK_SKIP_INTEGRATION=1`.

`src/generated.ts` is generated: run `go generate ./sdk/...` from the repository root after
changing a tool, and never edit it by hand.

## License

Apache-2.0, as the repository.
