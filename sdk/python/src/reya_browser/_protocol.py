"""The parts of the HTTP API both clients share: headers, the envelope, event streams."""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from typing import Any, Dict, Iterable, List, Mapping, Optional, Tuple, Type, Union
from urllib.parse import quote, urlencode

from ._config import Token
from ._generated import API_VERSION, CLIENT_HEADER, TOOL_NAMES, Result
from .errors import (
    BAD_RESPONSE,
    ReyaAuthError,
    ReyaError,
    error_class,
)

__version__ = "0.1.1"

USER_AGENT = f"reya-browser-python/{__version__}"

_TOOLS = frozenset(TOOL_NAMES)
# How the service names sessions (ids such as s_abcdef are of the same form) and clients.
_SESSION = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}")
_CLIENT_ID = re.compile(r"[A-Za-z0-9_-]{1,128}")
_HEADER_UNSAFE = re.compile(r"[\x00-\x1f\x7f]")


def check_tool_name(tool: str) -> str:
    """Refuse anything but a tool this client knows, so call() cannot reach other routes. The
    argument is not echoed."""
    if not isinstance(tool, str) or tool not in _TOOLS:
        raise ReyaError(
            "INVALID_PARAMS",
            "not the name of a tool this client knows",
            "Tool names are listed in TOOL_NAMES, such as open or click.",
        )
    return tool


def check_session(name: str) -> str:
    """Refuse a session reference the service could not have issued or accepted (1-64 letters,
    digits, '_' or '-', starting with a letter or digit), so it cannot change a request's path."""
    if not isinstance(name, str) or not _SESSION.fullmatch(name):
        raise ReyaError(
            "INVALID_PARAMS",
            "not a session id or name",
            "A session is named by its id (s_xxxxxx) or by 1-64 letters, digits, '_' or '-'.",
        )
    return name


def check_client_id(cid: object) -> str:
    """The client id the service issued, refused unless it is a plain word."""
    if not isinstance(cid, str) or not _CLIENT_ID.fullmatch(cid):
        raise ReyaError(BAD_RESPONSE, "the service did not issue a usable client id")
    return cid


def check_header_values(hdrs: Mapping[str, str]) -> None:
    """Refuse header names or values holding a control character (a line break would start a
    header of its own). Neither is echoed."""
    for k, v in hdrs.items():
        if _HEADER_UNSAFE.search(k) or _HEADER_UNSAFE.search(v):
            raise ReyaError("INVALID_PARAMS", "a request header holds a line break or a control character")


def headers(token: Token, client_id: Optional[str], *, body: bool, accept: str = "application/json") -> Dict[str, str]:
    h = {"Authorization": "Bearer " + token.reveal(), "Accept": accept, "User-Agent": USER_AGENT}
    if body:
        h["Content-Type"] = "application/json"
    if client_id:
        h[CLIENT_HEADER] = check_client_id(client_id)
    check_header_values(h)
    return h


