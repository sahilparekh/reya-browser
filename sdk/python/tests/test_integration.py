"""Drives the real service, built from this repository, on a real browser.

It builds the binary (or takes REYA_BROWSER_BIN), runs `reya-browser daemon` on a temporary data
directory with a free port, and drives a headless session on a page served from this process.
It is skipped when Go is missing (and no binary is given), when no browser is installed, or when
REYA_SDK_SKIP_INTEGRATION=1.
"""

from __future__ import annotations

import asyncio
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Dict, List, Optional

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))

from reya_browser import (  # noqa: E402
    AsyncClient,
    Client,
    Event,
    ReyaError,
    ReyaTimeoutError,
)

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
CATALOG = os.path.join(REPO, "sdk", "catalog.json")

PAGE = b"""<!doctype html><html><head><title>SDK test page</title></head><body>
<h1>Hello from the SDK test</h1>
<label>Name <input id="name" name="name"></label>
<button id="go" onclick="document.getElementById('out').textContent='Hi ' + document.getElementById('name').value">Greet</button>
<p id="out"></p>
</body></html>"""


class _Page(BaseHTTPRequestHandler):
    def log_message(self, *a: Any) -> None:
        pass

    def do_GET(self) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(PAGE)))
        self.end_headers()
        self.wfile.write(PAGE)


def _binary(tmp: str) -> Optional[str]:
    given = os.environ.get("REYA_BROWSER_BIN")
    if given:
        return given
    go = shutil.which("go")
    if not go:
        return None
    out = os.path.join(tmp, "reya-browser")
    subprocess.run([go, "build", "-o", out, "./cmd/reya-browser"], cwd=REPO, check=True)
    return out


