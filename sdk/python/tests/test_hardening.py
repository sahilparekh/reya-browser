"""Hardening: tokens and ids that could inject headers, paths that could change route, answers
that could exhaust memory, redirects, plain HTTP to other hosts. Sync and async alike."""

from __future__ import annotations

import asyncio
import io
import json
import logging
import os
import shutil
import socket
import sys
import tempfile
import threading
import traceback
import unittest
from typing import Any, Awaitable, Callable, Dict, List

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from fake_service import TOKEN, FakeService, ok  # noqa: E402

from reya_browser import AsyncClient, Client, ReyaError  # noqa: E402
from reya_browser._config import read_token_file, resolve_token, resolve_url  # noqa: E402
from reya_browser._protocol import check_session, check_tool_name  # noqa: E402

SECRET = "tok-HIDDEN-0123456789"
BAD_TOKENS = [SECRET + "\nX-Injected: 1", SECRET + "\r\nX: 1", "x\x00" + SECRET, SECRET + " more", SECRET + "é", "\x7f" + SECRET]


def shown(e: BaseException) -> str:
    return "".join(traceback.format_exception(type(e), e, e.__traceback__)) + repr(e) + str(vars(e))


class TokenEntryTest(unittest.TestCase):
    """A token with whitespace or a control character is refused on every path it can enter by,
    and the refusal never shows it; nothing is sent."""

    def setUp(self) -> None:
        self.dir = tempfile.mkdtemp(prefix="rbtok-")
        self.addCleanup(shutil.rmtree, self.dir, True)
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def write(self, name: str, text: str) -> str:
        p = os.path.join(self.dir, name)
        with open(p, "w", newline="") as f:
            f.write(text)
        os.chmod(p, 0o600)
        return p

    def test_every_entry_path(self) -> None:
        for i, bad in enumerate(BAD_TOKENS):
            path = self.write("t%d" % i, bad)
            entries: Dict[str, Callable[[], Any]] = {
                "argument": lambda: resolve_token(bad, None, {}),
                "env": lambda: resolve_token(None, None, {"REYA_BROWSER_API_TOKEN": bad}),
                "file": lambda: resolve_token(None, path, {}),
                "sync client": lambda: Client(self.svc.url, token=bad).version(),
                "async client": lambda: asyncio.run(AsyncClient(self.svc.url, token=bad).version()),
            }
            for where, f in entries.items():
                with self.assertRaises(ReyaError, msg=f"{where} {bad!r}") as cm:
                    f()
                self.assertNotIn(SECRET, shown(cm.exception), where)
                self.assertEqual(cm.exception.code, "UNAUTHORIZED")
        self.assertEqual(self.svc.requests, [])

    def test_surrounding_whitespace_is_trimmed(self) -> None:
        self.assertEqual(resolve_token("  " + SECRET + "\n", None, {}).reveal(), SECRET)
        self.assertEqual(read_token_file(self.write("ok", SECRET + "\n")), SECRET)


