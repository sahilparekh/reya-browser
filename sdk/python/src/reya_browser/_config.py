"""Where the service listens and where its agent token is, found the way the CLI finds them.

Nothing here writes a file or prints a token.
"""

from __future__ import annotations

import errno
import ipaddress
import json
import os
import re
import socket
import ssl
import stat
import sys
from typing import Any, Dict, Mapping, Optional, Tuple
from urllib.parse import urlsplit

from .errors import ReyaAuthError, ReyaError

DEFAULT_URL = "http://127.0.0.1:9333"
URL_ENV = "REYA_BROWSER_URL"
TOKEN_ENV = "REYA_BROWSER_API_TOKEN"
KEY_ENV = "REYA_BROWSER_KEY"
KEY_FILE_ENV = "REYA_BROWSER_KEY_FILE"
CA_FILE_ENV = "REYA_BROWSER_CA_FILE"
HOME_ENV = "REYA_BROWSER_HOME"
UNIX_PREFIX = "unix://"
TOKEN_FILE = "api-token"
MAX_TOKEN_FILE = 4 << 10

_APP = "reya-browser"


# An API key: rbk_, a 16-hex id, _, 43 base64url characters (256 random bits).
_KEY = re.compile(r"rbk_[0-9a-f]{16}_[A-Za-z0-9_-]{43}")


class Token:
    """A credential (the agent token or an API key), kept out of reprs, str() and logs.
    ``kind`` is "token" or "key"."""

    __slots__ = ("_value", "kind")

    def __init__(self, value: str, kind: str = "token") -> None:
        self._value = value
        self.kind = kind

    def reveal(self) -> str:
        return self._value

    def __repr__(self) -> str:
        return "Token(<hidden>)" if self.kind == "token" else "APIKey(<hidden>)"

    __str__ = __repr__


def _abs(p: Optional[str]) -> Optional[str]:
    return os.path.normpath(p) if p and os.path.isabs(p) else None


def data_dir(env: Mapping[str, str], platform: str = sys.platform, home: Optional[str] = None) -> Optional[str]:
    """The service's data directory (where it keeps api-token), or None on an unknown system."""
    h = _abs(env.get(HOME_ENV))
    if h:
        return h
    home = home or os.path.expanduser("~")
    if platform == "darwin":
        return os.path.join(home, "Library", "Application Support", _APP)
    if platform.startswith("linux"):
        base = _abs(env.get("XDG_DATA_HOME")) or os.path.join(home, ".local", "share")
        return os.path.join(base, _APP)
    return None


def run_dir(env: Mapping[str, str], platform: str = sys.platform, home: Optional[str] = None) -> Optional[str]:
    """The service's run directory (where it records the address it listens on), or None."""
    h = _abs(env.get(HOME_ENV))
    if h:
        return os.path.join(h, "run")
    data = data_dir(env, platform, home)
    if data is None:
        return None
    if platform.startswith("linux"):
        r = _abs(env.get("XDG_RUNTIME_DIR"))
        if r:
            return os.path.join(r, _APP)
    return os.path.join(data, "run")


def default_token_file(env: Optional[Mapping[str, str]] = None) -> Optional[str]:
    """Where the service writes the agent token by default."""
    d = data_dir(os.environ if env is None else env)
    return os.path.join(d, TOKEN_FILE) if d else None


def check_token(value: str, source: str) -> str:
    """The token with surrounding whitespace removed, refused unless it is one word of printable
    ASCII: anything else could not be sent in a header, or would add headers of its own. The
    error names where the token came from, never the token."""
    tok = value.strip() if isinstance(value, str) else ""
    if not tok:
        raise ReyaAuthError("UNAUTHORIZED", f"the {source} is empty")
    if any(not ("!" <= c <= "~") for c in tok):
        raise ReyaAuthError(
            "UNAUTHORIZED",
            f"the {source} holds a space, a line break, a control or a non-ASCII character",
            "A token or API key is one word; check what was passed (it is not shown here).",
        )
    return tok


