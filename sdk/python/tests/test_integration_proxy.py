"""The real service behind a reverse proxy on its own machine (Tailscale Serve, nginx): the
proxy's loopback address is listed in server.trusted_proxies, so every TCP request from loopback
counts as remote, and a program on the machine uses the Unix socket.

Skipped with REYA_SDK_SKIP_INTEGRATION=1, or without Go (and no REYA_BROWSER_BIN). Needs no browser.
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
import time
import unittest
from typing import Dict, Optional

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from test_integration import _binary  # noqa: E402

from reya_browser import AsyncClient, Client, ReyaAuthError  # noqa: E402

CLEARED = ("REYA_BROWSER_HOME", "REYA_BROWSER_API_TOKEN", "REYA_BROWSER_URL", "REYA_BROWSER_KEY",
           "REYA_BROWSER_KEY_FILE", "REYA_BROWSER_CA_FILE")


class TrustedProxyIntegrationTest(unittest.TestCase):
    proc: Optional["subprocess.Popen[bytes]"] = None
    home = ""
    env_before: Dict[str, Optional[str]] = {}

    @classmethod
    def setUpClass(cls) -> None:
        if os.environ.get("REYA_SDK_SKIP_INTEGRATION") == "1":
            raise unittest.SkipTest("REYA_SDK_SKIP_INTEGRATION=1")
        cls.home = tempfile.mkdtemp(prefix="rbsdk-")  # short: the service's socket path is limited
        cls.addClassCleanup(cls._cleanup)
        os.chmod(cls.home, 0o700)
        binary = _binary(cls.home)
        if binary is None:
            raise unittest.SkipTest("no Go toolchain and no REYA_BROWSER_BIN")
        with open(os.path.join(cls.home, "config.toml"), "w") as f:
            f.write('[server]\nport = 0\ntrusted_proxies = ["127.0.0.1", "::1"]\n[browser]\nheadless = "true"\n'
                    '[secrets]\nsource = "off"\n[dashboard]\nenabled = false\n')
        env = {k: v for k, v in os.environ.items() if k not in CLEARED}
        env["REYA_BROWSER_HOME"] = cls.home
        cls.proc = subprocess.Popen([binary, "daemon", "--log-file", os.path.join(cls.home, "daemon.log")], env=env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        state = os.path.join(cls.home, "run", "daemon.json")
        deadline = time.monotonic() + 30
        cls.tcp = cls.socket = ""
        while not cls.tcp:
            if cls.proc.poll() is not None or time.monotonic() > deadline:
                raise AssertionError("the service did not start")
            try:
                with open(state) as f:
                    st = json.load(f)
                cls.tcp, cls.socket = st.get("http") or "", st.get("socket") or ""
            except (OSError, ValueError):
                pass
            time.sleep(0.1)
        for k in CLEARED:
            cls.env_before[k] = os.environ.pop(k, None)
        os.environ["REYA_BROWSER_HOME"] = cls.home  # where the client finds the token and the socket

    @classmethod
    def _cleanup(cls) -> None:
        for k, v in cls.env_before.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        cls.env_before.clear()
        if cls.proc is not None and cls.proc.poll() is None:
            cls.proc.send_signal(signal.SIGTERM)
            try:
                cls.proc.wait(30)
            except subprocess.TimeoutExpired:
                cls.proc.kill()
                cls.proc.wait()
        shutil.rmtree(cls.home, ignore_errors=True)

    def test_the_socket_is_local(self) -> None:
        # Named, and found with nothing named.
        for url in ("unix://" + self.socket, None):
            with Client(url) as rb:
                self.assertTrue(rb.base_url.startswith("unix:///"), rb.base_url)
                self.assertEqual(rb.version()["api"], 1)
                me = rb.whoami()
                self.assertEqual((me.credential, me.remote), ("agent_token", False))
                self.assertTrue(rb.list_tools())

    def test_the_socket_is_local_async(self) -> None:
        async def run() -> None:
            async with AsyncClient() as rb:
                self.assertTrue(rb.base_url.startswith("unix:///"), rb.base_url)
                self.assertEqual((await rb.version())["api"], 1)
                me = await rb.whoami()
                self.assertEqual((me.credential, me.remote), ("agent_token", False))

        asyncio.run(run())

    def test_plain_tcp_from_loopback_counts_as_remote(self) -> None:
        # The documented behaviour: every request from a listed proxy is remote, with or without
        # forwarding headers, so plain HTTP from it is refused.
        with self.assertRaises(ReyaAuthError) as cm:
            Client("http://" + self.tcp).whoami()
        self.assertEqual(cm.exception.code, "TLS_REQUIRED")

        async def run() -> None:
            with self.assertRaises(ReyaAuthError) as cm:
                await AsyncClient("http://" + self.tcp).whoami()
            self.assertEqual(cm.exception.code, "TLS_REQUIRED")

        asyncio.run(run())


if __name__ == "__main__":
    unittest.main()
