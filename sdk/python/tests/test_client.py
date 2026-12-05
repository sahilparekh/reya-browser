"""Unit tests of the synchronous client against a fake service."""

from __future__ import annotations

import base64
import io
import logging
import os
import socket
import sys
import threading
import time
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from fake_service import TOKEN, FakeService, err, ok  # noqa: E402

from reya_browser import (  # noqa: E402
    CancelToken,
    Client,
    ErrorCode,
    Event,
    Gap,
    ReyaCancelledError,
    ReyaConnectionError,
    ReyaError,
    ReyaTimeoutError,
)


class ClientTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)
        self.rb = Client(self.svc.url, token=TOKEN, name="unit")

    def test_handshake_then_tool_call(self) -> None:
        self.svc.answer("POST", "/v1/open", 200, ok(session="a", tab="t1", url="about:blank", changed=True,
                                                     snapshot={"kind": "full", "refs": 2, "text": "x", "truncated": False},
                                                     notices=[{"seq": 3, "type": "tab.opened", "text": "t1"}], cursor=3))
        r = self.rb.open(url="about:blank", new_tab=None)
        self.assertTrue(r.ok)
        self.assertEqual(r.session, "a")
        self.assertEqual(r.snapshot.refs if r.snapshot else None, 2)
        self.assertEqual(r.notices[0].type, "tab.opened")
        self.assertEqual(r.raw["cursor"], 3)
        hello = self.svc.calls("/v1/clients")[0]
        self.assertEqual(hello.json(), {"name": "unit"})
        call = self.svc.calls("/v1/open")[0]
        self.assertEqual(call.json(), {"url": "about:blank"})  # None arguments are left out
        self.assertEqual(call.headers["x-reya-client"], "c_1")
        self.assertEqual(call.headers["authorization"], "Bearer " + TOKEN)
        self.assertEqual(call.headers["content-type"], "application/json")
        self.assertEqual(self.rb.client_id, "c_1")
        # One handshake for many calls.
        self.rb.open(url="about:blank")
        self.assertEqual(len(self.svc.calls("/v1/clients")), 1)

    def test_python_keyword_parameters_map_to_json_names(self) -> None:
        self.svc.answer("POST", "/v1/wait", 200, ok())
        self.rb.wait(for_="time", value="10")
        self.assertEqual(self.svc.calls("/v1/wait")[0].json(), {"for": "time", "value": "10"})

    def test_chunked_answer(self) -> None:
        self.svc.answer("POST", "/v1/eval", 200, ok(data={"value": 3}), chunked=True)
        self.assertEqual(self.rb.eval(expression="1+2").data, {"value": 3})

    def test_image(self) -> None:
        png = b"\x89PNG\r\n"
        self.svc.answer("POST", "/v1/screenshot", 200, ok(image={"mime": "image/png", "data": base64.b64encode(png).decode()}))
        r = self.rb.screenshot()
        assert r.image is not None
        self.assertEqual(r.image.data_bytes(), png)

    def test_tool_error_carries_code_hint_and_result(self) -> None:
        self.svc.answer("POST", "/v1/click", 200, err("STALE_REF", "@e9 is not a ref of this tab", "Take a new snapshot.",
                                                      session="a", url="https://x.test/"))
        with self.assertRaises(ReyaError) as cm:
            self.rb.click(target="@e9")
        e = cm.exception
        self.assertEqual(e.code, "STALE_REF")
        self.assertEqual(e.code, ErrorCode.STALE_REF)
        self.assertEqual(e.hint, "Take a new snapshot.")
        self.assertEqual(e.status, 200)
        assert e.result is not None
        self.assertEqual(e.result.url, "https://x.test/")
        self.assertIn("STALE_REF: @e9 is not a ref of this tab", str(e))

    def test_request_errors_by_status(self) -> None:
        self.svc.answer("POST", "/v1/snapshot", 400, err("INVALID_PARAMS", 'unknown param "bogus"', "valid params: mode"),
                        headers={"X-Reya-Error": "INVALID_PARAMS"})
        with self.assertRaises(ReyaError) as cm:
            self.rb.call("snapshot", {"bogus": 1})
        self.assertEqual((cm.exception.code, cm.exception.status), ("INVALID_PARAMS", 400))

    def test_service_timeout_and_cancel_codes_map_to_classes(self) -> None:
        self.svc.answer("POST", "/v1/wait", 408, err("TIMEOUT", "the call ran too long"))
        with self.assertRaises(ReyaTimeoutError):
            self.rb.wait(for_="time", value="1")
        self.svc.answer("POST", "/v1/wait", 409, err("CANCELLED", "this client was ended"))
        with self.assertRaises(ReyaCancelledError):
            self.rb.wait(for_="time", value="1")

    def test_wrong_token(self) -> None:
        bad = Client(self.svc.url, token="tok-WRONG-0123456789")
        with self.assertRaises(ReyaError) as cm:
            bad.snapshot()
        self.assertEqual((cm.exception.code, cm.exception.status), ("UNAUTHORIZED", 401))
        self.assertNotIn("tok-WRONG", str(cm.exception) + repr(cm.exception))

    def test_not_the_service(self) -> None:
        self.svc.routes[("POST", "/v1/snapshot")] = lambda ex: ex.raw(200, b"<html>hi</html>", "text/html")
        with self.assertRaises(ReyaError) as cm:
            self.rb.snapshot()
        self.assertEqual(cm.exception.code, "BAD_RESPONSE")

    def test_api_version_mismatch(self) -> None:
        self.svc.answer("POST", "/v1/snapshot", 200, ok(), headers={"X-RB-API": "2"})
        with self.assertRaises(ReyaError) as cm:
            self.rb.snapshot()
        self.assertEqual(cm.exception.code, "SERVICE_VERSION_MISMATCH")

    def test_connection_refused(self) -> None:
        s = socket.socket()
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        s.close()
        c = Client("http://127.0.0.1:%d" % port, token=TOKEN)
        with self.assertRaises(ReyaConnectionError) as cm:
            c.snapshot()
        self.assertEqual(cm.exception.code, "SERVICE_UNAVAILABLE")
        self.assertIsNone(cm.exception.status)

    def test_client_timeout_abandons_the_call(self) -> None:
        gone = threading.Event()

        def slow(ex):  # type: ignore[no-untyped-def]
            if ex.wait_disconnect(5):
                gone.set()

        self.svc.routes[("POST", "/v1/wait")] = slow
        t0 = time.monotonic()
        with self.assertRaises(ReyaTimeoutError) as cm:
            self.rb.wait(for_="time", value="60000", timeout=0.3)
        self.assertLess(time.monotonic() - t0, 3)
        self.assertIsNone(cm.exception.status)
        self.assertTrue(gone.wait(3), "the service did not see the connection close")

    def test_default_timeout(self) -> None:
        self.svc.routes[("POST", "/v1/wait")] = lambda ex: ex.wait_disconnect(5)
        c = Client(self.svc.url, token=TOKEN, timeout=0.2)
        with self.assertRaises(ReyaTimeoutError):
            c.wait(for_="time", value="60000")

    def test_cancel_token(self) -> None:
        gone = threading.Event()
        self.svc.routes[("POST", "/v1/wait")] = lambda ex: gone.set() if ex.wait_disconnect(5) else None
        tok = CancelToken()
        threading.Timer(0.3, tok.cancel).start()
        t0 = time.monotonic()
        with self.assertRaises(ReyaCancelledError) as cm:
            self.rb.wait(for_="time", value="60000", cancel=tok)
        self.assertEqual(cm.exception.code, "CANCELLED")
        self.assertLess(time.monotonic() - t0, 3)
        self.assertTrue(gone.wait(3))
        # A cancelled token refuses later calls at once.
        with self.assertRaises(ReyaCancelledError):
            self.rb.snapshot(cancel=tok)

    def test_session_handle(self) -> None:
        self.svc.answer("POST", "/v1/sessions", 200, ok(session="s1", changed=True, data={"name": "s1", "id": "s_1"}))
        self.svc.answer("POST", "/v1/click", 200, ok(session="s1"))
        self.svc.answer("POST", "/v1/session", 200, ok(session="s1", data={"closed": "s_1"}))
        with self.rb.create_session(name="s1", headless=True, block=["images"]) as s:
            self.assertEqual(s.name, "s1")
            s.click(target="@e1")
        self.assertEqual(self.svc.calls("/v1/sessions")[0].json(), {"name": "s1", "headless": True, "block": ["images"]})
        self.assertEqual(self.svc.calls("/v1/click")[0].json(), {"target": "@e1", "session": "s1"})
        self.assertEqual(self.svc.calls("/v1/session")[0].json(), {"action": "close", "name": "s1"})

    def test_close_ends_the_client(self) -> None:
        self.svc.answer("POST", "/v1/snapshot", 200, ok())
        self.svc.answer("DELETE", "/v1/clients/c_1", 200, ok(data={"ended": True}))
        with self.rb as c:
            c.snapshot()
        self.assertEqual(len(self.svc.calls("/v1/clients/c_1")), 1)
        with self.assertRaises(ReyaError):
            self.rb.snapshot()

    def test_call_refuses_other_routes(self) -> None:
        for name in ["admin/shutdown", "../v1/admin", "sessions", "clients", "Open", "", "sessions/s_1/secrets"]:
            with self.assertRaises(ReyaError) as cm:
                self.rb.call(name, {})
            self.assertEqual(cm.exception.code, "INVALID_PARAMS")
        self.assertEqual(self.svc.requests, [])

    def test_ping_list_tools_version(self) -> None:
        self.svc.answer("POST", "/v1/clients/c_1/ping", 200, ok(data={"client": "c_1"}))
        self.svc.answer("GET", "/v1/tools", 200, ok(data={"tools": [{"name": "open"}]}))
        self.svc.answer("GET", "/v1/version", 200, ok(data={"version": "dev", "api": 1}))
        self.rb.ping()
        self.assertEqual(self.rb.list_tools(), [{"name": "open"}])
        self.assertEqual(self.rb.version()["api"], 1)


