"""Unit tests of the asyncio client against a fake service."""

from __future__ import annotations

import asyncio
import os
import sys
import threading
import time
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from fake_service import TOKEN, FakeService, err, ok  # noqa: E402

from reya_browser import (  # noqa: E402
    AsyncClient,
    Event,
    Gap,
    ReyaConnectionError,
    ReyaError,
    ReyaTimeoutError,
)


class AsyncClientTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self) -> None:
        self.svc = FakeService()
        self.addCleanup(self.svc.close)
        self.rb = AsyncClient(self.svc.url, token=TOKEN, name="async-unit")

    async def test_call_and_session(self) -> None:
        self.svc.answer("POST", "/v1/sessions", 200, ok(session="s1", data={"name": "s1"}))
        self.svc.answer("POST", "/v1/open", 200, ok(session="s1", url="about:blank", changed=True), chunked=True)
        self.svc.answer("POST", "/v1/session", 200, ok(session="s1"))
        self.svc.answer("DELETE", "/v1/clients/c_1", 200, ok(data={"ended": True}))
        async with self.rb as rb:
            async with await rb.create_session(name="s1") as s:
                r = await s.open(url="about:blank")
                self.assertEqual((r.ok, r.url, r.changed), (True, "about:blank", True))
        self.assertEqual(self.svc.calls("/v1/clients")[0].json(), {"name": "async-unit"})
        call = self.svc.calls("/v1/open")[0]
        self.assertEqual(call.json(), {"url": "about:blank", "session": "s1"})
        self.assertEqual(call.headers["x-reya-client"], "c_1")
        self.assertEqual(call.headers["authorization"], "Bearer " + TOKEN)
        self.assertEqual(self.svc.calls("/v1/session")[0].json(), {"action": "close", "name": "s1"})
        self.assertEqual(len(self.svc.calls("/v1/clients/c_1")), 1)

    async def test_error(self) -> None:
        self.svc.answer("POST", "/v1/click", 200, err("ELEMENT_NOT_FOUND", "no element matches", "Take a snapshot."))
        with self.assertRaises(ReyaError) as cm:
            await self.rb.click(target="text=Nope")
        self.assertEqual((cm.exception.code, cm.exception.hint, cm.exception.status), ("ELEMENT_NOT_FOUND", "Take a snapshot.", 200))
        assert cm.exception.result is not None

    async def test_timeout(self) -> None:
        gone = threading.Event()
        self.svc.routes[("POST", "/v1/wait")] = lambda ex: gone.set() if ex.wait_disconnect(5) else None
        t0 = time.monotonic()
        with self.assertRaises(ReyaTimeoutError):
            await self.rb.wait(for_="time", value="60000", timeout=0.3)
        self.assertLess(time.monotonic() - t0, 3)
        self.assertTrue(await asyncio.get_running_loop().run_in_executor(None, gone.wait, 3))

    async def test_task_cancellation_closes_the_connection(self) -> None:
        gone = threading.Event()
        self.svc.routes[("POST", "/v1/wait")] = lambda ex: gone.set() if ex.wait_disconnect(5) else None
        await self.rb.connect()
        task = asyncio.ensure_future(self.rb.wait(for_="time", value="60000"))
        await asyncio.sleep(0.3)
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await task
        self.assertTrue(await asyncio.get_running_loop().run_in_executor(None, gone.wait, 3))

    async def test_connection_refused(self) -> None:
        rb = AsyncClient("http://127.0.0.1:9", token=TOKEN, connect_timeout=2)
        with self.assertRaises(ReyaConnectionError):
            await rb.snapshot()

    async def test_stream(self) -> None:
        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.sse(": events of session s_1\n\n")
            ex.sse('id: 4\ndata: {"seq":4,"session":"s_1","type":"download.done","ts":"t","data":{"id":"dl1"}}\n\n')
            ex.sse('event: gap\ndata: {"oldest":9}\n\n')
            ex.sse('event: end\ndata: {"reason":"session closed"}\n\n')
            ex.sse_end()

        self.svc.routes[("GET", "/v1/sessions/s1/events")] = stream
        items = []
        async with await self.rb.use_session("s1").stream_events(types=["download.*"]) as st:
            async for it in st:
                items.append(it)
        assert isinstance(items[0], Event) and isinstance(items[1], Gap)
        self.assertEqual((items[0].seq, items[0].data), (4, {"id": "dl1"}))
        self.assertEqual(st.end_reason, "session closed")

    async def test_stream_idle_timeout(self) -> None:
        def stream(ex):  # type: ignore[no-untyped-def]
            ex.sse_start()
            ex.wait_disconnect(5)

        self.svc.routes[("GET", "/v1/sessions/s/events")] = stream
        st = await self.rb.stream_events("s", idle_timeout=0.2)
        with self.assertRaises(ReyaTimeoutError):
            async for _ in st:
                pass

    async def test_refused_stream(self) -> None:
        with self.assertRaises(ReyaError) as cm:
            await self.rb.stream_events("nope")
        self.assertEqual(cm.exception.code, "ROUTE_NOT_FOUND")

    async def test_repr_hides_token(self) -> None:
        self.assertNotIn(TOKEN, repr(self.rb) + str(vars(self.rb)))


if __name__ == "__main__":
    unittest.main()
