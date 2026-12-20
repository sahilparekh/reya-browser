"""The clients: connection handling and ergonomics around the generated tool methods."""

from __future__ import annotations

import asyncio
import threading
import time
from types import TracebackType
from typing import Any, AsyncIterator, Awaitable, Callable, Dict, Iterable, Iterator, List, Mapping, Optional, Type, TypeVar, Union
from urllib.parse import quote

from . import _protocol as proto
from ._async_http import AsyncStream, AsyncTransport
from ._auth import AuthInfo
from ._cancel import CancelToken
from ._config import Token, resolve_credential, resolve_url, tls_context
from ._generated import RETRYABLE_TOOLS, Result, _AsyncSessionTools, _AsyncTools, _SessionTools, _Tools
from ._http import SyncStream, SyncTransport
from ._protocol import Event, Gap, StreamItem
from .errors import ReyaCancelledError, ReyaError, ReyaRateLimitError, ReyaTimeoutError

DEFAULT_CONNECT_TIMEOUT = 10.0
DEFAULT_IDLE_TIMEOUT = 60.0  # the service sends a keep-alive comment every 20 s

DEFAULT_RATE_LIMIT_RETRIES = 2
DEFAULT_MAX_RETRY_WAIT = 10.0

Types = Union[str, Iterable[str], None]
_T = TypeVar("_T")


class _Settings:
    """What both clients take from their arguments: where, which credential, TLS, retries."""

    def __init__(
        self,
        base_url: Optional[str],
        token: Optional[str],
        token_file: Optional[str],
        api_key: Optional[str],
        api_key_file: Optional[str],
        ca_file: Optional[str],
        dangerously_allow_insecure_http: bool,
        rate_limit_retries: int,
        max_retry_wait: float,
    ) -> None:
        self.base_url = resolve_url(base_url, dangerously_allow_insecure_http=dangerously_allow_insecure_http)
        self.token = resolve_credential(token=token, token_file=token_file, api_key=api_key, api_key_file=api_key_file)
        self.tls = tls_context(ca_file) if self.base_url.startswith("https:") else None
        if not isinstance(rate_limit_retries, int) or rate_limit_retries < 0:
            raise ReyaError("INVALID_PARAMS", "rate_limit_retries must be 0 (off) or more")
        self.retries = rate_limit_retries
        self.max_wait = max_retry_wait

    def retry_wait(self, e: ReyaRateLimitError, retryable: bool, tries: int, deadline: Optional[float]) -> Optional[float]:
        """How long to wait before repeating a call refused for its rate, or None to give up.
        Only RATE_LIMITED is repeated, only for calls that are safe to repeat, at most retries
        times, never longer than max_wait or past the call's timeout."""
        if not retryable or e.code != "RATE_LIMITED" or tries >= self.retries:
            return None
        wait = 1.0 if e.retry_after is None else e.retry_after
        if wait > self.max_wait:
            return None
        if deadline is not None and time.monotonic() + wait >= deadline:
            return None
        return wait


def _deadline(timeout: Optional[float]) -> Optional[float]:
    return None if timeout is None else time.monotonic() + timeout


def _remaining(deadline: Optional[float]) -> Optional[float]:
    return None if deadline is None else max(0.001, deadline - time.monotonic())


def _sleep(seconds: float, cancel: Optional[CancelToken]) -> None:
    ev = threading.Event()
    unregister = cancel._register(ev.set) if cancel is not None else (lambda: None)
    try:
        if ev.wait(seconds):
            raise ReyaCancelledError("CANCELLED", "the call was cancelled while waiting to retry")
    finally:
        unregister()


def _lock_timeout() -> ReyaTimeoutError:
    return ReyaTimeoutError("TIMEOUT", "no answer in time: another call was still introducing this client", "Retry, or raise the timeout.")


def _client_name(name: str) -> Dict[str, Any]:
    return {"name": name} if name else {}


def _raise_stream_status(status: int, headers: Mapping[str, str], body: bytes) -> None:
    # A refused stream answers with the JSON envelope and an error status.
    proto.decode(status, headers, body)
    raise ReyaError("BAD_RESPONSE", f"the event stream answered HTTP {status}", status=status)


# ---- synchronous ----


