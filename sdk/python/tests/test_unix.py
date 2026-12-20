"""The client over the service's Unix socket: the unit tests of the client run once more with the
fake service on a socket, plus what is particular to unix:// URLs."""

from __future__ import annotations

import json
import os
import shutil
import socket
import sys
import tempfile
import unittest
from typing import Any, Dict

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

# Imported as modules, so that their test classes are not collected a second time from here.
import fake_service  # noqa: E402
import test_async  # noqa: E402
import test_client  # noqa: E402
import test_hardening  # noqa: E402
import test_remote  # noqa: E402
import test_review_python  # noqa: E402
from fake_service import TOKEN, FakeService, ok  # noqa: E402

from reya_browser import AsyncClient, Client, ReyaConnectionError, ReyaError  # noqa: E402
from reya_browser._config import resolve_url, socket_path, split_url  # noqa: E402

HAS_UNIX = hasattr(socket, "AF_UNIX")


class _OverSocket(unittest.TestCase):
    """Makes every FakeService of a test listen on a Unix socket."""

    def setUp(self) -> None:
        if not HAS_UNIX:
            self.skipTest("no Unix sockets on this system")
        before = fake_service.TRANSPORT
        fake_service.TRANSPORT = "unix"
        self.addCleanup(setattr, fake_service, "TRANSPORT", before)
        super().setUp()


class ClientOverSocketTest(_OverSocket, test_client.ClientTest):
    pass


class StreamOverSocketTest(_OverSocket, test_client.StreamTest):
    pass


class TokenHygieneOverSocketTest(_OverSocket, test_client.TokenHygieneTest):
    pass


class AsyncClientOverSocketTest(_OverSocket, test_async.AsyncClientTest):
    pass


class AnswerOverSocketTest(_OverSocket, test_hardening.AnswerTest):
    pass


class ErrorCodeOverSocketTest(_OverSocket, test_remote.ErrorCodeTest):
    pass


class RetryAfterOverSocketTest(_OverSocket, test_remote.RetryAfterTest):
    pass


class ReviewOverSocketTest(_OverSocket, test_review_python.ReviewTest):
    pass


