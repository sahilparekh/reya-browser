"""Remote use: API keys (sources, precedence, files, hygiene), HTTPS with a custom CA, the
remote-access error codes, Retry-After, GET /v1/auth, streams ended by a revoked key."""

from __future__ import annotations

import asyncio
import io
import logging
import os
import shutil
import socket
import ssl
import sys
import tempfile
import threading
import time
import traceback
import unittest
from typing import Any, Dict, List

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from fake_service import KEY, TOKEN, FakeService, err, ok  # noqa: E402
from tls_util import Certs, make_certs  # noqa: E402

from reya_browser import (  # noqa: E402
    AsyncClient,
    AuthInfo,
    Client,
    ReyaAuthError,
    ReyaConnectionError,
    ReyaError,
    ReyaForbiddenError,
    ReyaRateLimitError,
)
from reya_browser._config import resolve_credential  # noqa: E402

OTHER_KEY = "rbk_fedcba9876543210_" + "AnotherSecretPartForUnitTests-0123456789abc"


def shown(e: BaseException) -> str:
    return "".join(traceback.format_exception(type(e), e, e.__traceback__)) + repr(e) + str(vars(e))


class TempDir(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.mkdtemp(prefix="rbkey-")
        self.addCleanup(shutil.rmtree, self.dir, True)

    def write(self, name: str, text: str, mode: int = 0o600) -> str:
        p = os.path.join(self.dir, name)
        with open(p, "w") as f:
            f.write(text)
        os.chmod(p, mode)
        return p


class CredentialTest(TempDir):
    def test_sources_and_precedence(self) -> None:
        kf = self.write("k", KEY + "\n")
        okf = self.write("ok", OTHER_KEY)
        tf = self.write("t", TOKEN)
        env = {"REYA_BROWSER_KEY_FILE": okf, "REYA_BROWSER_KEY": KEY, "REYA_BROWSER_API_TOKEN": TOKEN, "REYA_BROWSER_HOME": self.dir}

        def got(**kw: Any) -> Any:
            c = resolve_credential(env=kw.pop("env", env), **kw)
            return c.kind, c.reveal()

        # Explicit arguments beat every environment variable.
        self.assertEqual(got(api_key=KEY), ("key", KEY))
        self.assertEqual(got(api_key_file=kf), ("key", KEY))
        self.assertEqual(got(token=TOKEN), ("token", TOKEN))
        self.assertEqual(got(token_file=tf), ("token", TOKEN))
        # Then the key file, the key, the token.
        self.assertEqual(got(), ("key", OTHER_KEY))
        self.assertEqual(got(env={k: v for k, v in env.items() if k != "REYA_BROWSER_KEY_FILE"}), ("key", KEY))
        self.assertEqual(got(env={"REYA_BROWSER_API_TOKEN": TOKEN}), ("token", TOKEN))
        with self.assertRaises(ReyaError) as cm:
            got(api_key=KEY, token=TOKEN)
        self.assertEqual(cm.exception.code, "INVALID_PARAMS")

    def test_bad_keys_are_refused_without_showing_them(self) -> None:
        bad = [KEY + "\nX-Injected: 1", KEY[:-1], "rbk_XYZ_" + KEY[21:], TOKEN, KEY.replace("rbk_", "rbx_"), KEY + "\x00"]
        for b in bad:
            for kw in ({"api_key": b}, {"env": {"REYA_BROWSER_KEY": b}}, {"api_key_file": self.write("b", b)}):
                env = kw.pop("env", {})  # type: ignore[arg-type]
                with self.assertRaises(ReyaAuthError, msg=repr(b)) as cm:
                    resolve_credential(env=env, **kw)  # type: ignore[arg-type]
                self.assertEqual(cm.exception.code, "UNAUTHORIZED")
                self.assertNotIn(KEY[21:40], shown(cm.exception))

    def test_key_files_are_held_to_the_token_file_rules(self) -> None:
        for mode in (0o640, 0o604, 0o644):
            p = self.write("open%o" % mode, KEY, mode)
            for kw in ({"api_key_file": p}, {"env": {"REYA_BROWSER_KEY_FILE": p}}):
                env = kw.pop("env", {})  # type: ignore[arg-type]
                with self.assertRaises(ReyaAuthError) as cm:
                    resolve_credential(env=env, **kw)  # type: ignore[arg-type]
                self.assertIn("open to other users", str(cm.exception))
                self.assertNotIn(KEY[21:], shown(cm.exception))
        link = os.path.join(self.dir, "link")
        os.symlink(self.write("real", KEY), link)
        with self.assertRaises(ReyaAuthError) as cm:
            resolve_credential(api_key_file=link, env={})
        self.assertIn("symbolic link", str(cm.exception))


class KeyHygieneTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def test_the_key_reaches_only_the_authorization_header(self) -> None:
        self.svc.echo("POST", "/v1/snapshot")
        buf = io.StringIO()
        h = logging.StreamHandler(buf)
        logger = logging.getLogger("reya_browser")
        logger.addHandler(h)
        logger.setLevel(logging.DEBUG)
        self.addCleanup(logger.removeHandler, h)
        seen: List[str] = []
        sync = Client(self.svc.url, api_key=KEY)
        asy = AsyncClient(self.svc.url, api_key=KEY)
        for o in (sync, asy, sync._token):
            seen += [repr(o), str(o)]
        self.assertEqual(sync.credential, "key")
        # The echo answer repeats the headers in its own error, by design: only where the key went
        # matters there. A refusal of the client's own making must not show it.
        for f in (lambda: sync.snapshot(), lambda: asyncio.run(asy.snapshot())):
            with self.assertRaises(ReyaError):
                f()
        self.svc.answer("POST", "/v1/click", 401, err("UNAUTHORIZED", "a valid bearer token is required"))
        for f in (lambda: sync.click(target="@e1"), lambda: asyncio.run(asy.click(target="@e1")),
                  lambda: sync.stream_events("s_1", types="x"), lambda: Client("http://127.0.0.1:9", api_key=KEY).version()):
            try:
                f()
            except ReyaError as e:
                seen.append(shown(e))
        self.assertEqual(len(seen), 6 + 4)
        seen.append(buf.getvalue())
        for s in seen:
            self.assertNotIn(KEY, s)
        for r in self.svc.requests:
            self.assertEqual([k for k, v in r.headers.items() if KEY in v], ["authorization"])

    def test_a_redirect_does_not_carry_the_key_elsewhere(self) -> None:
        other = FakeService()
        self.addCleanup(other.close)

        def redirect(ex: Any) -> None:
            ex.h.send_response(308)
            ex.h.send_header("Location", other.url + "/v1/auth")
            ex.h.send_header("Content-Length", "0")
            ex.h.end_headers()

        self.svc.routes[("GET", "/v1/auth")] = redirect
        with self.assertRaises(ReyaError) as cm:
            Client(self.svc.url, api_key=KEY).whoami()
        self.assertEqual(cm.exception.code, "BAD_RESPONSE")

        async def a() -> None:
            with self.assertRaises(ReyaError):
                await AsyncClient(self.svc.url, api_key=KEY).whoami()

        asyncio.run(a())
        self.assertEqual(other.requests, [])


class PlainHttpTest(unittest.TestCase):
    def test_a_key_is_not_sent_in_clear_to_another_host(self) -> None:
        for url in ("http://192.0.2.10:9333", "http://browser.example.com:9333"):
            with self.assertRaises(ReyaAuthError) as cm:
                Client(url, api_key=KEY)
            self.assertEqual(cm.exception.code, "TLS_REQUIRED")
            self.assertIn("dangerously_allow_insecure_http", cm.exception.hint)
            Client(url, api_key=KEY, dangerously_allow_insecure_http=True)  # accepted, nothing sent
        Client("https://browser.example.com:9333", api_key=KEY)
        Client("http://127.0.0.1:9333", api_key=KEY)


@unittest.skipUnless(shutil.which("openssl"), "no openssl command to make a test CA")
class TlsTest(unittest.TestCase):
    certs: Certs
    tmp = ""

    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.mkdtemp(prefix="rbtls-")
        cls.addClassCleanup(shutil.rmtree, cls.tmp, True)
        c = make_certs(cls.tmp)
        assert c is not None
        cls.certs = c

    def setUp(self) -> None:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.certs.cert, self.certs.key)
        self.svc = FakeService(tls=ctx)
        self.addCleanup(self.svc.close)
        self.svc.answer("GET", "/v1/version", 200, ok(data={"version": "dev", "api": 1}))

    def test_https_with_the_ca_passed_or_from_the_environment(self) -> None:
        self.assertTrue(self.svc.url.startswith("https://"))
        self.assertEqual(Client(self.svc.url, api_key=KEY, ca_file=self.certs.ca).version()["api"], 1)
        old = os.environ.get("REYA_BROWSER_CA_FILE")
        os.environ["REYA_BROWSER_CA_FILE"] = self.certs.ca
        try:
            self.assertEqual(Client(self.svc.url, api_key=KEY).version()["api"], 1)

            async def a() -> Dict[str, Any]:
                return await AsyncClient(self.svc.url, api_key=KEY).version()

            self.assertEqual(asyncio.run(a())["api"], 1)
        finally:
            if old is None:
                os.environ.pop("REYA_BROWSER_CA_FILE", None)
            else:
                os.environ["REYA_BROWSER_CA_FILE"] = old
        self.assertEqual(self.svc.requests[0].headers["authorization"], "Bearer " + KEY)

    def test_an_untrusted_certificate_is_refused_before_anything_is_sent(self) -> None:
        before = len(self.svc.requests)
        for ca in (None, self.certs.other_ca):
            with self.assertRaises(ReyaConnectionError) as cm:
                Client(self.svc.url, api_key=KEY, ca_file=ca, rate_limit_retries=0).version()
            self.assertEqual(cm.exception.code, "TLS_UNTRUSTED")
            self.assertIn("ca_file", cm.exception.hint)

            async def a() -> None:
                await AsyncClient(self.svc.url, api_key=KEY, ca_file=ca).version()

            with self.assertRaises(ReyaConnectionError) as cm2:
                asyncio.run(a())
            self.assertEqual(cm2.exception.code, "TLS_UNTRUSTED")
        self.assertEqual(len(self.svc.requests), before)

    def test_the_host_name_is_checked(self) -> None:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.certs.wrong_cert, self.certs.wrong_key)  # a trusted CA, another name
        svc = FakeService(tls=ctx)
        self.addCleanup(svc.close)
        with self.assertRaises(ReyaConnectionError) as cm:
            Client(svc.url, api_key=KEY, ca_file=self.certs.ca).version()
        self.assertEqual(cm.exception.code, "TLS_UNTRUSTED")
        self.assertEqual(svc.requests, [])

    def test_a_bad_ca_file_is_a_clear_error(self) -> None:
        p = os.path.join(self.tmp, "not-pem")
        with open(p, "w") as f:
            f.write("not a certificate")
        for ca in (p, os.path.join(self.tmp, "missing.pem")):
            with self.assertRaises(ReyaError) as cm:
                Client(self.svc.url, api_key=KEY, ca_file=ca)
            self.assertEqual(cm.exception.code, "INVALID_PARAMS")

    def test_plain_http_to_a_tls_listener_says_to_use_https(self) -> None:
        # What the service's TLS listener answers to a plain-HTTP request.
        srv = socket.socket()
        srv.bind(("127.0.0.1", 0))
        srv.listen(4)
        self.addCleanup(srv.close)

        def serve() -> None:
            for _ in range(2):
                try:
                    c, _a = srv.accept()
                except OSError:
                    return
                c.recv(65536)
                c.sendall(b"HTTP/1.0 400 Bad Request\r\n\r\nClient sent an HTTP request to an HTTPS server.\n")
                c.close()

        threading.Thread(target=serve, daemon=True).start()
        url = "http://127.0.0.1:%d" % srv.getsockname()[1]
        with self.assertRaises(ReyaError) as cm:
            Client(url, api_key=KEY, timeout=5).version()
        self.assertIn("https://", cm.exception.hint)

        async def a() -> None:
            await AsyncClient(url, api_key=KEY, timeout=5).version()

        with self.assertRaises(ReyaError) as cm2:
            asyncio.run(a())
        self.assertIn("https://", cm2.exception.hint)


class ErrorCodeTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def test_remote_access_codes_have_their_classes(self) -> None:
        cases = {
            "UNAUTHORIZED": (401, ReyaAuthError),
            "AUTH_LOCKED": (429, ReyaAuthError),
            "TLS_REQUIRED": (403, ReyaAuthError),
            "REMOTE_KEY_REQUIRED": (403, ReyaAuthError),
            "OPERATOR_LOCAL_ONLY": (403, ReyaAuthError),
            "RATE_LIMITED": (429, ReyaRateLimitError),
            "API_BUSY": (429, ReyaRateLimitError),
            "SESSION_LIMIT": (429, ReyaRateLimitError),
            "PROFILE_NOT_ALLOWED": (200, ReyaForbiddenError),
            "SECRET_NOT_ALLOWED": (200, ReyaForbiddenError),
        }
        for code, (status, cls) in cases.items():
            self.svc.answer("POST", "/v1/click", status, err(code, "refused: " + code, "the hint"),
                            headers={"Retry-After": "7"} if status == 429 else None)
            with self.assertRaises(cls, msg=code) as cm:
                Client(self.svc.url, api_key=KEY).click(target="@e1")
            self.assertEqual((cm.exception.code, cm.exception.hint), (code, "the hint"))
            self.assertEqual(cm.exception.retry_after, 7.0 if status == 429 else None)

    def test_a_tool_outside_the_keys_list_reports_the_services_error(self) -> None:
        self.svc.answer("POST", "/v1/click", 404, err("TOOL_NOT_FOUND", "no tool click", "Use the tools listed for this key."))
        with self.assertRaises(ReyaError) as cm:
            Client(self.svc.url, api_key=KEY).click(target="@e1")
        self.assertEqual((cm.exception.code, cm.exception.status), ("TOOL_NOT_FOUND", 404))
        self.assertEqual(len(self.svc.calls("/v1/click")), 1)


class RetryAfterTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def limited_then_ok(self, path: str, refusals: int, code: str = "RATE_LIMITED", after: str = "0", method: str = "POST") -> None:
        n = {"i": 0}

        def h(ex: Any) -> None:
            n["i"] += 1
            if n["i"] <= refusals:
                ex.json(429, err(code, "slow down", data={"retry_after_s": int(after)}), headers={"Retry-After": after})
            else:
                ex.json(200, ok(data={"n": n["i"], "client": "c_9", "version": "x", "api": 1}))

        self.svc.routes[(method, path)] = h

    def both(self, f: Any, af: Any, **kw: Any) -> List[Any]:
        out: List[Any] = []
        for run in ("sync", "async"):
            try:
                if run == "sync":
                    out.append(f(Client(self.svc.url, api_key=KEY, **kw)))
                else:
                    out.append(asyncio.run(af(AsyncClient(self.svc.url, api_key=KEY, **kw))))
            except ReyaError as e:
                out.append(e)
        return out

    def test_safe_calls_are_repeated_after_retry_after(self) -> None:
        for path, call, acall in (
            ("/v1/snapshot", lambda c: c.snapshot(), lambda c: c.snapshot()),
            ("/v1/read", lambda c: c.read(), lambda c: c.read()),
        ):
            self.svc.requests.clear()
            self.limited_then_ok(path, 2)
            res = self.both(lambda c: call(c), lambda c: acall(c))
            self.assertTrue(all(getattr(r, "ok", False) for r in res), res)
        self.limited_then_ok("/v1/version", 1, method="GET")
        self.assertEqual([r["api"] for r in self.both(lambda c: c.version(), lambda c: c.version())], [1, 1])

    def test_retry_after_is_waited_for(self) -> None:
        self.limited_then_ok("/v1/snapshot", 1, after="1")
        t0 = time.monotonic()
        self.assertTrue(Client(self.svc.url, api_key=KEY).snapshot().ok)
        self.assertGreaterEqual(time.monotonic() - t0, 0.9)

    def test_what_is_not_repeated(self) -> None:
        # A call that changes the page.
        self.limited_then_ok("/v1/click", 99)
        for r in self.both(lambda c: c.click(target="@e1"), lambda c: c.click(target="@e1")):
            self.assertIsInstance(r, ReyaRateLimitError)
            self.assertEqual(r.code, "RATE_LIMITED")
        self.assertEqual(len(self.svc.calls("/v1/click")), 2)
        # Retries turned off; more refusals than retries; a wait longer than allowed.
        for kw, refusals, after, calls in (({"rate_limit_retries": 0}, 1, "0", 1), ({}, 5, "0", 3),
                                           ({"max_retry_wait": 2}, 1, "30", 1)):
            self.svc.requests.clear()
            self.limited_then_ok("/v1/snapshot", refusals, after=after)
            with self.assertRaises(ReyaRateLimitError):
                Client(self.svc.url, api_key=KEY, **kw).snapshot()
            self.assertEqual(len(self.svc.calls("/v1/snapshot")), calls, kw)
        # Never: a locked address, a refused credential, a full service.
        for code in ("AUTH_LOCKED", "UNAUTHORIZED", "API_BUSY", "SESSION_LIMIT"):
            self.svc.requests.clear()
            self.limited_then_ok("/v1/snapshot", 1, code=code)
            with self.assertRaises(ReyaError) as cm:
                Client(self.svc.url, api_key=KEY).snapshot()
            self.assertEqual(cm.exception.code, code)
            self.assertEqual(len(self.svc.calls("/v1/snapshot")), 1, code)

    def test_a_timeout_bounds_the_retries(self) -> None:
        self.limited_then_ok("/v1/snapshot", 1, after="3")
        t0 = time.monotonic()
        with self.assertRaises(ReyaRateLimitError):
            Client(self.svc.url, api_key=KEY, timeout=1).snapshot()
        self.assertLess(time.monotonic() - t0, 1.0)


