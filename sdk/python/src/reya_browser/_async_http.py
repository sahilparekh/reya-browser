"""The asynchronous transport: HTTP/1.1 over asyncio streams, one connection per request.

The service answers plain HTTP/1.1 (Content-Length or chunked bodies), which is all this speaks.
Cancelling the task that awaits a call closes its connection, and the service cancels the call.
"""

from __future__ import annotations

import asyncio
import logging
import ssl
import time
from typing import AsyncIterator, Dict, Optional, Tuple

from ._config import socket_path, split_url
from ._http import tls_failure, unreachable
from .errors import BAD_RESPONSE, ReyaConnectionError, ReyaError, ReyaTimeoutError

log = logging.getLogger("reya_browser")

Answer = Tuple[int, Dict[str, str], bytes]

MAX_HEAD = 64 << 10
MAX_BODY = 256 << 20
MAX_INTERIM = 8  # informational (1xx) answers accepted before the real one


def _bad(message: str) -> ReyaError:
    return ReyaError(BAD_RESPONSE, message, "Check that the base URL points at reya-browser.")


def _unsafe(s: str) -> bool:
    return any(ord(c) < 0x20 or ord(c) == 0x7F for c in s)


def _broken(e: BaseException) -> ReyaConnectionError:
    return ReyaConnectionError(
        "SERVICE_UNAVAILABLE",
        f"the connection to the service broke ({type(e).__name__})",
        "Check that the service is still running.",
    )


class _Conn:
    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        self.reader = reader
        self.writer = writer

    async def close(self) -> None:
        try:
            self.writer.close()
        except Exception:  # noqa: BLE001
            return
        try:
            await asyncio.wait_for(self.writer.wait_closed(), 1.0)
        except BaseException:  # noqa: BLE001 - closing must not mask what is being raised
            pass


class AsyncTransport:
    def __init__(self, url: str, connect_timeout: float, tls: Optional[ssl.SSLContext] = None) -> None:
        self.url = url
        self._scheme, self._host, self._port, self._prefix = split_url(url)
        self._connect_timeout = connect_timeout
        self._tls = tls
        self._unix = socket_path(url)

    async def _connect(self) -> _Conn:
        ctx = (self._tls or ssl.create_default_context()) if self._scheme == "https" else None
        try:
            if self._unix is not None:
                opening = asyncio.open_unix_connection(self._unix, limit=1 << 20)
            else:
                opening = asyncio.open_connection(self._host, self._port, ssl=ctx, limit=1 << 20)
            r, w = await asyncio.wait_for(opening, self._connect_timeout)
        except (OSError, asyncio.TimeoutError) as e:
            tls_err = tls_failure(e, self.url)
            if tls_err is not None:
                raise tls_err from None
            raise unreachable(self.url, getattr(e, "strerror", None) or type(e).__name__) from None
        return _Conn(r, w)

    def _head(self, method: str, path: str, body: Optional[bytes], hdrs: Dict[str, str]) -> bytes:
        # Nothing with a line break or another control character is written into the request:
        # it would end the line and start a header of the sender's choosing. Values are not echoed.
        if _unsafe(method) or " " in method or _unsafe(path) or " " in path:
            raise ReyaError("INVALID_PARAMS", "the request's method or path holds a space or a control character")
        for k, v in hdrs.items():
            if _unsafe(k) or ":" in k or " " in k or _unsafe(v):
                raise ReyaError("INVALID_PARAMS", "a request header holds a line break or a control character")
        host = self._host if ":" not in self._host else f"[{self._host}]"
        default = 443 if self._scheme == "https" else 80
        port = "" if self._unix is not None or self._port == default else f":{self._port}"
        lines = [f"{method} {self._prefix}{path} HTTP/1.1", f"Host: {host}{port}"]
        for k, v in hdrs.items():
            lines.append(f"{k}: {v}")
        lines.append("Connection: close")
        if body is not None:
            lines.append(f"Content-Length: {len(body)}")
        try:
            return ("\r\n".join(lines) + "\r\n\r\n").encode("latin-1")
        except UnicodeEncodeError:
            raise ReyaError("INVALID_PARAMS", "a request header holds a character HTTP does not allow") from None

    async def _send(self, c: _Conn, head: bytes, body: Optional[bytes]) -> Tuple[int, Dict[str, str]]:
        c.writer.write(head)
        if body:
            c.writer.write(body)
        await c.writer.drain()
        return await _read_head(c.reader)

    async def request(
        self, method: str, path: str, body: Optional[bytes], hdrs: Dict[str, str], timeout: Optional[float]
    ) -> Answer:
        start = time.monotonic()

        head = self._head(method, path, body, hdrs)

        async def run() -> Answer:
            c = await self._connect()
            try:
                status, out = await self._send(c, head, body)
                return status, out, await _read_all(_body(c.reader, out))
            except (OSError, asyncio.IncompleteReadError, EOFError, ValueError) as e:
                raise _broken(e) from None
            finally:
                await c.close()

        try:
            if timeout is None:
                ans = await run()
            else:
                ans = await asyncio.wait_for(run(), timeout)
        except asyncio.TimeoutError:
            raise ReyaTimeoutError(
                "TIMEOUT",
                f"no answer within {timeout:g}s; the call was abandoned",
                "Pass a larger timeout=, or split the work into shorter calls.",
            ) from None
        log.debug("%s %s -> %d in %.0f ms", method, path.split("?", 1)[0], ans[0], (time.monotonic() - start) * 1000)
        return ans

    async def stream(self, path: str, hdrs: Dict[str, str], idle_timeout: Optional[float]) -> "AsyncStream":
        head = self._head("GET", path, None, hdrs)
        c = await self._connect()
        try:
            status, out = await asyncio.wait_for(self._send(c, head, None), idle_timeout)
        except asyncio.TimeoutError:
            await c.close()
            raise ReyaTimeoutError("TIMEOUT", "the service did not answer the stream request in time") from None
        except (OSError, asyncio.IncompleteReadError, EOFError, ValueError) as e:
            await c.close()
            raise _broken(e) from None
        except BaseException:
            await c.close()
            raise
        log.debug("GET %s -> %d (stream)", path.split("?", 1)[0], status)
        return AsyncStream(c, status, out, idle_timeout)