class EventStream:
    """A session's live events. Iterate it for :class:`Event` items (and :class:`Gap` items when
    events were lost); iteration ends when the service ends the stream, with ``end_reason`` set
    (for example "session closed"). When the service ends it because the API key it was opened
    with was revoked, rotated or expired, iteration raises :class:`ReyaAuthError`
    (``UNAUTHORIZED``) instead; nothing reconnects. Use it as a context manager, or call
    :meth:`close`."""

    def __init__(self, stream: SyncStream) -> None:
        self._stream = stream
        self._parser = proto.SSEParser()
        self._lines = stream.lines()

    @property
    def end_reason(self) -> Optional[str]:
        """Why the service ended the stream, once it did."""
        return self._parser.end_reason

    @property
    def last_seq(self) -> Optional[int]:
        """The sequence number of the last event received: pass it as since= to resume."""
        v = self._parser.last_id
        return int(v) if v and v.isdigit() else None

    def __iter__(self) -> Iterator[StreamItem]:
        return self

    def __next__(self) -> StreamItem:
        for line in self._lines:
            item = self._parser.feed(line)
            if item is not None:
                return item
            if self._parser.end_reason is not None:
                self.close()
                if self._parser.end_reason == proto.KEY_GONE:
                    raise proto.key_gone_error()
                raise StopIteration
        raise StopIteration

    def close(self) -> None:
        """Stop reading and close the connection."""
        self._stream.close()

    def __enter__(self) -> EventStream:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


class Session(_SessionTools):
    """A handle on one session: every tool method fills in the session.

    Get one from :meth:`Client.create_session` or :meth:`Client.use_session`. As a context
    manager it closes the session on exit.
    """

    def __init__(self, client: Client, name: str, created: Optional[Result] = None) -> None:
        self.client = client
        self.name = name
        #: The result of the call that created the session, when this handle made it.
        self.created = created

    def _call(
        self,
        tool: str,
        args: Dict[str, Any],
        timeout: Optional[float] = None,
        cancel: Optional[CancelToken] = None,
    ) -> Result:
        args = dict(args)
        args["session"] = self.name
        return self.client._call(tool, args, timeout, cancel)

    def info(self, *, timeout: Optional[float] = None) -> Result:
        """The session's description (session get)."""
        return self.client.session(action="get", name=self.name, timeout=timeout)

    def release(self, *, timeout: Optional[float] = None) -> Result:
        """Give up the lease and leave the session open for others."""
        return self.client.session(action="release", name=self.name, timeout=timeout)

    def renew(self, lease_ttl_s: Optional[int] = None, *, timeout: Optional[float] = None) -> Result:
        """Renew the lease."""
        return self.client.session(action="renew", name=self.name, lease_ttl_s=lease_ttl_s, timeout=timeout)

    def close(self, *, timeout: Optional[float] = None) -> Result:
        """Close the session and its browser."""
        return self.client.session(action="close", name=self.name, timeout=timeout)

    def stream_events(
        self,
        *,
        types: Types = None,
        tab: Optional[str] = None,
        since: Optional[int] = None,
        idle_timeout: Optional[float] = DEFAULT_IDLE_TIMEOUT,
        cancel: Optional[CancelToken] = None,
    ) -> EventStream:
        """Stream the session's events live. See :meth:`Client.stream_events`."""
        return self.client.stream_events(self.name, types=types, tab=tab, since=since, idle_timeout=idle_timeout, cancel=cancel)

    def __enter__(self) -> Session:
        return self

    def __exit__(self, *exc: object) -> None:
        try:
            self.close()
        except ReyaError:
            if exc[0] is None:
                raise

    def __repr__(self) -> str:
        return f"Session(name={self.name!r})"