def check_key(value: str, source: str) -> str:
    """An API key held to check_token's rules and to the key format (rbk_<16 hex>_<secret>);
    the error never shows it."""
    key = check_token(value, source)
    if not _KEY.fullmatch(key):
        raise ReyaAuthError(
            "UNAUTHORIZED",
            f"the {source} is not an API key",
            "An API key looks like rbk_<16 hex characters>_<43 characters>, as `reya-browser key create` prints it.",
        )
    return key


def read_token_file(path: str, what: str = "token file") -> str:
    """Read a token file as the service does: a regular file, not a symbolic link, readable by
    its owner only, owned by this user, holding one word. The file is opened without following
    a symbolic link and checked through the open descriptor, so it cannot be swapped between
    the check and the read. Errors name the file, never its contents."""
    def _token_file_error(path: str, problem: str, hint: str = "") -> ReyaError:
        return ReyaAuthError("UNAUTHORIZED", f"the {what} {path} {problem}", hint)

    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0)
    if not getattr(os, "O_NOFOLLOW", 0) and os.path.islink(path):
        raise _token_file_error(path, "is a symbolic link", "Use the file itself.")
    try:
        fd = os.open(path, flags)
    except FileNotFoundError:
        raise ReyaAuthError(
            "UNAUTHORIZED",
            f"no credential: the {what} {path} does not exist",
            "Start the service (reya-browser start), or pass token= or api_key_file=.",
        ) from None
    except OSError as e:
        if e.errno == errno.ELOOP or (e.errno == errno.EMLINK and os.path.islink(path)):
            raise _token_file_error(path, "is a symbolic link", "Use the file itself.") from None
        raise _token_file_error(path, f"cannot be read ({e.strerror})") from None
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise _token_file_error(path, "is not a regular file")
        if os.name == "posix":
            if st.st_mode & 0o077:
                raise _token_file_error(
                    path, f"is open to other users (mode {stat.S_IMODE(st.st_mode):#o})", "Make it 0600."
                )
            if hasattr(os, "geteuid") and st.st_uid != os.geteuid():
                raise _token_file_error(path, "belongs to another user")
        raw = b""
        try:
            while len(raw) <= MAX_TOKEN_FILE:
                part = os.read(fd, MAX_TOKEN_FILE + 1 - len(raw))
                if not part:
                    break
                raw += part
        except OSError as e:
            raise _token_file_error(path, f"cannot be read ({e.strerror})") from None
    finally:
        os.close(fd)
    if len(raw) > MAX_TOKEN_FILE:
        raise _token_file_error(path, "is too large to hold a token")
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        text = ""
    try:
        return check_token(text, f"{what} {path}")
    except ReyaError:
        raise _token_file_error(path, "does not hold a token or key") from None


def resolve_token(token: Optional[str], token_file: Optional[str], env: Optional[Mapping[str, str]] = None) -> Token:
    """The agent token alone (see resolve_credential)."""
    return resolve_credential(token=token, token_file=token_file, env=env)


def resolve_credential(
    *,
    token: Optional[str] = None,
    token_file: Optional[str] = None,
    api_key: Optional[str] = None,
    api_key_file: Optional[str] = None,
    env: Optional[Mapping[str, str]] = None,
) -> Token:
    """The credential to send, in this order:

    1. an argument: ``api_key``, ``api_key_file``, ``token`` or ``token_file`` (at most one);
    2. ``REYA_BROWSER_KEY_FILE``, then ``REYA_BROWSER_KEY`` (an API key);
    3. ``REYA_BROWSER_API_TOKEN`` (the agent token);
    4. the service's default token file (on the service's machine).

    Every source is held to the same rules; files are read like the service reads its own."""
    env = os.environ if env is None else env
    given = [n for n, v in (("api_key", api_key), ("api_key_file", api_key_file), ("token", token), ("token_file", token_file)) if v]
    if len(given) > 1:
        raise ReyaError("INVALID_PARAMS", "pass one credential: " + " or ".join(given), "An API key and the agent token are alternatives.")
    if api_key is not None:
        return Token(check_key(api_key, "API key passed"), "key")
    if api_key_file:
        return Token(check_key(read_token_file(api_key_file, "API key file"), "API key file " + api_key_file), "key")
    if token is not None:
        return Token(check_token(token, "token passed"))
    if token_file:
        return Token(read_token_file(token_file))
    kf = env.get(KEY_FILE_ENV, "").strip()
    if kf:
        return Token(check_key(read_token_file(kf, "API key file"), f"API key file {kf} ({KEY_FILE_ENV})"), "key")
    kv = env.get(KEY_ENV, "")
    if kv.strip():
        return Token(check_key(kv, "API key in " + KEY_ENV), "key")
    v = env.get(TOKEN_ENV, "")
    if v.strip():
        return Token(check_token(v, "token in " + TOKEN_ENV))
    path = default_token_file(env)
    if path is None:
        raise ReyaAuthError(
            "UNAUTHORIZED",
            "no credential, and this system has no default token file",
            "Pass api_key_file= or token=, or set REYA_BROWSER_KEY_FILE or REYA_BROWSER_API_TOKEN.",
        )
    return Token(read_token_file(path))