class AsyncStream:
    """The lines of a streamed answer; aclose() ends it."""

    def __init__(self, c: _Conn, status: int, headers: Dict[str, str], idle_timeout: Optional[float]) -> None:
        self.status = status
        self.headers = headers
        self._c = c
        self._idle = idle_timeout
        self._body = _body(c.reader, headers)
        self._closed = False

    async def read_all(self) -> bytes:
        try:
            return await _read_all(self._body)
        except (OSError, asyncio.IncompleteReadError, EOFError, ValueError) as e:
            raise _broken(e) from None
        finally:
            await self.aclose()

    async def lines(self) -> AsyncIterator[str]:
        buf = b""
        try:
            while True:
                try:
                    if self._idle is None:
                        chunk = await self._body.__anext__()
                    else:
                        chunk = await asyncio.wait_for(self._body.__anext__(), self._idle)
                except StopAsyncIteration:
                    return
                except asyncio.TimeoutError:
                    raise ReyaTimeoutError("TIMEOUT", "the service sent nothing for too long", "Retry, or raise idle_timeout.") from None
                except (OSError, asyncio.IncompleteReadError, EOFError, ValueError) as e:
                    if self._closed:
                        return
                    raise _broken(e) from None
                buf += chunk
                while b"\n" in buf:
                    line, buf = buf.split(b"\n", 1)
                    yield line.decode("utf-8", errors="replace").rstrip("\r")
                if len(buf) > 1 << 20:
                    raise ReyaError("BAD_RESPONSE", "an event stream line is too long")
        finally:
            await self.aclose()

    async def aclose(self) -> None:
        if not self._closed:
            self._closed = True
            await self._c.close()


async def _read_all(body: AsyncIterator[bytes]) -> bytes:
    chunks = []
    size = 0
    async for chunk in body:
        size += len(chunk)
        if size > MAX_BODY:
            raise _bad("the answer is larger than this client accepts")
        chunks.append(chunk)
    return b"".join(chunks)


async def _read_head(r: asyncio.StreamReader) -> Tuple[int, Dict[str, str]]:
    total = 0
    for _ in range(MAX_INTERIM + 1):
        status_line = await r.readline()
        total += len(status_line)
        if not status_line:
            raise EOFError("the connection closed before the answer")
        parts = status_line.decode("latin-1").split(" ", 2)
        if len(parts) < 2 or not parts[0].startswith("HTTP/1.") or not parts[1].isdigit():
            raise _bad("the answer is not HTTP/1.x")
        status = int(parts[1])
        out: Dict[str, str] = {}
        while True:
            line = await r.readline()
            total += len(line)
            if total > MAX_HEAD:
                raise _bad("the answer's head is too large")
            if not line:
                raise EOFError("the connection closed inside the answer's head")
            s = line.decode("latin-1").rstrip("\r\n")
            if s == "":
                break
            k, _, v = s.partition(":")
            key = k.strip().lower()
            out[key] = (out[key] + ", " + v.strip()) if key in out else v.strip()
        if not 100 <= status < 200:
            return status, out
    raise _bad("the service sent too many informational answers")


async def _body(r: asyncio.StreamReader, headers: Dict[str, str]) -> AsyncIterator[bytes]:
    if "chunked" in headers.get("transfer-encoding", "").lower():
        while True:
            size_line = await r.readline()
            if not size_line:
                raise EOFError("the connection closed inside a chunked body")
            field = size_line.split(b";", 1)[0].strip()
            try:
                size = int(field, 16) if field and all(c in b"0123456789abcdefABCDEF" for c in field) else -1
            except ValueError:
                size = -1
            if size < 0:
                raise _bad("a chunk of the answer has no valid size")
            if size > MAX_BODY:
                raise _bad("the answer is larger than this client accepts")
            if size == 0:
                while True:  # trailers
                    t = await r.readline()
                    if t in (b"\r\n", b"\n", b""):
                        return
            data = await r.readexactly(size)
            await r.readexactly(2)
            yield data
    elif "content-length" in headers:
        v = headers["content-length"]
        if not v.isdigit() or int(v) > MAX_BODY:
            raise _bad("the answer's length is not valid or larger than this client accepts")
        n = int(v)
        if n:
            yield await r.readexactly(n)
    else:
        while True:
            data = await r.read(64 << 10)
            if not data:
                return
            yield data