class StreamTest(unittest.TestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)
        self.rb = Client(self.svc.url, token=TOKEN)

    def test_events_gap_and_end(self) -> None:
        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.sse(": events of session s_1\n\n")
            ex.sse('id: 7\ndata: {"seq":7,"session":"s_1","tab":"t1","type":"tab.opened","ts":"2026-01-01T00:00:00Z","data":{"url":"about:blank"}}\n\n')
            ex.sse(": ping\n\n")
            ex.sse('event: gap\ndata: {"oldest":20,"dropped":5}\n\n')
            ex.sse('id: 21\ndata: {"seq":21,"session":"s_1","type":"session.closed",')
            ex.sse('"ts":"2026-01-01T00:00:01Z","data":null}\n\n')
            ex.sse('event: end\ndata: {"reason":"session closed"}\n\n')
            ex.sse_end()

        self.svc.routes[("GET", "/v1/sessions/my-s/events")] = stream
        with self.rb.stream_events("my-s", types=["tab.*", "session.*"], since=5) as st:
            items = list(st)
        self.assertEqual(len(items), 3)
        assert isinstance(items[0], Event) and isinstance(items[1], Gap) and isinstance(items[2], Event)
        self.assertEqual((items[0].seq, items[0].type, items[0].tab, items[0].data), (7, "tab.opened", "t1", {"url": "about:blank"}))
        self.assertEqual((items[1].oldest, items[1].dropped), (20, 5))
        self.assertEqual(st.end_reason, "session closed")
        self.assertEqual(st.last_seq, 21)
        req = self.svc.calls("/v1/sessions/my-s/events")[0]
        self.assertIn("types=tab.%2A%2Csession.%2A", req.path)
        self.assertIn("since=5", req.path)
        self.assertEqual(req.headers["accept"], "text/event-stream")
        self.assertEqual(req.headers["x-reya-client"], "c_1")

    def test_refused_stream(self) -> None:
        with self.assertRaises(ReyaError) as cm:
            self.rb.stream_events("nope")
        self.assertEqual(cm.exception.code, "ROUTE_NOT_FOUND")

    def test_close_stops_a_live_stream(self) -> None:
        gone = threading.Event()

        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.sse('id: 1\ndata: {"seq":1,"session":"s","type":"x","ts":"t"}\n\n')
            if ex.wait_disconnect(5):
                gone.set()

        self.svc.routes[("GET", "/v1/sessions/s/events")] = stream
        st = self.rb.stream_events("s")
        first = next(iter(st))
        assert isinstance(first, Event)
        self.assertEqual(first.seq, 1)
        st.close()
        self.assertTrue(gone.wait(3))

    def test_cancel_a_stream(self) -> None:
        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.wait_disconnect(5)

        self.svc.routes[("GET", "/v1/sessions/s/events")] = stream
        tok = CancelToken()
        st = self.rb.stream_events("s", cancel=tok)
        threading.Timer(0.2, tok.cancel).start()
        with self.assertRaises(ReyaCancelledError):
            list(st)

    def test_idle_timeout(self) -> None:
        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.wait_disconnect(5)

        self.svc.routes[("GET", "/v1/sessions/s/events")] = stream
        st = self.rb.stream_events("s", idle_timeout=0.2)
        with self.assertRaises(ReyaTimeoutError):
            list(st)