class TokenFileTest(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.mkdtemp(prefix="rbtok-")
        self.addCleanup(shutil.rmtree, self.dir, True)

    @unittest.skipUnless(hasattr(os, "mkfifo"), "no FIFOs here")
    def test_a_fifo_is_refused_without_blocking(self) -> None:
        p = os.path.join(self.dir, "fifo")
        os.mkfifo(p, 0o600)
        done: List[BaseException] = []
        t = threading.Thread(target=lambda: self._read(p, done), daemon=True)
        t.start()
        t.join(5)
        self.assertFalse(t.is_alive(), "reading a FIFO blocked")
        self.assertIn("not a regular file", str(done[0]))

    def _read(self, p: str, out: List[BaseException]) -> None:
        try:
            read_token_file(p)
        except BaseException as e:  # noqa: BLE001
            out.append(e)

    def test_a_large_file_is_refused(self) -> None:
        p = os.path.join(self.dir, "big")
        with open(p, "wb") as f:
            f.truncate(64 << 20)
        os.chmod(p, 0o600)
        with self.assertRaises(ReyaError) as cm:
            read_token_file(p)
        self.assertIn("too large", str(cm.exception))

    def test_a_symbolic_link_is_refused(self) -> None:
        target = os.path.join(self.dir, "real")
        with open(target, "w") as f:
            f.write(SECRET)
        os.chmod(target, 0o600)
        link = os.path.join(self.dir, "link")
        os.symlink(target, link)
        with self.assertRaises(ReyaError) as cm:
            read_token_file(link)
        self.assertIn("symbolic link", str(cm.exception))
        self.assertNotIn(SECRET, shown(cm.exception))


class UrlTest(unittest.TestCase):
    def test_plain_http_only_to_loopback(self) -> None:
        for url in ["http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1", "http://127.1.2.3:1", "https://example.com"]:
            resolve_url(url, {})
        for url in ["http://example.com:9333", "http://10.0.0.5:9333", "http://[2001:db8::1]:1"]:
            with self.assertRaises(ReyaError, msg=url) as cm:
                resolve_url(url, {})
            self.assertIn("dangerously_allow_insecure_http", cm.exception.hint)
            self.assertEqual(cm.exception.code, "TLS_REQUIRED")
            self.assertEqual(resolve_url(url, {}, dangerously_allow_insecure_http=True), url)
        with self.assertRaises(ReyaError):
            Client("http://10.0.0.5:9333", token=TOKEN)
        Client("http://10.0.0.5:9333", token=TOKEN, dangerously_allow_insecure_http=True)

    def test_recorded_address_is_loopback_only(self) -> None:
        d = tempfile.mkdtemp(prefix="rburl-")
        self.addCleanup(shutil.rmtree, d, True)
        os.mkdir(os.path.join(d, "run"))
        with open(os.path.join(d, "run", "daemon.json"), "w") as f:
            json.dump({"http": "192.168.1.9:4000"}, f)
        env = {"REYA_BROWSER_HOME": d}
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:9333")
        self.assertEqual(resolve_url(None, env, dangerously_allow_insecure_http=True), "http://192.168.1.9:4000")

    def test_bad_urls_are_config_errors_without_echo(self) -> None:
        for url in ["http://127.0.0.1:99999", "http://127.0.0.1:port", "http://127.0.0.1:1/\nX: " + SECRET, "http://127.0.0.1:1 " + SECRET]:
            with self.assertRaises(ReyaError, msg=url) as cm:
                resolve_url(url, {})
            self.assertEqual(cm.exception.code, "INVALID_PARAMS")
            self.assertNotIn(SECRET, str(cm.exception))


class NamesTest(unittest.TestCase):
    def test_sessions_that_could_change_the_route_are_refused(self) -> None:
        for bad in ["", ".", "..", "a/b", "a\n", "-a", "x" * 65, "a b", "%2e%2e"]:
            with self.assertRaises(ReyaError, msg=repr(bad)):
                check_session(bad)
        for good in ["s_abcdef", "gh", "checkout-2", "A_1"]:
            self.assertEqual(check_session(good), good)

    def test_call_takes_only_known_tools(self) -> None:
        self.assertEqual(check_tool_name("open"), "open")
        for bad in ["open\n", "clients", "opens", "admin", "OPEN"]:
            with self.assertRaises(ReyaError) as cm:
                check_tool_name(bad)
            self.assertNotIn(bad.strip() or "x", cm.exception.message.replace("tool", "").replace("open or click", ""))


def run_both(test: unittest.TestCase, svc: FakeService, body: Callable[[Any], Any], abody: Callable[[Any], Awaitable[Any]]) -> List[BaseException]:
    """Run the same scenario with the sync and the async client; return what each raised."""
    out: List[BaseException] = []
    try:
        body(Client(svc.url, token=TOKEN, timeout=5))
    except BaseException as e:  # noqa: BLE001
        out.append(e)

    async def a() -> None:
        try:
            await abody(AsyncClient(svc.url, token=TOKEN, timeout=5))
        except BaseException as e:  # noqa: BLE001
            out.append(e)

    asyncio.run(a())
    test.assertEqual(len(out), 2, out)
    return out


class AnswerTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def test_redirects_are_not_followed(self) -> None:
        other = FakeService()
        self.addCleanup(other.close)

        def redirect(ex: Any) -> None:
            ex.h.send_response(307)
            ex.h.send_header("Location", other.url + "/v1/snapshot")
            ex.h.send_header("Content-Length", "0")
            ex.h.end_headers()

        self.svc.routes[("POST", "/v1/snapshot")] = redirect
        errs = run_both(self, self.svc, lambda c: c.snapshot(), lambda c: c.snapshot())
        for e in errs:
            self.assertIsInstance(e, ReyaError)
            self.assertEqual(e.code, "BAD_RESPONSE")  # type: ignore[attr-defined]
        self.assertEqual(other.requests, [])

    def test_a_client_id_that_could_inject_headers_is_refused(self) -> None:
        self.svc.answer("POST", "/v1/clients", 200, ok(data={"client": "c_1\r\nX-Injected: 1"}))
        errs = run_both(self, self.svc, lambda c: c.snapshot(), lambda c: c.snapshot())
        for e in errs:
            self.assertEqual(getattr(e, "code", None), "BAD_RESPONSE")
        self.assertEqual(self.svc.calls("/v1/snapshot"), [])

    def test_the_token_reaches_only_the_authorization_header(self) -> None:
        self.svc.echo("POST", "/v1/snapshot")
        buf = io.StringIO()
        h = logging.StreamHandler(buf)
        logger = logging.getLogger("reya_browser")
        logger.addHandler(h)
        logger.setLevel(logging.DEBUG)
        self.addCleanup(logger.removeHandler, h)
        errs = run_both(self, self.svc, lambda c: c.snapshot(), lambda c: c.snapshot())
        for e in errs:
            self.assertEqual(getattr(e, "code", None), "ECHO")
        for r in self.svc.requests:
            self.assertEqual([k for k, v in r.headers.items() if TOKEN in v], ["authorization"])
            self.assertNotIn("x-injected", r.headers)
        self.assertNotIn(TOKEN, buf.getvalue())
        sync = Client(self.svc.url, token=TOKEN)
        asy = AsyncClient(self.svc.url, token=TOKEN)
        for o in (sync, asy, sync._token, asy._token):
            self.assertNotIn(TOKEN, repr(o) + str(o) + str(vars(o) if hasattr(o, "__dict__") else ""))


class RawAnswerTest(unittest.TestCase):
    """Answers no service sends, from a raw socket server."""

    def serve(self, answer: bytes) -> str:
        srv = socket.socket()
        srv.bind(("127.0.0.1", 0))
        srv.listen(8)
        self.addCleanup(srv.close)

        def loop() -> None:
            while True:
                try:
                    c, _ = srv.accept()
                except OSError:
                    return
                try:
                    c.settimeout(2)
                    data = b""
                    while b"\r\n\r\n" not in data:
                        part = c.recv(65536)
                        if not part:
                            break
                        data += part
                    c.sendall(answer)
                    c.shutdown(socket.SHUT_WR)
                    c.recv(1)
                except OSError:
                    pass
                finally:
                    c.close()

        threading.Thread(target=loop, daemon=True).start()
        return "http://127.0.0.1:%d" % srv.getsockname()[1]

    def both(self, url: str) -> List[BaseException]:
        out: List[BaseException] = []
        try:
            Client(url, token=TOKEN, timeout=5).version()
        except BaseException as e:  # noqa: BLE001
            out.append(e)

        async def a() -> None:
            try:
                await AsyncClient(url, token=TOKEN, timeout=5).version()
            except BaseException as e:  # noqa: BLE001
                out.append(e)

        asyncio.run(a())
        return out

    def test_bad_chunks(self) -> None:
        head = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"
        for body in [b"\r\n{}\r\n0\r\n\r\n", b"fffffffffff\r\n", b"-5\r\n", b"zz\r\n"]:
            async def a(url: str) -> BaseException:
                try:
                    await AsyncClient(url, token=TOKEN, timeout=5).version()
                except BaseException as e:  # noqa: BLE001
                    return e
                raise AssertionError("no error")

            e = asyncio.run(a(self.serve(head + body)))
            self.assertIsInstance(e, ReyaError, body)
            self.assertEqual(getattr(e, "code", ""), "BAD_RESPONSE", body)

    def test_endless_informational_answers(self) -> None:
        url = self.serve(b"HTTP/1.1 100 Continue\r\n\r\n" * 50)
        errs = self.both(url)
        self.assertEqual(len(errs), 2)
        for e in errs:
            self.assertIsInstance(e, ReyaError)

    def test_an_over_long_stream_line_is_an_error(self) -> None:
        long_line = b"data: " + b"x" * ((1 << 20) + 10) + b"\n\n"
        body = b"%x\r\n%s\r\n0\r\n\r\n" % (len(long_line), long_line)
        url = self.serve(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n" + body)
        out: List[BaseException] = []
        try:
            # The handshake gets the same answer, which is not an envelope: give a client id by hand.
            c = Client(url, token=TOKEN, timeout=5)
            c._client_id = "c_1"
            list(c.stream_events("s_1"))
        except BaseException as e:  # noqa: BLE001
            out.append(e)

        async def a() -> None:
            c = AsyncClient(url, token=TOKEN, timeout=5)
            c._client_id = "c_1"
            try:
                async for _ in await c.stream_events("s_1"):
                    pass
            except BaseException as e:  # noqa: BLE001
                out.append(e)

        asyncio.run(a())
        self.assertEqual([getattr(e, "code", repr(e)) for e in out], ["BAD_RESPONSE", "BAD_RESPONSE"])


if __name__ == "__main__":
    unittest.main()
