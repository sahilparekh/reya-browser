"""The synchronous transport: http.client, one connection per request."""

from __future__ import annotations

import http.client
import logging
import socket
import ssl
import threading
import time
from typing import Callable, Dict, Iterator, Optional, Tuple

from ._cancel import CancelToken
from ._config import socket_path, split_url
from .errors import BAD_RESPONSE, TLS_UNTRUSTED, ReyaCancelledError, ReyaConnectionError, ReyaError, ReyaTimeoutError

log = logging.getLogger("reya_browser")

MAX_BODY = 256 << 20
MAX_LINE = 1 << 20

Answer = Tuple[int, Dict[str, str], bytes]


class _Abort:
    """Closes a connection's socket from another thread, remembering why."""

    def __init__(self, conn: http.client.HTTPConnection) -> None:
        self._conn = conn
        self.reason = ""

    def __call__(self, reason: str = "cancel") -> None:
        if not self.reason:
            self.reason = reason
        sock = self._conn.sock
        if sock is not None:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass


class UnixConnection(http.client.HTTPConnection):
    """HTTP over a Unix socket. The Host header is "localhost": the service ignores it there."""

    def __init__(self, path: str, timeout: Optional[float]) -> None:
        super().__init__("localhost", timeout=timeout)
        self._path = path

    def connect(self) -> None:
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            s.settimeout(self.timeout)
            s.connect(self._path)
        except BaseException:
            s.close()
            raise
        self.sock = s


def unreachable(url: str, reason: str) -> ReyaConnectionError:
    """The error for a service that cannot be connected to."""
    if socket_path(url) is not None:
        hint = "Is it running, as this user? Start it with `reya-browser start`, or pass base_url= (the socket is server.socket)."
    else:
        hint = "Is it running? Start it with `reya-browser start`, or pass base_url=."
    return ReyaConnectionError("SERVICE_UNAVAILABLE", f"cannot reach the service at {url} ({reason})", hint)


def tls_failure(e: BaseException, url: str) -> Optional[ReyaConnectionError]:
    """The error for a failed TLS handshake, or None when e is not one."""
    if isinstance(e, ssl.SSLCertVerificationError):
        return ReyaConnectionError(
            TLS_UNTRUSTED,
            f"the TLS certificate of {url} could not be verified ({e.verify_message or 'untrusted'})",
            "Pass ca_file= (or set REYA_BROWSER_CA_FILE) with the certificate authority that signed it, "
            "and use the host name the certificate names.",
        )
    if isinstance(e, ssl.SSLError):
        return ReyaConnectionError(
            "SERVICE_UNAVAILABLE",
            f"the TLS handshake with {url} failed ({e.reason or type(e).__name__})",
            "Check that the service listens with TLS at this address (or use http:// on this machine).",
        )
    return None


