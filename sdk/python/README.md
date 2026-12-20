# reya-browser (Python)

Python client for the [Reya Browser](https://github.com/sahilparekh/reya-browser) agent API: a
synchronous `Client` and an asyncio `AsyncClient`, standard library only, typed (`py.typed`),
Python 3.10 or later.

> **This package is only a client library.** It does not contain the `reya-browser` program, the
> browser engine or the MCP server. Install the program first
> ([instructions](https://github.com/sahilparekh/reya-browser#install)); MCP clients run
> `reya-browser mcp` from that program, not from this package.

Every tool the service serves (`open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`,
`screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`,
`session`, `profile`, `secret`, `human`, `record`) is a method with typed keyword arguments. The
methods and result types are generated from the service's own tool catalog, so they match the
service built from the same commit.

## Install

```bash
pip install reya-browser
```

Or from a checkout of this repository: `pip install ./sdk/python`.

The service itself is the `reya-browser` binary; start it with `reya-browser start`.

## Example

```python
from reya_browser import Client, ReyaError, secret_ref

with Client(name="my-agent") as rb:                      # finds the service and its token
    with rb.create_session(name="demo", headless=True) as s:
        r = s.open(url="https://example.com")
        print(r.title)
        print(r.snapshot.text if r.snapshot else "")      # refs such as @e3 to act on
        try:
            s.fill(fields={"@e3": "ops@acme.test", "@e4": secret_ref("ACME_PASS")}, submit="@e5")
        except ReyaError as e:
            print(e.code, e.message, e.hint)              # stable code, what to do next
```

Asynchronous:

```python
import asyncio
from reya_browser import AsyncClient

async def main() -> None:
    async with AsyncClient() as rb:
        s = await rb.create_session(name="demo")
        r = await s.open(url="https://example.com")
        print(r.title)
        await s.close()

asyncio.run(main())
```

## Connecting

`Client(base_url=None, *, token=None, token_file=None, api_key=None, api_key_file=None, ca_file=None, name="python", timeout=None, ...)`
(`AsyncClient` takes the same)

- **Where:** `base_url`, else `REYA_BROWSER_URL`, else what the running service recorded in its
  run directory (its Unix socket when this user can connect to it, else its TCP address when that
  is a loopback address), else `http://127.0.0.1:9333`.
  `unix:///absolute/path/rb.sock` names the service's Unix socket (`server.socket`, by default
  `rb.sock` in the run directory); the path is taken as written, spaces included. A request over
  the socket is always local, also when `server.trusted_proxies` lists a proxy on this machine
  and loopback TCP therefore counts as remote
  ([remote-access.md](../../docs/remote-access.md#a-proxy-on-this-machine-tailscale-serve)).
  Plain `http://` is accepted only for this machine (`127.0.0.0/8`, `::1`, `localhost`): to
  anywhere else the credential would travel unencrypted, so use `https://` (see
  [Remote use](#remote-use-with-an-api-key)).
- **Token:** `token`, else `token_file`, else `REYA_BROWSER_API_TOKEN`, else the service's token
  file (`api-token` in its data directory: `~/Library/Application Support/reya-browser` on macOS,
  `${XDG_DATA_HOME:-~/.local/share}/reya-browser` on Linux, `$REYA_BROWSER_HOME` when set). The file
  is opened without following a symbolic link, checked through the open descriptor, read up to
  4 KiB, and refused when it is a link, not a regular file, open to other users or owned by
  someone else, as the service does. A token from any source must be one word of printable
  ASCII; anything else is refused without being shown. A `server.api_token_file` set in the
  service's configuration is not read: pass it as `token_file`.
- The client introduces itself on the first call and keeps that identity: sessions it creates are
  leased to it. `close()` (or leaving the `with` block) ends it, and the service closes the
  sessions it still holds. A client idle for the service's limit (15 minutes by default) expires;
  `ping()` keeps it alive.

## Remote use with an API key

From another machine, use an API key the operator made for you (`reya-browser key create NAME
--out FILE`, optionally narrowed with `--tools`, `--profiles`, `--secrets` and limits) and the
service's `https://` address:

```python
from reya_browser import Client

with Client("https://browser.internal:9333", api_key_file="/home/me/.config/rb.key",
            ca_file="/etc/ssl/rb-ca.pem") as rb:
    print(rb.whoami().key)  # id, name, expiry and restrictions; never the key itself
```

- **Credential order** (first found wins): the `api_key`, `api_key_file`, `token` or `token_file`
  argument (pass at most one; two is an `INVALID_PARAMS` error), then `REYA_BROWSER_KEY_FILE`,
  then `REYA_BROWSER_KEY`, then `REYA_BROWSER_API_TOKEN`, then the service's token file. An
  argument always beats the environment. A key file is held to the token file's rules (owner-only,
  no symbolic link). A key must look like `rbk_<16 hex>_<43 characters>`; anything else, including
  a line break, is refused without being shown. The key is sent only in the `Authorization`
  header to the base URL: never on a redirect (redirects are not followed), never in a `repr`,
  error or log line.
- **TLS:** `https://` is verified against the system's trusted certificates plus `ca_file` (or
  `REYA_BROWSER_CA_FILE`), a PEM file, for a service whose certificate comes from a private CA.
  Verification, host name included, cannot be turned off; a failure raises `ReyaConnectionError`
  with code `TLS_UNTRUSTED`. The service records only its host and port, so pass its `https://`
  URL: a plain `http://` request to its TLS port is answered with a hint to use `https://`.
- **Plain http:** to a host other than this machine the client refuses to send any credential
  (`ReyaAuthError`, `TLS_REQUIRED`), as the service refuses it. `dangerously_allow_insecure_http=True`
  turns that off, for a network you fully trust; the credential then crosses it unencrypted.
- **Refusals:** `ReyaAuthError` for `UNAUTHORIZED`, `AUTH_LOCKED`, `TLS_REQUIRED`,
  `REMOTE_KEY_REQUIRED` and `OPERATOR_LOCAL_ONLY`; `ReyaRateLimitError` for `RATE_LIMITED`,
  `API_BUSY` and `SESSION_LIMIT`; `ReyaForbiddenError` for `PROFILE_NOT_ALLOWED` and
  `SECRET_NOT_ALLOWED`. `retry_after` carries the service's Retry-After in seconds. A tool the key
  is not allowed is refused by the service, and its error is raised as given.
- **Retries:** a read-only or idempotent call (`snapshot`, `read`, `screenshot`, ...; listed in
  `RETRYABLE_TOOLS`) or a GET (`whoami`, `version`, `list_tools`) refused with `RATE_LIMITED` is
  repeated after its Retry-After, `rate_limit_retries=2` times at most, when the wait is at most
  `max_retry_wait=10.0` seconds and fits in the call's timeout. `rate_limit_retries=0` turns it
  off. Nothing else is repeated: never `AUTH_LOCKED` or `UNAUTHORIZED`.
- **Revoked or rotated keys:** calls raise `ReyaAuthError` (`UNAUTHORIZED`). An event stream the
  service ends because its key is no longer valid raises it too, with `end_reason` set; nothing
  reconnects.

## Calls, results and errors

Each tool method returns a `Result`: `ok`, `session`, `tab`, `url`, `title`, `changed`, `cursor`,
`notices`, `snapshot`, `data` (tool-specific, untyped), `text`, `artifacts`, `image` (screenshots;
`image.data_bytes()` decodes it) and `raw` (the whole answer). A failure raises `ReyaError` with
`code` (compare with `ErrorCode.STALE_REF` and friends), `message`, `hint`, `status` and, when the
service answered, `result`. `ReyaTimeoutError`, `ReyaCancelledError` and `ReyaConnectionError` are
subclasses. `call(tool, args)` is the untyped escape hatch; it takes only the tools listed in
`TOOL_NAMES`. Sessions are named by id (`s_xxxxxx`) or by 1-64 letters, digits, `_` or `-`;
anything else is refused before a request is made. Redirects are never followed.

- **Timeouts:** `timeout=` seconds per call, or the client's default; it covers the
  introduction the first call makes. When it runs out the request is abandoned and the service
  cancels the call.
- **Cancellation:** sync calls take `cancel=CancelToken()`; `token.cancel()` from another thread
  abandons them. Async calls are cancelled by cancelling their task.
- **Events:** `session.stream_events(types="download.*")` (one glob or a list) yields `Event` items live (and `Gap`
  when events were lost) until the service ends the stream; `end_reason` says why.

## Secrets

The client never accepts, sends or logs a secret value. Arguments that take a secret take its
name as a placeholder: `secret_ref("ACME_PASS")` is `<secret>ACME_PASS</secret>`, and the service
types the value from its vault on the sites the secret allows. The token is kept out of reprs,
error messages and the `reya_browser` logger (which logs method, path, status and duration only).

## Not covered

Only what the agent token may do. Operator functions (providing secrets, taking over a session,
dashboard links, webhooks, the recordings and replay-library routes, forced closes, stopping the
service) take the operator token and are not part of this client; use the `reya-browser` CLI.
The agent's own `record` tool (its action log, trace export, saving and running replay scripts)
is included, as the service serves it.

## Development

```bash
cd sdk/python
python3 -m venv .venv && .venv/bin/pip install mypy build
.venv/bin/python -m unittest discover -s tests -p 'test_*.py'   # unit + integration
.venv/bin/mypy                                                  # strict type check
.venv/bin/python -m build --outdir /tmp/rb-dist                 # sdist and wheel
```

The integration test builds the service from this repository (or uses `REYA_BROWSER_BIN`), runs
it on a temporary data directory and drives a headless browser; it is skipped without Go or a
browser, or with `REYA_SDK_SKIP_INTEGRATION=1`.

`src/reya_browser/_generated.py` is generated: run `go generate ./sdk/...` from the repository
root after changing a tool, and never edit it by hand.

## License

Apache-2.0, as the repository.
