"""Review tests: each documents a defect found in an independent review, now fixed; they guard
against it coming back."""

from __future__ import annotations

import asyncio
import os
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import unittest
from typing import Any, List, Optional

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from fake_service import TOKEN, FakeService, ok  # noqa: E402
from reya_browser import AsyncClient, Client, ReyaError, ReyaTimeoutError, secret_ref  # noqa: E402
from reya_browser._protocol import check_tool_name, stream_path  # noqa: E402



class ReviewTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def test_sync_token_with_control_character_does_not_leak_in_exception(self) -> None:
        secret = "tok-LEAKME-0123456789"
        caught: Optional[BaseException] = None
        try:
            # Refused where the token enters (the constructor) or at the first call: either way
            # the error must not show it.
            Client(self.svc.url, token=secret + "\nX-Injected: 1").version()
        except BaseException as e:  # noqa: BLE001
            caught = e
        self.assertIsNotNone(caught)
        assert caught is not None
        shown = "".join(traceback.format_exception(type(caught), caught, caught.__traceback__))
        self.assertNotIn(secret, shown + repr(caught) + str(caught))

    def test_async_client_refuses_header_injection_through_the_token(self) -> None:
        async def run() -> None:
            try:
                await AsyncClient(self.svc.url, token=TOKEN + "\r\nX-Injected: 1").version()
            except ReyaError:
                pass

        asyncio.run(run())
        injected = [r for r in self.svc.requests if "x-injected" in r.headers]
        self.assertEqual(injected, [], "a header the caller did not intend reached the service")

    def test_tool_name_with_trailing_newline_is_refused(self) -> None:
        with self.assertRaises(ReyaError):
            check_tool_name("open\n")

    def test_secret_ref_with_trailing_newline_is_refused(self) -> None:
        with self.assertRaises(ReyaError):
            secret_ref("ACME_PASS\n")

    def _slow_handshake(self) -> None:
        def slow(ex: Any) -> None:
            time.sleep(4)
            ex.json(200, ok(data={"client": "c_1"}))

        self.svc.routes[("POST", "/v1/clients")] = slow

    def test_sync_default_timeout_covers_the_first_calls_handshake(self) -> None:
        self._slow_handshake()
        out: List[BaseException] = []

        def go() -> None:
            try:
                Client(self.svc.url, token=TOKEN, timeout=0.3).snapshot()
            except BaseException as e:  # noqa: BLE001
                out.append(e)

        t = threading.Thread(target=go, daemon=True)
        t.start()
        t.join(2.5)
        self.assertFalse(t.is_alive(), "timeout= did not bound the handshake the first call makes")
        self.assertTrue(out and isinstance(out[0], ReyaTimeoutError), repr(out))

    def test_async_default_timeout_covers_the_first_calls_handshake(self) -> None:
        self._slow_handshake()

        async def run() -> None:
            rb = AsyncClient(self.svc.url, token=TOKEN, timeout=0.3)
            with self.assertRaises(ReyaTimeoutError):
                await asyncio.wait_for(rb.snapshot(), 2.5)

        try:
            asyncio.run(run())
        except asyncio.TimeoutError:
            self.fail("timeout= did not bound the handshake the first call makes")

    def test_async_endless_informational_answers_fail_as_a_reya_error(self) -> None:
        async def handle(r: asyncio.StreamReader, w: asyncio.StreamWriter) -> None:
            await r.readuntil(b"\r\n\r\n")
            w.write(b"HTTP/1.1 100 Continue\r\n\r\n" * 3000)
            await w.drain()
            w.close()

        async def run() -> None:
            srv = await asyncio.start_server(handle, "127.0.0.1", 0)
            port = srv.sockets[0].getsockname()[1]
            try:
                await AsyncClient("http://127.0.0.1:%d" % port, token=TOKEN).version()
            except ReyaError:
                pass
            finally:
                srv.close()

        asyncio.run(run())

    def test_stream_types_given_as_one_string_is_not_split_into_letters(self) -> None:
        path = stream_path("s_1", "download.*", None, None)
        self.assertIn("types=download", path)

    def test_integration_setup_failure_leaves_no_temp_dir(self) -> None:
        here = os.path.dirname(os.path.abspath(__file__))
        with tempfile.TemporaryDirectory() as tmp:
            env = dict(os.environ, TMPDIR=tmp, REYA_BROWSER_BIN=os.path.join(tmp, "no-such-binary"))
            env.pop("REYA_SDK_SKIP_INTEGRATION", None)
            env.pop("REVIEW_BUGS", None)
            subprocess.run(
                [sys.executable, "-m", "unittest", "test_integration"],
                cwd=here, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=120,
            )
            self.assertEqual(os.listdir(tmp), [], "the integration test left its temporary directory behind")


if __name__ == "__main__":
    unittest.main()