class SyncTransport:
    def __init__(self, url: str, connect_timeout: float, tls: Optional[ssl.SSLContext] = None) -> None:
        self.url = url
        self._scheme, self._host, self._port, self._prefix = split_url(url)
        self._connect_timeout = connect_timeout
        self._tls = tls
        self._unix = socket_path(url)

    def _connection(self, timeout: Optional[float]) -> http.client.HTTPConnection:
        t = self._connect_timeout if timeout is None else min(timeout, self._connect_timeout)
        if self._unix is not None:
            return UnixConnection(self._unix, t)
        if self._scheme == "https":
            return http.client.HTTPSConnection(self._host, self._port, timeout=t, context=self._tls or ssl.create_default_context())
        return http.client.HTTPConnection(self._host, self._port, timeout=t)

    def _open(
        self,
        method: str,
        path: str,
        body: Optional[bytes],
        hdrs: Callable[[], Dict[str, str]],
        timeout: Optional[float],
        cancel: Optional[CancelToken],
        read_timeout: Optional[float],
    ) -> Tuple[http.client.HTTPConnection, http.client.HTTPResponse, _Abort, Callable[[], None]]:
        """Send a request and read the answer's head. The caller must call the returned cleanup."""
        if cancel is not None and cancel.cancelled:
            raise ReyaCancelledError("CANCELLED", "the call was cancelled before it was sent")
        conn = self._connection(timeout)
        abort = _Abort(conn)
        timer: Optional[threading.Timer] = None
        unregister: Callable[[], None] = lambda: None

        def cleanup() -> None:
            if timer is not None:
                timer.cancel()
            unregister()
            conn.close()

        try:
            # The call's timeout and cancel token cover connecting too.
            if cancel is not None:
                unregister = cancel._register(abort)
            if timeout is not None:
                timer = threading.Timer(timeout, abort, args=("timeout",))
                timer.daemon = True
                timer.start()
            try:
                conn.connect()
            except OSError as e:
                if not abort.reason and isinstance(e, socket.timeout) and timeout is not None and timeout <= self._connect_timeout:
                    abort("timeout")  # the call's own timeout ran out while connecting
                if abort.reason:
                    raise
                tls_err = tls_failure(e, self.url)
                if tls_err is not None:
                    raise tls_err from None
                raise unreachable(self.url, e.strerror or type(e).__name__) from None
            if abort.reason:
                raise OSError("abandoned while connecting")
            if conn.sock is not None:
                conn.sock.settimeout(read_timeout)
            conn.request(method, self._prefix + path, body=body, headers=hdrs())
            resp = conn.getresponse()
            return conn, resp, abort, cleanup
        except BaseException as e:
            cleanup()
            err = self._failure(e, abort, timeout)
        # Raised outside the handler, so the original exception (whose text may quote a header
        # value) is neither chained nor kept as the context.
        raise err

    def _failure(self, e: BaseException, abort: _Abort, timeout: Optional[float]) -> BaseException:
        if isinstance(e, ReyaError):
            return e
        if abort.reason == "timeout":
            return ReyaTimeoutError(
                "TIMEOUT",
                f"no answer within {timeout:g}s; the call was abandoned",
                "Pass a larger timeout=, or split the work into shorter calls.",
            )
        if abort.reason == "cancel":
            return ReyaCancelledError("CANCELLED", "the call was cancelled")
        if isinstance(e, socket.timeout):
            return ReyaTimeoutError("TIMEOUT", "the service sent nothing for too long", "Retry, or raise the timeout.")
        if isinstance(e, (OSError, http.client.HTTPException)):
            return ReyaConnectionError(
                "SERVICE_UNAVAILABLE",
                f"the connection to the service broke ({type(e).__name__})",
                "Check that the service is still running.",
            )
        if isinstance(e, (ValueError, UnicodeError)):
            # http.client refuses a header or path it cannot send, quoting it: not repeated here.
            return ReyaError("INVALID_PARAMS", "the request could not be sent: a header or the path holds a character HTTP does not allow")
        return e

    def _read_body(self, resp: http.client.HTTPResponse) -> bytes:
        data = resp.read(MAX_BODY + 1)
        if len(data) > MAX_BODY:
            raise ReyaError(BAD_RESPONSE, "the answer is larger than this client accepts")
        return data

    def request(
        self,
        method: str,
        path: str,
        body: Optional[bytes],
        hdrs: Callable[[], Dict[str, str]],
        timeout: Optional[float],
        cancel: Optional[CancelToken],
    ) -> Answer:
        start = time.monotonic()
        conn, resp, abort, cleanup = self._open(method, path, body, hdrs, timeout, cancel, None)
        err: Optional[BaseException] = None
        try:
            data = self._read_body(resp)
            status = resp.status
            out = {k.lower(): v for k, v in resp.getheaders()}
        except BaseException as e:
            err = self._failure(e, abort, timeout)
        finally:
            cleanup()
        if err is not None:
            raise err
        if abort.reason == "cancel":
            raise ReyaCancelledError("CANCELLED", "the call was cancelled")
        log.debug("%s %s -> %d in %.0f ms", method, path.split("?", 1)[0], status, (time.monotonic() - start) * 1000)
        return status, out, data

    def stream(
        self,
        path: str,
        hdrs: Callable[[], Dict[str, str]],
        idle_timeout: Optional[float],
        cancel: Optional[CancelToken],
    ) -> "SyncStream":
        conn, resp, abort, cleanup = self._open("GET", path, None, hdrs, None, cancel, idle_timeout)
        log.debug("GET %s -> %d (stream)", path.split("?", 1)[0], resp.status)
        return SyncStream(resp, abort, cleanup, self)


class SyncStream:
    """The lines of a streamed answer; close() ends it."""

    def __init__(self, resp: http.client.HTTPResponse, abort: _Abort, cleanup: Callable[[], None], t: SyncTransport) -> None:
        self.status = resp.status
        self.headers = {k.lower(): v for k, v in resp.getheaders()}
        self._resp = resp
        self._abort = abort
        self._cleanup = cleanup
        self._t = t
        self._closed = False

    def read_all(self) -> bytes:
        try:
            return self._t._read_body(self._resp)
        except BaseException as e:
            raise self._t._failure(e, self._abort, None) from None
        finally:
            self.close()

    def lines(self) -> Iterator[str]:
        try:
            while True:
                try:
                    raw = self._resp.readline(MAX_LINE + 1)
                except BaseException as e:
                    if self._closed and not self._abort.reason:
                        return
                    raise self._t._failure(e, self._abort, None) from None
                if not raw:
                    if self._abort.reason == "cancel":
                        raise ReyaCancelledError("CANCELLED", "the stream was cancelled")
                    return
                if len(raw) > MAX_LINE:
                    raise ReyaError(BAD_RESPONSE, "an event stream line is too long")
                yield raw.decode("utf-8", errors="replace").rstrip("\r\n")
        finally:
            self.close()

    def close(self) -> None:
        if not self._closed:
            self._closed = True
            self._cleanup()