@unittest.skipUnless(HAS_UNIX, "no Unix sockets on this system")
class UnixUrlTest(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.mkdtemp(prefix="rbs-")
        os.chmod(self.dir, 0o700)
        self.addCleanup(shutil.rmtree, self.dir, True)

    def test_forms(self) -> None:
        env: Dict[str, str] = {"REYA_BROWSER_HOME": self.dir}
        self.assertEqual(resolve_url("unix:///run/rb/rb.sock", env), "unix:///run/rb/rb.sock")
        self.assertEqual(resolve_url("unix:///run//rb/../rb/rb.sock", env), "unix:///run/rb/rb.sock")
        # A path is taken as written, spaces included (macOS: ~/Library/Application Support/...).
        spaced = "unix:///Users/u/Library/Application Support/reya-browser/run/rb.sock"
        self.assertEqual(resolve_url(spaced, env), spaced)
        self.assertEqual(socket_path(spaced), spaced[len("unix://"):])
        self.assertIsNone(socket_path("http://127.0.0.1:9333"))
        self.assertEqual(split_url(spaced), ("unix", "localhost", 0, ""))
        env["REYA_BROWSER_URL"] = "unix:///e/rb.sock"
        self.assertEqual(resolve_url(None, env), "unix:///e/rb.sock")
        self.assertEqual(resolve_url("http://127.0.0.1:2", env), "http://127.0.0.1:2")
        for bad in ["unix://rb.sock", "unix:rb.sock", "unix:/run/rb.sock", "unix://host/run/rb.sock", "unix://", "unix:///a\nb"]:
            with self.assertRaises(ReyaError, msg=bad) as cm:
                resolve_url(bad, env)
            self.assertEqual(cm.exception.code, "INVALID_PARAMS", bad)

    def test_the_recorded_socket_comes_before_the_recorded_tcp_address(self) -> None:
        env: Dict[str, str] = {"REYA_BROWSER_HOME": self.dir}
        run = os.path.join(self.dir, "run")
        os.mkdir(run)
        path = os.path.join(run, "rb.sock")

        def record(**state: Any) -> None:
            with open(os.path.join(run, "daemon.json"), "w") as f:
                json.dump(state, f)

        # A recorded socket that is not there (the service has stopped, or records another
        # machine's path) is passed over.
        record(socket=path, http="127.0.0.1:41234")
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:41234")
        # So is a path that is no socket, and one that is not absolute.
        with open(path, "w"):
            pass
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:41234")
        os.remove(path)
        record(socket="rb.sock", http="127.0.0.1:41234")
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:41234")

        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(s.close)
        s.bind(path)
        record(socket=path, http="127.0.0.1:41234")
        self.assertEqual(resolve_url(None, env), "unix://" + os.path.normpath(path))
        record(socket=path)  # the TCP listener is off: the socket still serves
        self.assertEqual(resolve_url(None, env), "unix://" + os.path.normpath(path))
        # What the caller names still comes first.
        env["REYA_BROWSER_URL"] = "http://localhost:1"
        self.assertEqual(resolve_url(None, env), "http://localhost:1")
        self.assertEqual(resolve_url("http://127.0.0.1:2", env), "http://127.0.0.1:2")


class UnixTransportTest(_OverSocket):
    def setUp(self) -> None:
        super().setUp()
        self.svc = FakeService()
        self.addCleanup(self.svc.close)

    def test_the_request_goes_over_the_socket_with_host_localhost(self) -> None:
        self.assertTrue(self.svc.url.startswith("unix:///"))
        self.svc.answer("POST", "/v1/open", 200, ok(session="a", url="about:blank"))
        self.svc.answer("DELETE", "/v1/clients/c_1", 200, ok(data={"ended": True}))
        with Client(self.svc.url, token=TOKEN) as rb:
            self.assertEqual(rb.base_url, self.svc.url)
            self.assertTrue(rb.open(url="about:blank").ok)
        call = self.svc.calls("/v1/open")[0]
        self.assertEqual(call.headers["host"], "localhost")
        self.assertEqual(call.headers["authorization"], "Bearer " + TOKEN)

    def test_no_socket_there(self) -> None:
        gone = "unix://" + os.path.join(os.path.dirname(socket_path(self.svc.url) or ""), "gone.sock")
        with self.assertRaises(ReyaConnectionError) as cm:
            Client(gone, token=TOKEN).open(url="about:blank")
        self.assertEqual(cm.exception.code, "SERVICE_UNAVAILABLE")
        self.assertIn("gone.sock", str(cm.exception))
        self.assertNotIn(TOKEN, str(cm.exception))


class AsyncUnixTransportTest(_OverSocket, unittest.IsolatedAsyncioTestCase):
    async def test_host_and_missing_socket(self) -> None:
        svc = FakeService()
        self.addCleanup(svc.close)
        svc.answer("POST", "/v1/open", 200, ok(session="a", url="about:blank"), chunked=True)
        svc.answer("DELETE", "/v1/clients/c_1", 200, ok(data={"ended": True}))
        async with AsyncClient(svc.url, token=TOKEN) as rb:
            self.assertTrue((await rb.open(url="about:blank")).ok)
        self.assertEqual(svc.calls("/v1/open")[0].headers["host"], "localhost")
        gone = "unix://" + os.path.join(os.path.dirname(socket_path(svc.url) or ""), "gone.sock")
        with self.assertRaises(ReyaConnectionError) as cm:
            await AsyncClient(gone, token=TOKEN).open(url="about:blank")
        self.assertEqual(cm.exception.code, "SERVICE_UNAVAILABLE")


if __name__ == "__main__":
    unittest.main()