class WhoamiTest(unittest.TestCase):
    def test_key_description(self) -> None:
        svc = FakeService()
        self.addCleanup(svc.close)
        svc.answer("GET", "/v1/auth", 200, ok(data={
            "credential": "key", "remote": True, "tls": True,
            "key": {"id": "0123456789abcdef", "name": "ci", "role": "agent", "status": "active",
                    "created": "2026-12-01T00:00:00Z", "expires": "2027-03-01T00:00:00Z", "generation": 2,
                    "restrict": {"tools": ["open", "snapshot"], "profiles": ["*"], "secrets": ["ACME_PASS"],
                                 "rate_per_min": 60, "max_sessions": 2, "cidrs": ["10.0.0.0/8"]}}}))
        info = Client(svc.url, api_key=KEY).whoami()
        self.assertIsInstance(info, AuthInfo)
        assert info.key is not None
        self.assertEqual((info.credential, info.remote, info.tls), ("key", True, True))
        self.assertEqual((info.key.id, info.key.name, info.key.generation, info.key.expires, info.key.revoked),
                         ("0123456789abcdef", "ci", 2, "2027-03-01T00:00:00Z", None))
        r = info.key.restrict
        self.assertEqual((r.tools, r.profiles, r.secrets, r.rate_per_min, r.max_sessions, r.max_streams, r.cidrs),
                         (["open", "snapshot"], ["*"], ["ACME_PASS"], 60, 2, 0, ["10.0.0.0/8"]))
        svc.answer("GET", "/v1/auth", 200, ok(data={"credential": "agent_token", "remote": False, "tls": False}))
        self.assertIsNone(Client(svc.url, token=TOKEN).whoami().key)