def tls_context(ca_file: Optional[str], env: Optional[Mapping[str, str]] = None) -> ssl.SSLContext:
    """The TLS settings for https:// URLs: the system's trusted certificates, plus those in
    ``ca_file`` (else ``REYA_BROWSER_CA_FILE``); TLS 1.2 or later; the host name is always
    verified. There is no way to turn verification off."""
    env = os.environ if env is None else env
    ca = ca_file or env.get(CA_FILE_ENV, "").strip() or None
    ctx = ssl.create_default_context()
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    if ca:
        try:
            ctx.load_verify_locations(cafile=ca)
        except (OSError, ssl.SSLError, ValueError):
            raise ReyaError(
                "INVALID_PARAMS",
                f"the CA file {ca} cannot be read or holds no PEM certificate",
                "Pass the PEM file of the certificate authority that signed the service's certificate.",
            ) from None
    return ctx


def is_loopback(host: str) -> bool:
    """Whether a host name or address is this machine's loopback."""
    h = host.strip("[]").lower()
    if h == "localhost" or h.endswith(".localhost"):
        return True
    try:
        return ipaddress.ip_address(h).is_loopback
    except ValueError:
        return False


def socket_path(url: str) -> Optional[str]:
    """The Unix socket a resolved base URL names (unix:///abs/path), or None for a TCP URL."""
    return url[len(UNIX_PREFIX):] if url.startswith(UNIX_PREFIX) else None


def _unix_url(url: str) -> str:
    """A unix:// URL checked and normalised. The path is taken as written (no percent-decoding),
    so it may hold spaces."""
    path = url[len(UNIX_PREFIX):] if url.startswith(UNIX_PREFIX) else ""
    if not path.startswith("/"):
        raise ReyaError(
            "INVALID_PARAMS",
            "a unix: base URL must be unix:// followed by the socket's absolute path",
            "For example unix:///run/user/1000/reya-browser/rb.sock.",
        )
    if not hasattr(socket, "AF_UNIX"):
        raise ReyaError("INVALID_PARAMS", "this system has no Unix sockets", "Use the service's http:// or https:// address.")
    return UNIX_PREFIX + os.path.normpath(path)


def _recorded_state(env: Mapping[str, str]) -> Optional[Dict[str, Any]]:
    """What the running service recorded in its run directory, or None."""
    d = run_dir(env)
    if not d:
        return None
    try:
        with open(os.path.join(d, "daemon.json"), "rb") as f:
            state = json.loads(f.read(64 << 10))
    except (OSError, ValueError):
        return None
    return state if isinstance(state, dict) else None


def _recorded_socket(env: Mapping[str, str]) -> Optional[str]:
    """The Unix socket the running service recorded, as a unix:// URL, when it is there and this
    user may connect to it. A request over it is local whatever server.trusted_proxies lists."""
    state = _recorded_state(env)
    path = state.get("socket") if state else None
    if not isinstance(path, str) or not os.path.isabs(path) or not hasattr(socket, "AF_UNIX"):
        return None
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in path):
        return None
    try:
        if not stat.S_ISSOCK(os.stat(path).st_mode) or not os.access(path, os.R_OK | os.W_OK):
            return None
    except OSError:
        return None
    return UNIX_PREFIX + os.path.normpath(path)


