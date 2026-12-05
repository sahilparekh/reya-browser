"""Finding the service and its token; secret placeholders; the generated surface."""

from __future__ import annotations

import inspect
import json
import os
import re
import shutil
import sys
import tempfile
import unittest
from typing import Any, Dict

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))

from reya_browser import (  # noqa: E402
    TOOL_NAMES,
    AsyncClient,
    AsyncSession,
    Client,
    ReyaError,
    Session,
    __version__,
    secret_ref,
    totp_ref,
)
from reya_browser._config import (  # noqa: E402
    data_dir,
    read_token_file,
    resolve_token,
    resolve_url,
    run_dir,
)

ROOT = os.path.join(os.path.dirname(__file__), "..")
CATALOG = os.path.join(ROOT, "..", "catalog.json")


class ConfigTest(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.mkdtemp(prefix="rbsdk-")
        os.chmod(self.dir, 0o700)
        self.addCleanup(shutil.rmtree, self.dir, True)

    def write(self, name: str, text: str, mode: int = 0o600) -> str:
        p = os.path.join(self.dir, name)
        with open(p, "w") as f:
            f.write(text)
        os.chmod(p, mode)
        return p

    def test_dirs(self) -> None:
        self.assertEqual(data_dir({"REYA_BROWSER_HOME": "/h"}, "linux"), "/h")
        self.assertEqual(run_dir({"REYA_BROWSER_HOME": "/h"}, "darwin"), "/h/run")
        self.assertEqual(data_dir({}, "darwin", "/u"), "/u/Library/Application Support/reya-browser")
        self.assertEqual(data_dir({}, "linux", "/u"), "/u/.local/share/reya-browser")
        self.assertEqual(data_dir({"XDG_DATA_HOME": "/x"}, "linux", "/u"), "/x/reya-browser")
        self.assertEqual(data_dir({"XDG_DATA_HOME": "rel"}, "linux", "/u"), "/u/.local/share/reya-browser")
        self.assertEqual(run_dir({"XDG_RUNTIME_DIR": "/r"}, "linux", "/u"), "/r/reya-browser")
        self.assertEqual(run_dir({}, "linux", "/u"), "/u/.local/share/reya-browser/run")
        self.assertIsNone(data_dir({}, "win32", "/u"))

    def test_url_precedence(self) -> None:
        env: Dict[str, str] = {"REYA_BROWSER_HOME": self.dir}
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:9333")
        os.mkdir(os.path.join(self.dir, "run"))
        with open(os.path.join(self.dir, "run", "daemon.json"), "w") as f:
            json.dump({"pid": 1, "http": "127.0.0.1:41234"}, f)
        self.assertEqual(resolve_url(None, env), "http://127.0.0.1:41234")
        with open(os.path.join(self.dir, "run", "daemon.json"), "w") as f:
            json.dump({"http": "[::]:5"}, f)
        self.assertEqual(resolve_url(None, env), "http://[::1]:5")
        env["REYA_BROWSER_URL"] = "http://localhost:1/"
        self.assertEqual(resolve_url(None, env), "http://localhost:1")
        self.assertEqual(resolve_url("http://127.0.0.1:2/v1", env), "http://127.0.0.1:2")
        for bad in ["ftp://x", "http://user:pw@127.0.0.1:1", "http://127.0.0.1:1/?q=1", "127.0.0.1:9333"]:
            with self.assertRaises(ReyaError):
                resolve_url(bad, env)

    def test_token_precedence(self) -> None:
        self.write("api-token", "tok-FILE-0123456789\n")
        env = {"REYA_BROWSER_HOME": self.dir}
        self.assertEqual(resolve_token(None, None, env).reveal(), "tok-FILE-0123456789")
        env["REYA_BROWSER_API_TOKEN"] = "tok-ENV-0123456789"
        self.assertEqual(resolve_token(None, None, env).reveal(), "tok-ENV-0123456789")
        other = self.write("other", "tok-OTHER-0123456789")
        self.assertEqual(resolve_token(None, other, env).reveal(), "tok-OTHER-0123456789")
        self.assertEqual(resolve_token("tok-ARG-0123456789", None, env).reveal(), "tok-ARG-0123456789")
        with self.assertRaises(ReyaError):  # two explicit credentials are a mistake, not a precedence
            resolve_token("tok-ARG-0123456789", other, env)
        self.assertNotIn("tok-", repr(resolve_token(None, None, env)))

    def test_token_file_checks_never_echo_contents(self) -> None:
        cases = {
            "open": self.write("open", "tok-OPEN-0123456789", 0o644),
            "words": self.write("words", "tok-TWO-0123 tok-WORDS-4567"),
            "empty": self.write("empty", "  \n"),
        }
        link = os.path.join(self.dir, "link")
        os.symlink(cases["empty"], link)
        cases["link"] = link
        cases["dir"] = self.dir
        cases["missing"] = os.path.join(self.dir, "nope")
        for name, path in cases.items():
            with self.assertRaises(ReyaError, msg=name) as cm:
                read_token_file(path)
            self.assertEqual(cm.exception.code, "UNAUTHORIZED")
            self.assertNotIn("tok-", str(cm.exception), name)
        self.assertIn("0o644", str(self.capture(cases["open"])))

    def capture(self, path: str) -> ReyaError:
        try:
            read_token_file(path)
        except ReyaError as e:
            return e
        raise AssertionError("no error")

    def test_missing_default_token(self) -> None:
        with self.assertRaises(ReyaError) as cm:
            resolve_token(None, None, {"REYA_BROWSER_HOME": self.dir})
        self.assertIn("api-token", str(cm.exception))


class SecretRefTest(unittest.TestCase):
    def test_placeholders(self) -> None:
        self.assertEqual(secret_ref("ACME_PASS"), "<secret>ACME_PASS</secret>")
        self.assertEqual(secret_ref("ACME_LOGIN", "password"), "<secret>ACME_LOGIN.password</secret>")
        self.assertEqual(totp_ref("ACME_2FA"), "<totp>ACME_2FA</totp>")

    def test_a_value_is_refused_and_not_echoed(self) -> None:
        for bad in ["hunter2-Value!", "acme pass", "Q", "1QZ", "Z" * 65]:
            with self.assertRaises(ReyaError) as cm:
                secret_ref(bad)
            self.assertNotIn(bad, str(cm.exception))
        with self.assertRaises(ReyaError):
            secret_ref("ACME", "token")


def _schema_props(tool: Dict[str, Any]) -> Dict[str, Any]:
    props: Dict[str, Any] = tool["inputSchema"].get("properties") or {}
    return props


class GeneratedSurfaceTest(unittest.TestCase):
    """The methods match the catalog the service serves (sdk/catalog.json)."""

    @classmethod
    def setUpClass(cls) -> None:
        with open(CATALOG) as f:
            cls.catalog = json.load(f)

    def params(self, fn: Any) -> Dict[str, inspect.Parameter]:
        ps = dict(inspect.signature(fn).parameters)
        for k in ("self", "timeout", "cancel"):
            ps.pop(k, None)
        return ps

    def test_every_tool_is_a_method_with_its_parameters(self) -> None:
        tools = self.catalog["tools"]
        self.assertEqual(tuple(t["name"] for t in tools), TOOL_NAMES)
        for t in tools:
            props = _schema_props(t)
            required = set(t["inputSchema"].get("required") or [])
            want = {(p + "_" if p in ("for", "from", "in", "is", "class") else p) for p in props}
            for cls in (Client, AsyncClient):
                ps = self.params(getattr(cls, t["name"]))
                self.assertEqual(set(ps), want, f"{cls.__name__}.{t['name']}")
                for name, p in ps.items():
                    self.assertEqual(p.kind, inspect.Parameter.KEYWORD_ONLY)
                    self.assertEqual(p.default is inspect.Parameter.empty, name.rstrip("_") in required, name)
            if "session" in props:
                for scls in (Session, AsyncSession):
                    ps = self.params(getattr(scls, t["name"]))
                    self.assertEqual(set(ps), want - {"session"}, f"{scls.__name__}.{t['name']}")
            self.assertTrue((getattr(Client, t["name"]).__doc__ or "").startswith(t["description"][:40]))

    def test_no_operator_routes(self) -> None:
        public = {n for n in dir(Client) if not n.startswith("_")}
        for word in ("secret_provide", "takeover", "dashboard", "webhook", "shutdown", "put_secrets", "recordings"):
            self.assertFalse([n for n in public if word in n], word)

    def test_version_matches_pyproject(self) -> None:
        with open(os.path.join(ROOT, "pyproject.toml")) as f:
            m = re.search(r'^version = "([^"]+)"', f.read(), re.M)
        assert m is not None
        self.assertEqual(m.group(1), __version__)


if __name__ == "__main__":
    unittest.main()