class KeyGoneStreamTest(unittest.TestCase):
    def test_a_stream_ended_by_a_revoked_key_raises(self) -> None:
        svc = FakeService()
        self.addCleanup(svc.close)

        def stream(reason: str) -> Any:
            def h(ex: Any) -> None:
                ex.sse_start()
                ex.sse('id: 1\ndata: {"seq":1,"session":"s_1","type":"tab.opened","ts":"t"}\n\n')
                ex.sse('event: end\ndata: {"reason":"%s"}\n\n' % reason)
                ex.sse_end()
            return h

        svc.routes[("GET", "/v1/sessions/s_1/events")] = stream("key no longer valid")
        st = Client(svc.url, api_key=KEY).stream_events("s_1")
        items: List[Any] = []
        with self.assertRaises(ReyaAuthError) as cm:
            for it in st:
                items.append(it)
        self.assertEqual((len(items), cm.exception.code, st.end_reason), (1, "UNAUTHORIZED", "key no longer valid"))
        self.assertIn("does not reconnect", cm.exception.hint)
        self.assertEqual(len(svc.calls("/v1/sessions/s_1/events")), 1)  # no reconnect

        async def a() -> None:
            st = await AsyncClient(svc.url, api_key=KEY).stream_events("s_1")
            with self.assertRaises(ReyaAuthError):
                async for _ in st:
                    pass

        asyncio.run(a())
        svc.routes[("GET", "/v1/sessions/s_1/events")] = stream("session closed")
        st = Client(svc.url, api_key=KEY).stream_events("s_1")
        self.assertEqual(len(list(st)), 1)
        self.assertEqual(st.end_reason, "session closed")


if __name__ == "__main__":
    unittest.main()