def _recorded_url(env: Mapping[str, str], insecure: bool = False) -> Optional[str]:
    """The TCP address the running service recorded in its run directory, as a URL. Only a
    loopback address is taken, unless plain HTTP to other hosts is allowed. (The record does not
    say whether the listener uses TLS: with TLS, pass the https:// URL.)"""
    state = _recorded_state(env)
    addr = state.get("http") if state else None
    if not isinstance(addr, str) or not addr:
        return None
    host, _, port = addr.rpartition(":")
    host = host.strip("[]")
    if not port.isdigit():
        return None
    if host in ("", "0.0.0.0"):
        host = "127.0.0.1"
    elif host == "::":
        host = "::1"
    if not insecure and not is_loopback(host):
        return None
    if ":" in host:
        host = f"[{host}]"
    return f"http://{host}:{port}"


def resolve_url(
    base_url: Optional[str], env: Optional[Mapping[str, str]] = None, *, dangerously_allow_insecure_http: bool = False
) -> str:
    """The base URL from the argument, else REYA_BROWSER_URL, else what the running service
    recorded (its Unix socket, else its TCP address), else http://127.0.0.1:9333.

    ``unix:///abs/path/rb.sock`` names the service's Unix socket: a request over it is local, and
    the socket file's permissions guard it. Plain http:// is accepted for a loopback host only (the token or key would cross the network
    in clear text otherwise; the service answers TLS_REQUIRED to that too), unless
    ``dangerously_allow_insecure_http`` is set. Errors never echo the URL."""
    env = os.environ if env is None else env
    insecure = dangerously_allow_insecure_http
    url = base_url or env.get(URL_ENV) or _recorded_socket(env) or _recorded_url(env, insecure) or DEFAULT_URL
    if isinstance(url, str) and url.startswith("unix:"):
        # A socket path may hold spaces (macOS: ~/Library/Application Support/...).
        if any(ord(c) < 0x20 or ord(c) == 0x7F for c in url):
            raise ReyaError("INVALID_PARAMS", "the base URL holds a control character")
        return _unix_url(url)
    if not isinstance(url, str) or any(c.isspace() or ord(c) < 0x20 or ord(c) == 0x7F for c in url):
        raise ReyaError("INVALID_PARAMS", "the base URL holds a space or a control character")
    url = url.rstrip("/")
    if url.endswith("/v1"):
        url = url[: -len("/v1")]
    parts = urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise ReyaError("INVALID_PARAMS", "the base URL must be http://host:port or https://host:port")
    if parts.username or parts.password:
        raise ReyaError("INVALID_PARAMS", "the base URL must not carry a user name or password")
    if parts.query or parts.fragment:
        raise ReyaError("INVALID_PARAMS", "the base URL must not carry a query or fragment")
    try:
        parts.port
    except ValueError:
        raise ReyaError("INVALID_PARAMS", "the base URL's port is not a number from 1 to 65535") from None
    if parts.scheme == "http" and not insecure and not is_loopback(parts.hostname):
        raise ReyaAuthError(
            "TLS_REQUIRED",
            "the base URL is plain http:// to a host that is not this machine: the token or API key would cross the network unencrypted",
            "Use https:// (the service's TLS, server.tls_cert). Only on a network you fully trust: dangerously_allow_insecure_http=True.",
        )
    return url


def split_url(url: str) -> Tuple[str, str, int, str]:
    """(scheme, host, port, path prefix) of a resolved base URL. A unix:// URL gives the scheme
    "unix" and the host "localhost" (the Host header to send: the service ignores it there)."""
    if socket_path(url) is not None:
        return "unix", "localhost", 0, ""
    p = urlsplit(url)
    port = p.port or (443 if p.scheme == "https" else 80)
    return p.scheme, p.hostname or "127.0.0.1", port, p.path.rstrip("/")