class TokenHygieneTest(unittest.TestCase):
    """The token never shows in reprs, error messages or debug logs."""

    def test_token_stays_out_of_output(self) -> None:
        svc = FakeService()
        self.addCleanup(svc.close)
        buf = io.StringIO()
        h = logging.StreamHandler(buf)
        logger = logging.getLogger("reya_browser")
        logger.addHandler(h)
        logger.setLevel(logging.DEBUG)
        self.addCleanup(logger.removeHandler, h)
        svc.answer("POST", "/v1/fill", 200, err("SECRET_UNKNOWN", "no secret ACME_PASS"))
        svc.routes[("POST", "/v1/wait")] = lambda ex: ex.wait_disconnect(5)
        rb = Client(svc.url, token=TOKEN)
        seen = [repr(rb), str(rb), repr(rb._token), str(vars(rb))]
        for call in (
            lambda: rb.fill(target="@e1", value="<secret>ACME_PASS</secret>"),
            lambda: rb.wait(for_="time", value="9", timeout=0.1),
            lambda: Client(svc.url, token="tok-OTHER-0123456789").snapshot(),
        ):
            try:
                call()
            except ReyaError as e:
                seen += [str(e), repr(e), repr(e.result)]
        seen.append(buf.getvalue())
        self.assertIn("POST /v1/fill -> 200", buf.getvalue())
        for s in seen:
            self.assertNotIn(TOKEN, s)
            self.assertNotIn("tok-OTHER", s)


if __name__ == "__main__":
    unittest.main()