class IntegrationTest(unittest.TestCase):
    proc: Optional["subprocess.Popen[bytes]"] = None
    home = ""
    env_before: Dict[str, Optional[str]] = {}

    @classmethod
    def setUpClass(cls) -> None:
        if os.environ.get("REYA_SDK_SKIP_INTEGRATION") == "1":
            raise unittest.SkipTest("REYA_SDK_SKIP_INTEGRATION=1")
        # A short directory: the service's Unix socket path must stay under ~100 bytes.
        cls.home = tempfile.mkdtemp(prefix="rbsdk-")
        # Registered first: it runs whether setUpClass finishes or fails half-way, and stops
        # whatever was started (the service, the page server) and removes the directory.
        cls.addClassCleanup(cls._cleanup)
        os.chmod(cls.home, 0o700)
        binary = _binary(cls.home)
        if binary is None:
            raise unittest.SkipTest("no Go toolchain and no REYA_BROWSER_BIN")
        with open(os.path.join(cls.home, "config.toml"), "w") as f:
            f.write('[server]\nport = 0\n[browser]\nheadless = "true"\n[secrets]\nsource = "off"\n[dashboard]\nenabled = false\n')
        env = dict(os.environ, REYA_BROWSER_HOME=cls.home)
        env.pop("REYA_BROWSER_API_TOKEN", None)
        env.pop("REYA_BROWSER_URL", None)
        cls.log = os.path.join(cls.home, "daemon.log")
        cls.proc = subprocess.Popen([binary, "daemon", "--log-file", cls.log], env=env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        # The service records its state before it listens, and its TCP address once it does.
        state = os.path.join(cls.home, "run", "daemon.json")
        deadline = time.monotonic() + 30
        while not cls._listening(state):
            if cls.proc.poll() is not None or time.monotonic() > deadline:
                raise AssertionError("the service did not start")
            time.sleep(0.1)
        # Let the client find the service and its token the way it does by default.
        for k in ("REYA_BROWSER_HOME", "REYA_BROWSER_API_TOKEN", "REYA_BROWSER_URL"):
            cls.env_before[k] = os.environ.get(k)
            os.environ.pop(k, None)
        os.environ["REYA_BROWSER_HOME"] = cls.home
        cls.site = ThreadingHTTPServer(("127.0.0.1", 0), _Page)
        cls.site.daemon_threads = True
        threading.Thread(target=cls.site.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()
        cls.page = "http://127.0.0.1:%d/page" % cls.site.server_address[1]

    @staticmethod
    def _listening(state: str) -> bool:
        try:
            with open(state) as f:
                return bool(json.load(f).get("http"))
        except (OSError, ValueError):
            return False

    @classmethod
    def _stop(cls) -> None:
        if cls.proc is not None and cls.proc.poll() is None:
            cls.proc.send_signal(signal.SIGTERM)
            try:
                cls.proc.wait(30)
            except subprocess.TimeoutExpired:
                cls.proc.kill()
                cls.proc.wait()
        shutil.rmtree(cls.home, ignore_errors=True)

    @classmethod
    def _cleanup(cls) -> None:
        for k, v in cls.env_before.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        cls.env_before.clear()
        if getattr(cls, "site", None):
            cls.site.shutdown()
            cls.site.server_close()
            cls.site = None
        cls._stop()

    def _session(self, rb: Client, name: str) -> Any:
        try:
            return rb.create_session(name=name, headless=True)
        except ReyaError as e:
            if e.code == "BROWSER_NOT_FOUND":
                self.skipTest("no browser installed")
            raise

    def test_found_over_the_socket_and_reachable_over_tcp(self) -> None:
        # With nothing named, the client takes the socket the running service recorded; every
        # other test here therefore drives the service over it.
        with open(os.path.join(self.home, "run", "daemon.json")) as f:
            state = json.load(f)
        with Client() as rb:
            self.assertEqual(rb.base_url, "unix://" + os.path.normpath(state["socket"]))
            self.assertEqual(rb.version()["api"], 1)
        with Client("http://" + state["http"]) as rb:
            self.assertEqual(rb.version()["api"], 1)

    def test_tool_list_matches_catalog(self) -> None:
        with open(CATALOG) as f:
            want = json.load(f)["tools"]
        with Client() as rb:
            got = rb.list_tools()
        self.assertEqual(got, want, "the service serves other tools than sdk/catalog.json lists: run go generate ./sdk/...")

    def test_drive_a_page(self) -> None:
        with Client(name="sdk-it", timeout=120) as rb:
            self.assertEqual(rb.version()["api"], 1)
            with self._session(rb, "py-it") as s:
                events: List[Any] = []
                stream = s.stream_events(types=["tab.*", "session.*", "lease.*"])
                reader = threading.Thread(target=lambda: events.extend(stream), daemon=True)
                reader.start()

                r = s.open(url=self.page)
                print(f"\nopen: ok={r.ok} url={r.url} title={r.title!r} refs={r.snapshot.refs if r.snapshot else None}")
                self.assertTrue(r.ok)
                self.assertEqual(r.title, "SDK test page")
                assert r.snapshot is not None
                text = r.snapshot.text
                ref_input = next(w for line in text.splitlines() if "textbox" in line for w in line.split() if w.startswith("@e"))
                ref_button = next(w for line in text.splitlines() if "Greet" in line for w in line.split() if w.startswith("@e"))
                print(f"refs: input {ref_input} button {ref_button}")
                s.fill(target=ref_input, value="Ada")
                s.click(target=ref_button)
                out = s.eval(expression="document.getElementById('out').textContent")
                print(f"eval: {out.data}")
                self.assertEqual(out.data, {"value": "Hi Ada"})
                md = s.read(format="text")
                self.assertIn("Hello from the SDK test", md.text or "")
                shot = s.screenshot(format="png")
                assert shot.image is not None
                self.assertTrue(shot.image.data_bytes().startswith(b"\x89PNG"))
                print(f"screenshot: {shot.image.mime}, {len(shot.image.data_bytes())} bytes")

                with self.assertRaises(ReyaError) as cm:
                    s.click(target="@e999")
                print(f"expected error: {cm.exception}")
                self.assertTrue(cm.exception.code)
                self.assertTrue(cm.exception.hint)

                t0 = time.monotonic()
                with self.assertRaises(ReyaTimeoutError):
                    s.wait(for_="time", value="20000", timeout=1)
                print(f"client timeout after {time.monotonic() - t0:.1f}s")
                self.assertLess(time.monotonic() - t0, 10)
                # The session still answers after an abandoned call.
                self.assertTrue(s.snapshot().ok)
            reader.join(30)
            self.assertFalse(reader.is_alive(), "the event stream did not end when the session closed")
            types = [e.type for e in events if isinstance(e, Event)]
            print(f"stream: {len(types)} events, end: {stream.end_reason}; types {sorted(set(types))}")
            self.assertEqual(stream.end_reason, "session closed")
            self.assertIn("session.closed", types)

    def test_async_client(self) -> None:
        async def run() -> None:
            async with AsyncClient(name="sdk-it-async", timeout=120) as rb:
                try:
                    s = await rb.create_session(name="py-it-async", headless=True)
                except ReyaError as e:
                    if e.code == "BROWSER_NOT_FOUND":
                        self.skipTest("no browser installed")
                    raise
                async with s:
                    r = await s.open(url=self.page)
                    self.assertEqual(r.title, "SDK test page")
                    task = asyncio.ensure_future(s.wait(for_="time", value="20000"))
                    await asyncio.sleep(0.5)
                    task.cancel()
                    with self.assertRaises(asyncio.CancelledError):
                        await task
                    got = await s.eval(expression="1+2")
                    self.assertEqual(got.data, {"value": 3})
                    print(f"\nasync: open {r.url}, eval after a cancelled wait: {got.data}")

        asyncio.run(run())


if __name__ == "__main__":
    unittest.main()