def encode(args: Optional[Mapping[str, Any]]) -> Optional[bytes]:
    if args is None:
        return None
    return json.dumps(args, ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def check_api(status: int, hdrs: Mapping[str, str]) -> None:
    v = hdrs.get("x-rb-api")
    if v is not None and v.strip() != str(API_VERSION):
        raise ReyaError(
            "SERVICE_VERSION_MISMATCH",
            f"the service speaks API version {v.strip()}, this client {API_VERSION}",
            "Use the client release that matches the service.",
            status=status,
        )


def retry_after(hdrs: Mapping[str, str], data: Any) -> Optional[float]:
    """Seconds to wait from Retry-After (whole seconds, as the service sends), else from the
    result's retry_after_s."""
    v = hdrs.get("retry-after", "").strip()
    if v.isdigit():
        return float(int(v))
    if isinstance(data, dict):
        d = data.get("retry_after_s")
        if isinstance(d, (int, float)) and not isinstance(d, bool) and d >= 0:
            return float(d)
    return None


# A TLS listener answers a plain-HTTP request with this text.
_PLAIN_TO_TLS = b"HTTP request to an HTTPS server"


def decode_json(status: int, hdrs: Mapping[str, str], body: bytes) -> Dict[str, Any]:
    check_api(status, hdrs)
    try:
        d = json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        d = None
    if not isinstance(d, dict):
        ctype = hdrs.get("content-type", "")
        if _PLAIN_TO_TLS in body[:512]:
            raise ReyaError(
                BAD_RESPONSE,
                "the service expects TLS, and the base URL is plain http://",
                "Use the https:// URL, with ca_file= (or REYA_BROWSER_CA_FILE) if its certificate is not publicly trusted.",
                status=status,
            )
        raise ReyaError(
            BAD_RESPONSE,
            f"the answer (HTTP {status}, {ctype or 'no content type'}) is not the service's JSON envelope",
            "Check that the base URL points at reya-browser.",
            status=status,
        )
    return d


def decode(status: int, hdrs: Mapping[str, str], body: bytes) -> Result:
    """Turn an answer into a Result, or raise the error it carries."""
    d = decode_json(status, hdrs, body)
    if "ok" not in d:
        raise ReyaError(BAD_RESPONSE, f"the answer (HTTP {status}) has no ok field", status=status)
    res = Result.from_json(d)
    if res.ok and res.error is None:
        return res
    err = res.error
    code = (err.code if err else "") or hdrs.get("x-reya-error", "") or "INTERNAL"
    message = (err.message if err else "") or f"the call failed (HTTP {status})"
    hint = (err.hint or "") if err else ""
    raise error_class(code)(code, message, hint, status=status, result=res, retry_after=retry_after(hdrs, res.data))


# The reason the service gives when it ends a stream because the API key it was opened with was
# revoked, rotated or expired.
KEY_GONE = "key no longer valid"


def key_gone_error() -> ReyaAuthError:
    return ReyaAuthError(
        "UNAUTHORIZED",
        "the event stream ended: the API key it was opened with is no longer valid (revoked, rotated or expired)",
        "Get the current key from the operator and open a new stream; this client does not reconnect on its own.",
    )


def tool_path(tool: str) -> str:
    return "/v1/" + check_tool_name(tool)


def stream_path(
    session: str, types: Union[str, Iterable[str], None], tab: Optional[str], since: Optional[int]
) -> str:
    check_session(session)
    q: List[Tuple[str, str]] = []
    if isinstance(types, str):
        types = [types]
    if types:
        q.append(("types", ",".join(types)))
    if tab:
        q.append(("tab", tab))
    if since is not None:
        q.append(("since", str(int(since))))
    path = "/v1/sessions/" + quote(session, safe="") + "/events"
    return path + ("?" + urlencode(q) if q else "")


# ---- event streams ----


@dataclass(frozen=True)
class Event:
    """One event of a session's event stream."""

    #: The event's sequence number; pass it as since= to resume after it.
    seq: int
    #: The session's id.
    session: str
    #: A dotted type such as tab.opened or download.done.
    type: str
    #: When the service stored it (RFC 3339).
    ts: str
    #: The tab it concerns, if any.
    tab: Optional[str] = None
    #: The event's own payload.
    data: Any = None
    raw: Dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


@dataclass(frozen=True)
class Gap:
    """Events were lost between the cursor and ``oldest`` (they left the service's retention)."""

    oldest: int
    dropped: Optional[int] = None
    raw: Dict[str, Any] = field(default_factory=dict, repr=False, compare=False)


StreamItem = Union[Event, Gap]


class SSEParser:
    """Turns the lines of a text/event-stream into stream items. ``end_reason`` is set when the
    service ends the stream."""

    def __init__(self) -> None:
        self._event = ""
        self._data: List[str] = []
        self.last_id: Optional[str] = None
        self.end_reason: Optional[str] = None

    def feed(self, line: str) -> Optional[StreamItem]:
        """Feed one line (without its line break); returns an item when one is complete."""
        if line == "":
            return self._dispatch()
        if line.startswith(":"):
            return None
        name, _, value = line.partition(":")
        if value.startswith(" "):
            value = value[1:]
        if name == "event":
            self._event = value
        elif name == "data":
            self._data.append(value)
        elif name == "id":
            self.last_id = value
        return None

    def _dispatch(self) -> Optional[StreamItem]:
        name, data = self._event or "message", "\n".join(self._data)
        self._event, self._data = "", []
        if not data:
            return None
        try:
            d = json.loads(data)
        except ValueError:
            raise ReyaError(BAD_RESPONSE, "an event stream message is not JSON") from None
        if not isinstance(d, dict):
            raise ReyaError(BAD_RESPONSE, "an event stream message is not a JSON object")
        if name == "end":
            self.end_reason = str(d.get("reason") or "ended")
            return None
        if name == "gap":
            return Gap(oldest=int(d.get("oldest") or 0), dropped=d.get("dropped"), raw=d)
        if name != "message":
            return None
        return Event(
            seq=int(d.get("seq") or 0),
            session=str(d.get("session") or ""),
            type=str(d.get("type") or ""),
            ts=str(d.get("ts") or ""),
            tab=d.get("tab") or None,
            data=d.get("data"),
            raw=d,
        )
