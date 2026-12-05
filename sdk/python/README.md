# reya-browser (Python)

Python client for the [Reya Browser](https://github.com/sahilparekh/reya-browser) agent API: a
synchronous `Client` and an asyncio `AsyncClient`, standard library only, typed (`py.typed`),
Python 3.10 or later.

> **Not on PyPI yet.** Nothing is published, and the package carries the
> `Private :: Do Not Upload` classifier, which PyPI refuses, so it cannot be uploaded by accident.
> Install it from this repository (below).

Every tool the service serves (`open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`,
`screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`,
`session`, `profile`, `secret`, `human`, `record`) is a method with typed keyword arguments. The
methods and result types are generated from the service's own tool catalog, so they match the
service built from the same commit.

## Install from source

```bash
pip install ./sdk/python          # from a checkout of this repository
```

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

`Client(base_url=None, *, token=None, token_file=None, name="python", timeout=None, allow_remote_http=False)`

- **Where:** `base_url`, else `REYA_BROWSER_URL`, else the address the running service recorded in
  its run directory (taken only when it is a loopback address), else `http://127.0.0.1:9333`.
  Plain `http://` is accepted only for this machine (`127.0.0.0/8`, `::1`, `localhost`): to
  anywhere else the token would travel unencrypted, so use `https://` or pass
  `allow_remote_http=True` on a network you trust.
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