class Client(_Tools[Session]):
    """A synchronous client of the agent API.

    It finds the service and its agent token the way the CLI does (see the package README),
    introduces itself on the first call, and keeps that identity for every call: sessions it
    creates are leased to it, and :meth:`close` (or leaving a ``with`` block) ends it, which
    closes those sessions. A client that sends nothing for the service's idle limit (15 minutes
    by default) expires; :meth:`ping` keeps it alive.

    Args:
        base_url: The service's URL, e.g. ``http://127.0.0.1:9333``, ``https://browser.example.com:9333``
            or ``unix:///path/to/rb.sock`` (its Unix socket, on the service's machine). With none,
            and no ``REYA_BROWSER_URL``, the running service's socket is used, else its TCP address.
        token: The agent token. Never printed or logged by this client.
        token_file: A file holding the agent token, read with the same checks as the service.
        api_key: An API key (``rbk_...``) instead of the token, for use from other machines.
            Never printed or logged by this client.
        api_key_file: A file holding the API key, owner-only (0600) like the token file.
        name: A name for this agent, shown in lease owners.
        timeout: Default seconds to wait for each call's answer (the first call's introduction
            included); None waits as long as the service lets a call run.
        connect_timeout: Seconds to wait for a connection.
        ca_file: PEM certificates to trust for https:// besides the system's (else
            ``REYA_BROWSER_CA_FILE``). Verification cannot be turned off.
        dangerously_allow_insecure_http: Send the credential over plain http:// to a host other
            than this machine. Off by default: it would cross the network unencrypted, and the
            service refuses it (TLS_REQUIRED) unless set up for it.
        rate_limit_retries: How many times a read-only or idempotent call refused with
            RATE_LIMITED is repeated after the service's Retry-After (default 2; 0: never).
        max_retry_wait: The longest Retry-After to wait for, in seconds (default 10); a longer
            one is raised at once.

    Credentials, first found: ``api_key``, ``api_key_file``, ``token`` or ``token_file`` (pass
    at most one); ``REYA_BROWSER_KEY_FILE``; ``REYA_BROWSER_KEY``; ``REYA_BROWSER_API_TOKEN``; the
    service's token file on this machine.

    It is safe to share between threads.
    """

    def __init__(
        self,
        base_url: Optional[str] = None,
        *,
        token: Optional[str] = None,
        token_file: Optional[str] = None,
        api_key: Optional[str] = None,
        api_key_file: Optional[str] = None,
        name: str = "python",
        timeout: Optional[float] = None,
        connect_timeout: float = DEFAULT_CONNECT_TIMEOUT,
        ca_file: Optional[str] = None,
        dangerously_allow_insecure_http: bool = False,
        rate_limit_retries: int = DEFAULT_RATE_LIMIT_RETRIES,
        max_retry_wait: float = DEFAULT_MAX_RETRY_WAIT,
    ) -> None:
        self._settings = _Settings(base_url, token, token_file, api_key, api_key_file, ca_file,
                                   dangerously_allow_insecure_http, rate_limit_retries, max_retry_wait)
        self.base_url = self._settings.base_url
        self._token: Token = self._settings.token
        self.name = name
        self.timeout = timeout
        self._t = SyncTransport(self.base_url, connect_timeout, self._settings.tls)
        self._lock = threading.Lock()
        self._client_id: Optional[str] = None
        self._closed = False

    def __repr__(self) -> str:
        return f"Client(base_url={self.base_url!r}, credential={self.credential!r}, client_id={self._client_id!r})"

    @property
    def credential(self) -> str:
        """Which kind of credential this client sends: "key" (an API key) or "token"."""
        return self._token.kind

    # -- connection --

    @property
    def client_id(self) -> Optional[str]:
        """The id the service gave this client, once connected."""
        return self._client_id

    def _timeout(self, timeout: Optional[float]) -> Optional[float]:
        return self.timeout if timeout is None else timeout

    def connect(self, *, timeout: Optional[float] = None, cancel: Optional[CancelToken] = None) -> str:
        """Introduce this client to the service (done on the first call otherwise); returns its id.
        ``timeout`` (default: the client's) and ``cancel`` bound the introduction."""
        t = self._timeout(timeout)
        if not self._lock.acquire(timeout=-1 if t is None else t):
            raise _lock_timeout()
        try:
            if self._closed:
                raise ReyaError("CLIENT_UNKNOWN", "this client was closed", "Create a new Client.")
            if self._client_id is None:
                data = self._json("POST", "/v1/clients", _client_name(self.name), None, t, cancel)
                self._client_id = proto.check_client_id(data.get("client"))
            return self._client_id
        finally:
            self._lock.release()

    def ping(self, *, timeout: Optional[float] = None) -> None:
        """Tell the service this client is still here."""
        cid = self.connect(timeout=timeout)
        self._json("POST", f"/v1/clients/{quote(cid, safe='')}/ping", None, None, self._timeout(timeout), None)

    def close(self) -> None:
        """End this client. The service closes the sessions it holds."""
        with self._lock:
            cid, self._client_id, self._closed = self._client_id, None, True
        if cid is None:
            return
        try:
            self._json("DELETE", f"/v1/clients/{quote(cid, safe='')}", None, None, self.timeout, None)
        except ReyaError as e:
            if e.code != "CLIENT_UNKNOWN":
                raise

    def __enter__(self) -> Client:
        return self

    def __exit__(self, exc_type: Optional[Type[BaseException]], exc: Optional[BaseException], tb: Optional[TracebackType]) -> None:
        try:
            self.close()
        except ReyaError:
            if exc_type is None:
                raise

    # -- calls --

    def _headers(self, body: bool, client_id: Optional[str], accept: str = "application/json") -> Any:
        return lambda: proto.headers(self._token, client_id, body=body, accept=accept)

    def _send(
        self,
        method: str,
        path: str,
        body: Optional[Mapping[str, Any]],
        client_id: Optional[str],
        timeout: Optional[float],
        cancel: Optional[CancelToken],
    ) -> Any:
        data = proto.encode(body)
        return self._t.request(method, path, data, self._headers(data is not None, client_id), timeout, cancel)

    def _json(
        self,
        method: str,
        path: str,
        body: Optional[Mapping[str, Any]],
        client_id: Optional[str],
        timeout: Optional[float],
        cancel: Optional[CancelToken],
    ) -> Dict[str, Any]:
        status, hdrs, raw = self._send(method, path, body, client_id, timeout, cancel)
        res = proto.decode(status, hdrs, raw)
        return res.data if isinstance(res.data, dict) else {}

    def _retrying(self, retryable: bool, timeout: Optional[float], cancel: Optional[CancelToken], attempt: Callable[[Optional[float]], _T]) -> _T:
        deadline = _deadline(timeout)
        tries = 0
        while True:
            try:
                return attempt(_remaining(deadline))
            except ReyaRateLimitError as e:
                wait = self._settings.retry_wait(e, retryable, tries, deadline)
                if wait is None:
                    raise
            tries += 1
            _sleep(wait, cancel)

    def _call(
        self,
        tool: str,
        args: Dict[str, Any],
        timeout: Optional[float] = None,
        cancel: Optional[CancelToken] = None,
    ) -> Result:
        path = proto.tool_path(tool)

        def once(t: Optional[float]) -> Result:
            cid = self.connect(timeout=t, cancel=cancel)
            status, hdrs, raw = self._send("POST", path, args, cid, t, cancel)
            return proto.decode(status, hdrs, raw)

        return self._retrying(tool in RETRYABLE_TOOLS, self._timeout(timeout), cancel, once)

    def _get(self, path: str, timeout: Optional[float]) -> Dict[str, Any]:
        return self._retrying(True, self._timeout(timeout), None, lambda t: self._json("GET", path, None, None, t, None))

    def _create_session(
        self,
        args: Dict[str, Any],
        timeout: Optional[float] = None,
        cancel: Optional[CancelToken] = None,
    ) -> Session:
        t = self._timeout(timeout)
        cid = self.connect(timeout=t, cancel=cancel)
        status, hdrs, raw = self._send("POST", "/v1/sessions", args, cid, t, cancel)
        res = proto.decode(status, hdrs, raw)
        name = res.session or (res.data.get("name") if isinstance(res.data, dict) else None)
        if not isinstance(name, str) or not name:
            raise ReyaError("BAD_RESPONSE", "the service did not name the session it created")
        return Session(self, name, res)

    def call(
        self,
        tool: str,
        args: Optional[Mapping[str, Any]] = None,
        *,
        timeout: Optional[float] = None,
        cancel: Optional[CancelToken] = None,
    ) -> Result:
        """Call a tool by name with an argument object: the untyped escape hatch."""
        return self._call(tool, dict(args or {}), timeout, cancel)

    def use_session(self, name: str) -> Session:
        """A handle on an existing session, by id or name (no call is made)."""
        return Session(self, proto.check_session(name))

    def list_tools(self, *, timeout: Optional[float] = None) -> List[Dict[str, Any]]:
        """The tools this service serves, with their input schemas."""
        tools = self._get("/v1/tools", timeout).get("tools")
        return list(tools) if isinstance(tools, list) else []

    def version(self, *, timeout: Optional[float] = None) -> Dict[str, Any]:
        """The service's version and API version."""
        return self._get("/v1/version", timeout)

    def whoami(self, *, timeout: Optional[float] = None) -> AuthInfo:
        """Which credential the service takes this client's for (GET /v1/auth) and, for an API
        key, its id, name, expiry and restrictions (tools, profiles, secrets, limits). Never the
        key itself."""
        return AuthInfo.from_json(self._get("/v1/auth", timeout))

    def stream_events(
        self,
        session: str,
        *,
        types: Types = None,
        tab: Optional[str] = None,
        since: Optional[int] = None,
        idle_timeout: Optional[float] = DEFAULT_IDLE_TIMEOUT,
        cancel: Optional[CancelToken] = None,
    ) -> EventStream:
        """Stream a session's events live (Server-Sent Events).

        Without ``since`` the stream starts with the next event; with it, events after that
        sequence number that the service still keeps come first. ``types`` takes globs such as
        ``download.*`` (one string or several). ``idle_timeout`` bounds the wait for any traffic (the service sends a
        keep-alive every 20 s).
        """
        path = proto.stream_path(session, types, tab, since)
        cid = self.connect(timeout=idle_timeout, cancel=cancel)
        s = self._t.stream(path, self._headers(False, cid, "text/event-stream"), idle_timeout, cancel)
        if s.status != 200 or not s.headers.get("content-type", "").startswith("text/event-stream"):
            _raise_stream_status(s.status, s.headers, s.read_all())
        return EventStream(s)


