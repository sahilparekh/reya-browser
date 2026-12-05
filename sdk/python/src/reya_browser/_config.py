"""Where the service listens and where its agent token is, found the way the CLI finds them.

Nothing here writes a file or prints a token.
"""

from __future__ import annotations

import errno
import ipaddress
import json
import os
import stat
import sys
from typing import Mapping, Optional, Tuple
from urllib.parse import urlsplit

from .errors import ReyaError

DEFAULT_URL = "http://127.0.0.1:9333"
URL_ENV = "REYA_BROWSER_URL"
TOKEN_ENV = "REYA_BROWSER_API_TOKEN"
HOME_ENV = "REYA_BROWSER_HOME"
TOKEN_FILE = "api-token"
MAX_TOKEN_FILE = 4 << 10

_APP = "reya-browser"


class Token:
    """The agent token, kept out of reprs, str() and logs."""

    __slots__ = ("_value",)

    def __init__(self, value: str) -> None:
        self._value = value

    def reveal(self) -> str:
        return self._value

    def __repr__(self) -> str:
        return "Token(<hidden>)"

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
        raise ReyaError("UNAUTHORIZED", f"the token {source} is empty")
    if any(not ("!" <= c <= "~") for c in tok):
        raise ReyaError(
            "UNAUTHORIZED",
            f"the token {source} holds a space, a line break, a control or a non-ASCII character",
            "An agent token is one word; check what was passed (it is not shown here).",
        )
    return tok


def _token_file_error(path: str, what: str, hint: str = "") -> ReyaError:
    return ReyaError("UNAUTHORIZED", f"the token file {path} {what}", hint)


def read_token_file(path: str) -> str:
    """Read a token file as the service does: a regular file, not a symbolic link, readable by
    its owner only, owned by this user, holding one word. The file is opened without following
    a symbolic link and checked through the open descriptor, so it cannot be swapped between
    the check and the read. Errors name the file, never its contents."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0)
    if not getattr(os, "O_NOFOLLOW", 0) and os.path.islink(path):
        raise _token_file_error(path, "is a symbolic link", "Use the file itself.")
    try:
        fd = os.open(path, flags)
    except FileNotFoundError:
        raise ReyaError(
            "UNAUTHORIZED",
            f"no agent token: the token file {path} does not exist",
            "Start the service (reya-browser start), pass token=, or set REYA_BROWSER_API_TOKEN.",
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
        return check_token(text, f"in {path}")
    except ReyaError:
        raise _token_file_error(path, "does not hold a token") from None


def resolve_token(token: Optional[str], token_file: Optional[str], env: Optional[Mapping[str, str]] = None) -> Token:
    """The token from the argument, else the token file argument, else REYA_BROWSER_API_TOKEN,
    else the service's default token file. Every source is held to the same rules."""
    env = os.environ if env is None else env
    if token is not None:
        return Token(check_token(token, "passed"))
    if token_file:
        return Token(read_token_file(token_file))
    v = env.get(TOKEN_ENV, "")
    if v.strip():
        return Token(check_token(v, "in " + TOKEN_ENV))
    path = default_token_file(env)
    if path is None:
        raise ReyaError(
            "UNAUTHORIZED",
            "no agent token, and this system has no default token file",
            "Pass token= or set REYA_BROWSER_API_TOKEN.",
        )
    return Token(read_token_file(path))


def is_loopback(host: str) -> bool:
    """Whether a host name or address is this machine's loopback."""
    h = host.strip("[]").lower()
    if h == "localhost" or h.endswith(".localhost"):
        return True
    try:
        return ipaddress.ip_address(h).is_loopback
    except ValueError:
        return False


def _recorded_url(env: Mapping[str, str], allow_remote_http: bool = False) -> Optional[str]:
    """The TCP address the running service recorded in its run directory, as a URL. Only a
    loopback address is taken, unless remote plain-HTTP addresses are allowed."""
    d = run_dir(env)
    if not d:
        return None
    try:
        with open(os.path.join(d, "daemon.json"), "rb") as f:
            state = json.loads(f.read(64 << 10))
    except (OSError, ValueError):
        return None
    addr = state.get("http") if isinstance(state, dict) else None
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
    if not allow_remote_http and not is_loopback(host):
        return None
    if ":" in host:
        host = f"[{host}]"
    return f"http://{host}:{port}"


def resolve_url(base_url: Optional[str], env: Optional[Mapping[str, str]] = None, *, allow_remote_http: bool = False) -> str:
    """The base URL from the argument, else REYA_BROWSER_URL, else the address the running
    service recorded, else http://127.0.0.1:9333.

    Plain http:// is accepted for a loopback host only (the token would cross the network in
    clear text otherwise), unless ``allow_remote_http`` is set. Errors never echo the URL."""
    env = os.environ if env is None else env
    url = base_url or env.get(URL_ENV) or _recorded_url(env, allow_remote_http) or DEFAULT_URL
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
    if parts.scheme == "http" and not allow_remote_http and not is_loopback(parts.hostname):
        raise ReyaError(
            "INVALID_PARAMS",
            "the base URL is plain http:// to a host that is not this machine: the agent token would cross the network unencrypted",
            "Use https://, or pass allow_remote_http=True if the network is trusted.",
        )
    return url


def split_url(url: str) -> Tuple[str, str, int, str]:
    """(scheme, host, port, path prefix) of a resolved base URL."""
    p = urlsplit(url)
    port = p.port or (443 if p.scheme == "https" else 80)
    return p.scheme, p.hostname or "127.0.0.1", port, p.path.rstrip("/")
