"""Remote use against the real service: TLS on loopback with a certificate from a test CA, and
an API key made with `reya-browser key create`, narrowed to a few tools.

Skipped with REYA_SDK_SKIP_INTEGRATION=1, without Go (and no REYA_BROWSER_BIN), or without the
openssl command; the stream test also without a browser.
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
from typing import Any, Dict, List, Optional

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.dirname(__file__))

from test_integration import _binary  # noqa: E402
from tls_util import make_certs  # noqa: E402

from reya_browser import AsyncClient, Client, ReyaAuthError, ReyaConnectionError, ReyaError  # noqa: E402

CLEARED = ("REYA_BROWSER_HOME", "REYA_BROWSER_API_TOKEN", "REYA_BROWSER_URL", "REYA_BROWSER_KEY",
           "REYA_BROWSER_KEY_FILE", "REYA_BROWSER_CA_FILE")


class RemoteIntegrationTest(unittest.TestCase):
    proc: Optional["subprocess.Popen[bytes]"] = None
    home = ""
    env_before: Dict[str, Optional[str]] = {}

    @classmethod
    def setUpClass(cls) -> None:
        if os.environ.get("REYA_SDK_SKIP_INTEGRATION") == "1":
            raise unittest.SkipTest("REYA_SDK_SKIP_INTEGRATION=1")
        if not shutil.which("openssl"):
            raise unittest.SkipTest("no openssl command to make a test CA")
        cls.home = tempfile.mkdtemp(prefix="rbsdk-")  # short: the service's socket path is limited
        cls.addClassCleanup(cls._cleanup)
        os.chmod(cls.home, 0o700)
        cls.bin = _binary(cls.home)
        if cls.bin is None:
            raise unittest.SkipTest("no Go toolchain and no REYA_BROWSER_BIN")
        certs = make_certs(cls.home)
        assert certs is not None
        cls.ca = certs.ca
        with open(os.path.join(cls.home, "config.toml"), "w") as f:
            f.write('[server]\nport = 0\ntls_cert = "%s"\ntls_key = "%s"\n[browser]\nheadless = "true"\n'
                    '[secrets]\nsource = "off"\n[dashboard]\nenabled = false\n' % (certs.cert, certs.key))
        cls.env = {k: v for k, v in os.environ.items() if k not in CLEARED}
        cls.env["REYA_BROWSER_HOME"] = cls.home
        cls.key_file = os.path.join(cls.home, "sdk.key")
        cls.run_cli("key", "create", "sdk-it", "--tools", "events,session,snapshot", "--out", cls.key_file)
        cls.proc = subprocess.Popen([cls.bin, "daemon", "--log-file", os.path.join(cls.home, "daemon.log")],
                                    env=cls.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        state = os.path.join(cls.home, "run", "daemon.json")
        deadline = time.monotonic() + 30
        addr = ""
        while not addr:
            if cls.proc.poll() is not None or time.monotonic() > deadline:
                raise AssertionError("the service did not start")
            try:
                with open(state) as f:
                    addr = json.load(f).get("http") or ""
            except (OSError, ValueError):
                pass
            time.sleep(0.1)
        cls.url = "https://" + addr
        # The client must not find a credential or address anywhere but its arguments.
        for k in CLEARED:
            cls.env_before[k] = os.environ.pop(k, None)

    @classmethod
    def run_cli(cls, *args: str) -> str:
        out = subprocess.run([cls.bin, *args], env=cls.env, capture_output=True, text=True, timeout=60)
        if out.returncode != 0:
            raise AssertionError("reya-browser %s failed: %s" % (args[:2], out.stderr.strip()))
        return out.stdout

    @classmethod
    def _cleanup(cls) -> None:
        for k, v in cls.env_before.items():
            if v is not None:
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

    def client(self, **kw: Any) -> Client:
        kw.setdefault("api_key_file", self.key_file)
        kw.setdefault("ca_file", self.ca)
        return Client(self.url, timeout=60, **kw)

    def test_a_key_over_tls(self) -> None:
        with self.client(name="sdk-remote") as rb:
            info = rb.whoami()
            print("\nwhoami: credential=%s tls=%s remote=%s key=%s (%s) tools=%s" % (
                info.credential, info.tls, info.remote, info.key and info.key.id, info.key and info.key.name,
                info.key and info.key.restrict.tools))
            self.assertEqual((info.credential, info.tls), ("key", True))
            assert info.key is not None
            self.assertEqual((info.key.name, info.key.restrict.tools), ("sdk-it", ["events", "session", "snapshot"]))
            listed = rb.session(action="list")
            print("session list: ok=%s" % listed.ok)
            self.assertTrue(listed.ok)
            # A tool outside the key's list: the service's own refusal, as it gave it.
            with self.assertRaises(ReyaError) as cm:
                rb.click(target="@e1")
            print("tool outside the key's list: %s (HTTP %s)" % (cm.exception, cm.exception.status))
            self.assertIn("click", cm.exception.message)

        async def a() -> Any:
            async with AsyncClient(self.url, api_key_file=self.key_file, ca_file=self.ca, timeout=60) as rb:
                return await rb.whoami()

        self.assertEqual(asyncio.run(a()).credential, "key")

    def test_transport_mistakes_are_clear(self) -> None:
        with self.assertRaises(ReyaConnectionError) as cm:
            Client(self.url, api_key_file=self.key_file, timeout=10).whoami()
        print("\nwithout the CA: %s" % cm.exception)
        self.assertEqual(cm.exception.code, "TLS_UNTRUSTED")
        with self.assertRaises(ReyaError) as cm2:
            Client(self.url.replace("https://", "http://"), api_key_file=self.key_file, timeout=10).whoami()
        print("plain http to the TLS port: %s" % cm2.exception)
        self.assertIn("https://", cm2.exception.hint)
        with self.assertRaises(ReyaAuthError) as cm3:
            self.client(api_key_file=None, api_key="rbk_0123456789abcdef_" + "x" * 43).whoami()
        self.assertEqual(cm3.exception.code, "UNAUTHORIZED")

    def test_rotating_the_key_ends_its_stream(self) -> None:
        rb = self.client(name="sdk-rotate")
        try:
            s = rb.create_session(name="py-remote", headless=True)
        except ReyaError as e:
            rb.close()
            if e.code == "BROWSER_NOT_FOUND":
                self.skipTest("no browser installed")
            raise
        stream = s.stream_events()
        items: List[Any] = []
        new_key = os.path.join(self.home, "sdk-rotated.key")
        self.run_cli("key", "rotate", "sdk-it", "--out", new_key)
        with self.assertRaises(ReyaAuthError) as cm:
            for it in stream:
                items.append(it)
        print("\nstream after rotation: %s; end_reason=%r" % (cm.exception.code, stream.end_reason))
        self.assertEqual(cm.exception.code, "UNAUTHORIZED")
        with self.assertRaises(ReyaAuthError):
            rb.whoami()  # the old secret is refused, and not retried
        # The new secret works. (The session stays leased to the first client, whose id is still
        # valid for the new secret; the service closes it when it stops.)
        with self.client(api_key_file=new_key, name="sdk-rotate-2") as rb2:
            self.assertEqual(rb2.whoami().credential, "key")
        os.replace(new_key, self.key_file)


if __name__ == "__main__":
    unittest.main()
