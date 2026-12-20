"""A fake of the service's HTTP API for unit tests: scripted answers, recorded requests."""

from __future__ import annotations

import json
import os
import shutil
import socket
import socketserver
import ssl
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Callable, Dict, List, Optional, Tuple

TOKEN = "tok-UNIT-0123456789abcdef"
# An API key of the right form (rbk_, 16 hex, _, 43 base64url characters); the fake accepts both.
KEY = "rbk_0123456789abcdef_" + "KeySecretPartForUnitTests-0123456789abcdefg"
assert len(KEY) == 64


class Recorded:
    def __init__(self, method: str, path: str, headers: Dict[str, str], body: bytes) -> None:
        self.method = method
        self.path = path
        self.headers = headers
        self.body = body

    def json(self) -> Any:
        return json.loads(self.body) if self.body else None


# "unix" makes every FakeService without TLS listen on a Unix socket (see test_unix.py).
TRANSPORT = "tcp"


class _UnixHTTPServer(ThreadingHTTPServer):
    address_family = getattr(socket, "AF_UNIX", socket.AF_INET)

    def server_bind(self) -> None:
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = "localhost", 0

    def get_request(self) -> Any:
        conn, _ = super().get_request()
        return conn, ("unix", 0)  # the handler wants an address pair


Handler = Callable[["Exchange"], None]


class Exchange:
    """One request being answered."""

    def __init__(self, h: BaseHTTPRequestHandler, rec: Recorded) -> None:
        self.h = h
        self.req = rec

    def json(self, status: int, body: Any, headers: Optional[Dict[str, str]] = None, chunked: bool = False) -> None:
        data = (json.dumps(body) + "\n").encode()
        self.h.send_response(status)
        self.h.send_header("Content-Type", "application/json")
        self.h.send_header("X-RB-API", "1")
        for k, v in (headers or {}).items():
            self.h.send_header(k, v)
        if chunked:
            self.h.send_header("Transfer-Encoding", "chunked")
            self.h.end_headers()
            for i in range(0, len(data), 7):
                part = data[i : i + 7]
                self.h.wfile.write(b"%x\r\n%s\r\n" % (len(part), part))
            self.h.wfile.write(b"0\r\n\r\n")
        else:
            self.h.send_header("Content-Length", str(len(data)))
            self.h.end_headers()
            self.h.wfile.write(data)

    def raw(self, status: int, body: bytes, ctype: str) -> None:
        self.h.send_response(status)
        self.h.send_header("Content-Type", ctype)
        self.h.send_header("Content-Length", str(len(body)))
        self.h.end_headers()
        self.h.wfile.write(body)

    def sse_start(self) -> None:
        self.h.send_response(200)
        self.h.send_header("Content-Type", "text/event-stream")
        self.h.send_header("X-RB-API", "1")
        self.h.send_header("Transfer-Encoding", "chunked")
        self.h.end_headers()

    def sse(self, text: str) -> None:
        data = text.encode()
        self.h.wfile.write(b"%x\r\n%s\r\n" % (len(data), data))
        self.h.wfile.flush()

    def sse_end(self) -> None:
        self.h.wfile.write(b"0\r\n\r\n")
        self.h.wfile.flush()

    def wait_disconnect(self, limit: float) -> bool:
        """Block until the client closes the connection (True) or limit seconds pass."""
        sock = self.h.connection
        sock.settimeout(0.05)
        end = time.monotonic() + limit
        while time.monotonic() < end:
            try:
                if sock.recv(1) == b"":
                    return True
            except OSError as e:
                if "timed out" in str(e):
                    continue
                return True
        return False


def ok(**fields: Any) -> Dict[str, Any]:
    d: Dict[str, Any] = {"ok": True, "changed": False}
    d.update(fields)
    return d