# ---- asynchronous ----


class AsyncEventStream:
    """A session's live events for the asynchronous client: ``async for`` it. See
    :class:`EventStream`."""

    def __init__(self, stream: AsyncStream) -> None:
        self._stream = stream
        self._parser = proto.SSEParser()
        self._lines = stream.lines()

    @property
    def end_reason(self) -> Optional[str]:
        return self._parser.end_reason

    @property
    def last_seq(self) -> Optional[int]:
        v = self._parser.last_id
        return int(v) if v and v.isdigit() else None

    def __aiter__(self) -> AsyncIterator[StreamItem]:
        return self

    async def __anext__(self) -> StreamItem:
        async for line in self._lines:
            item = self._parser.feed(line)
            if item is not None:
                return item
            if self._parser.end_reason is not None:
                await self.aclose()
                if self._parser.end_reason == proto.KEY_GONE:
                    raise proto.key_gone_error()
                raise StopAsyncIteration
        raise StopAsyncIteration

    async def aclose(self) -> None:
        await self._stream.aclose()

    async def __aenter__(self) -> AsyncEventStream:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()


class AsyncSession(_AsyncSessionTools):
    """A handle on one session for :class:`AsyncClient`. See :class:`Session`."""

    def __init__(self, client: AsyncClient, name: str, created: Optional[Result] = None) -> None:
        self.client = client
        self.name = name
        self.created = created

    async def _call(self, tool: str, args: Dict[str, Any], timeout: Optional[float] = None) -> Result:
        args = dict(args)
        args["session"] = self.name
        return await self.client._call(tool, args, timeout)

    async def info(self, *, timeout: Optional[float] = None) -> Result:
        return await self.client.session(action="get", name=self.name, timeout=timeout)

    async def release(self, *, timeout: Optional[float] = None) -> Result:
        return await self.client.session(action="release", name=self.name, timeout=timeout)

    async def renew(self, lease_ttl_s: Optional[int] = None, *, timeout: Optional[float] = None) -> Result:
        return await self.client.session(action="renew", name=self.name, lease_ttl_s=lease_ttl_s, timeout=timeout)

    async def close(self, *, timeout: Optional[float] = None) -> Result:
        return await self.client.session(action="close", name=self.name, timeout=timeout)

    async def stream_events(
        self,
        *,
        types: Types = None,
        tab: Optional[str] = None,
        since: Optional[int] = None,
        idle_timeout: Optional[float] = DEFAULT_IDLE_TIMEOUT,
    ) -> AsyncEventStream:
        return await self.client.stream_events(self.name, types=types, tab=tab, since=since, idle_timeout=idle_timeout)

    async def __aenter__(self) -> AsyncSession:
        return self

    async def __aexit__(self, *exc: object) -> None:
        try:
            await self.close()
        except ReyaError:
            if exc[0] is None:
                raise

    def __repr__(self) -> str:
        return f"AsyncSession(name={self.name!r})"