def err(code: str, message: str, hint: str = "", **fields: Any) -> Dict[str, Any]:
    e = {"code": code, "message": message}
    if hint:
        e["hint"] = hint
    d: Dict[str, Any] = {"ok": False, "changed": False, "error": e}
    d.update(fields)
    return d


class FakeService:
    """Serves routes from a table of handlers keyed (method, path without query)."""

    def __init__(self, tls: Optional[ssl.SSLContext] = None) -> None:
        self.requests: List[Recorded] = []
        self.routes: Dict[Tuple[str, str], Handler] = {}
        self.disconnects: List[str] = []
        self.clients = 0
        self._lock = threading.Lock()
        fake = self

        class H(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a: Any) -> None:  # quiet
                pass

            def _serve(self) -> None:
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n) if n else b""
                rec = Recorded(self.command, self.path, {k.lower(): v for k, v in self.headers.items()}, body)
                with fake._lock:
                    fake.requests.append(rec)
                ex = Exchange(self, rec)
                if self.headers.get("Authorization") not in ("Bearer " + TOKEN, "Bearer " + KEY):
                    ex.json(401, err("UNAUTHORIZED", "a valid bearer token is required"), {"X-Reya-Error": "UNAUTHORIZED"})
                    return
                path = self.path.split("?", 1)[0]
                h = fake.routes.get((self.command, path))
                if h is None and self.command == "POST" and path == "/v1/clients":
                    h = fake._client
                if h is None:
                    ex.json(404, err("ROUTE_NOT_FOUND", "no route " + path))
                    return
                h(ex)
                self.close_connection = True

            do_GET = do_POST = do_DELETE = do_PUT = _serve

        self._dir = ""
        if TRANSPORT == "unix" and tls is None:
            # A short directory: a socket path must stay under ~100 bytes.
            self._dir = tempfile.mkdtemp(prefix="rbs-")
            self.server = _UnixHTTPServer(os.path.join(self._dir, "rb.sock"), H)  # type: ignore[arg-type]
        else:
            self.server = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.server.daemon_threads = True
        self.server.block_on_close = False
        self.server.handle_error = lambda *a: None  # type: ignore[method-assign] # quiet: tests check the client's side
        if tls is not None:
            # The handshake runs in the handler's thread, on its first read.
            self.server.socket = tls.wrap_socket(self.server.socket, server_side=True, do_handshake_on_connect=False)
        if self._dir:
            self.url = "unix://" + os.path.join(self._dir, "rb.sock")
        else:
            self.url = "%s://127.0.0.1:%d" % ("https" if tls else "http", self.server.server_address[1])
        self._thread = threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True)
        self._thread.start()

    def _client(self, ex: Exchange) -> None:
        with self._lock:
            self.clients += 1
            n = self.clients
        ex.json(200, ok(data={"client": "c_%d" % n, "owner": "api:x:1:%d" % n, "header": "X-Reya-Client", "idle_timeout_s": 900}))

    def route(self, method: str, path: str) -> Callable[[Handler], Handler]:
        def deco(h: Handler) -> Handler:
            self.routes[(method, path)] = h
            return h

        return deco

    def answer(self, method: str, path: str, status: int, body: Any, **kw: Any) -> None:
        self.routes[(method, path)] = lambda ex: ex.json(status, body, **kw)

    def echo(self, method: str, path: str) -> None:
        """Answer with a tool error whose message, hint and data repeat every header the request
        carried (as a careless service might), so a token that reached the wrong place shows."""

        def h(ex: Exchange) -> None:
            shown = "; ".join("%s=%s" % kv for kv in sorted(ex.req.headers.items()))
            ex.json(200, err("ECHO", "headers: " + shown, "hint " + shown, data={"headers": ex.req.headers}))

        self.routes[(method, path)] = h

    def calls(self, path: str) -> List[Recorded]:
        with self._lock:
            return [r for r in self.requests if r.path.split("?", 1)[0] == path]

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        if self._dir:
            shutil.rmtree(self._dir, ignore_errors=True)