class AsyncClient(_AsyncTools[AsyncSession]):
    """An asyncio client of the agent API, with the same arguments and behaviour as
    :class:`Client`. Cancel a call by cancelling the task that awaits it: its connection is
    closed and the service cancels the call. Standard library only."""

    def __init__(
        self,
        base_url: Optional[str] = None,
        *,
        token: Optional[str] = None,
        token_file: Optional[str] = None,
        api_key: Optional[str] = None,
        api_key_file: Optional[str] = None,
        name: str = "python",
        timeout: Optional[float] = None,
        connect_timeout: float = DEFAULT_CONNECT_TIMEOUT,
        ca_file: Optional[str] = None,
        dangerously_allow_insecure_http: bool = False,
        rate_limit_retries: int = DEFAULT_RATE_LIMIT_RETRIES,
        max_retry_wait: float = DEFAULT_MAX_RETRY_WAIT,
    ) -> None:
        self._settings = _Settings(base_url, token, token_file, api_key, api_key_file, ca_file,
                                   dangerously_allow_insecure_http, rate_limit_retries, max_retry_wait)
        self.base_url = self._settings.base_url
        self._token: Token = self._settings.token
        self.name = name
        self.timeout = timeout
        self._t = AsyncTransport(self.base_url, connect_timeout, self._settings.tls)
        self._lock: Optional[Any] = None
        self._client_id: Optional[str] = None
        self._closed = False

    def __repr__(self) -> str:
        return f"AsyncClient(base_url={self.base_url!r}, credential={self.credential!r}, client_id={self._client_id!r})"

    @property
    def credential(self) -> str:
        """Which kind of credential this client sends: "key" (an API key) or "token"."""
        return self._token.kind

    @property
    def client_id(self) -> Optional[str]:
        return self._client_id

    def _timeout(self, timeout: Optional[float]) -> Optional[float]:
        return self.timeout if timeout is None else timeout

    async def connect(self, *, timeout: Optional[float] = None) -> str:
        """Introduce this client to the service (done on the first call otherwise); returns its id.
        ``timeout`` (default: the client's) bounds the introduction."""
        t = self._timeout(timeout)
        if self._lock is None:
            self._lock = asyncio.Lock()
        try:
            await asyncio.wait_for(self._lock.acquire(), t)
        except asyncio.TimeoutError:
            raise _lock_timeout() from None
        try:
            if self._closed:
                raise ReyaError("CLIENT_UNKNOWN", "this client was closed", "Create a new AsyncClient.")
            if self._client_id is None:
                data = await self._json("POST", "/v1/clients", _client_name(self.name), None, t)
                self._client_id = proto.check_client_id(data.get("client"))
            return self._client_id
        finally:
            self._lock.release()

    async def ping(self, *, timeout: Optional[float] = None) -> None:
        cid = await self.connect(timeout=timeout)
        await self._json("POST", f"/v1/clients/{quote(cid, safe='')}/ping", None, None, self._timeout(timeout))

    async def close(self) -> None:
        cid, self._client_id, self._closed = self._client_id, None, True
        if cid is None:
            return
        try:
            await self._json("DELETE", f"/v1/clients/{quote(cid, safe='')}", None, None, self.timeout)
        except ReyaError as e:
            if e.code != "CLIENT_UNKNOWN":
                raise

    async def __aenter__(self) -> AsyncClient:
        return self

    async def __aexit__(self, exc_type: Optional[Type[BaseException]], exc: Optional[BaseException], tb: Optional[TracebackType]) -> None:
        try:
            await self.close()
        except ReyaError:
            if exc_type is None:
                raise

    async def _send(
        self, method: str, path: str, body: Optional[Mapping[str, Any]], client_id: Optional[str], timeout: Optional[float]
    ) -> Any:
        data = proto.encode(body)
        return await self._t.request(method, path, data, proto.headers(self._token, client_id, body=data is not None), timeout)

    async def _json(
        self, method: str, path: str, body: Optional[Mapping[str, Any]], client_id: Optional[str], timeout: Optional[float]
    ) -> Dict[str, Any]:
        status, hdrs, raw = await self._send(method, path, body, client_id, timeout)
        res = proto.decode(status, hdrs, raw)
        return res.data if isinstance(res.data, dict) else {}

    async def _retrying(self, retryable: bool, timeout: Optional[float], attempt: Callable[[Optional[float]], Awaitable[_T]]) -> _T:
        deadline = _deadline(timeout)
        tries = 0
        while True:
            try:
                return await attempt(_remaining(deadline))
            except ReyaRateLimitError as e:
                wait = self._settings.retry_wait(e, retryable, tries, deadline)
                if wait is None:
                    raise
            tries += 1
            await asyncio.sleep(wait)

    async def _call(self, tool: str, args: Dict[str, Any], timeout: Optional[float] = None) -> Result:
        path = proto.tool_path(tool)

        async def once(t: Optional[float]) -> Result:
            cid = await self.connect(timeout=t)
            status, hdrs, raw = await self._send("POST", path, args, cid, t)
            return proto.decode(status, hdrs, raw)

        return await self._retrying(tool in RETRYABLE_TOOLS, self._timeout(timeout), once)

    async def _get(self, path: str, timeout: Optional[float]) -> Dict[str, Any]:
        return await self._retrying(True, self._timeout(timeout), lambda t: self._json("GET", path, None, None, t))

    async def _create_session(self, args: Dict[str, Any], timeout: Optional[float] = None) -> AsyncSession:
        t = self._timeout(timeout)
        cid = await self.connect(timeout=t)
        status, hdrs, raw = await self._send("POST", "/v1/sessions", args, cid, t)
        res = proto.decode(status, hdrs, raw)
        name = res.session or (res.data.get("name") if isinstance(res.data, dict) else None)
        if not isinstance(name, str) or not name:
            raise ReyaError("BAD_RESPONSE", "the service did not name the session it created")
        return AsyncSession(self, name, res)

    async def call(self, tool: str, args: Optional[Mapping[str, Any]] = None, *, timeout: Optional[float] = None) -> Result:
        """Call a tool by name with an argument object: the untyped escape hatch."""
        return await self._call(tool, dict(args or {}), timeout)

    def use_session(self, name: str) -> AsyncSession:
        return AsyncSession(self, proto.check_session(name))

    async def list_tools(self, *, timeout: Optional[float] = None) -> List[Dict[str, Any]]:
        tools = (await self._get("/v1/tools", timeout)).get("tools")
        return list(tools) if isinstance(tools, list) else []

    async def version(self, *, timeout: Optional[float] = None) -> Dict[str, Any]:
        return await self._get("/v1/version", timeout)

    async def whoami(self, *, timeout: Optional[float] = None) -> AuthInfo:
        """See :meth:`Client.whoami`."""
        return AuthInfo.from_json(await self._get("/v1/auth", timeout))

    async def stream_events(
        self,
        session: str,
        *,
        types: Types = None,
        tab: Optional[str] = None,
        since: Optional[int] = None,
        idle_timeout: Optional[float] = DEFAULT_IDLE_TIMEOUT,
    ) -> AsyncEventStream:
        """Stream a session's events live. See :meth:`Client.stream_events`."""
        path = proto.stream_path(session, types, tab, since)
        cid = await self.connect(timeout=idle_timeout)
        s = await self._t.stream(path, proto.headers(self._token, cid, body=False, accept="text/event-stream"), idle_timeout)
        if s.status != 200 or not s.headers.get("content-type", "").startswith("text/event-stream"):
            _raise_stream_status(s.status, s.headers, await s.read_all())
        return AsyncEventStream(s)


__all__ = [
    "AsyncClient",
    "AsyncEventStream",
    "AsyncSession",
    "Client",
    "Event",
    "EventStream",
    "Gap",
    "Session",
]
