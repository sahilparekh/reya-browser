"""Errors raised by the client.

Every failure is a :class:`ReyaError` carrying the service's stable ``code``, its ``message``
and its ``hint`` (what to do next). Failures that happen before the service answers use the
service's own codes where one fits (``SERVICE_UNAVAILABLE``, ``TIMEOUT``, ``CANCELLED``,
``UNAUTHORIZED``, ``TLS_REQUIRED``, ``SERVICE_VERSION_MISMATCH``). Two codes are this
client's own: ``BAD_RESPONSE`` (an answer that is not the service's JSON envelope) and
``TLS_UNTRUSTED`` (the service's certificate could not be verified).

Subclasses group codes a caller usually handles alike: :class:`ReyaAuthError` (the credential
or the transport was refused), :class:`ReyaRateLimitError` (over a limit; ``retry_after`` says
how long to wait when the service said), :class:`ReyaForbiddenError` (the API key may not use
that profile or secret).

Messages never contain the token, the API key, request bodies or headers.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Optional

if TYPE_CHECKING:
    from ._generated import Result

__all__ = [
    "AUTH_CODES",
    "BAD_RESPONSE",
    "FORBIDDEN_CODES",
    "LIMIT_CODES",
    "TLS_UNTRUSTED",
    "ReyaAuthError",
    "ReyaCancelledError",
    "ReyaConnectionError",
    "ReyaError",
    "ReyaForbiddenError",
    "ReyaRateLimitError",
    "ReyaTimeoutError",
]

BAD_RESPONSE = "BAD_RESPONSE"
"""The answer was not the service's JSON envelope (this client's own code)."""

TLS_UNTRUSTED = "TLS_UNTRUSTED"
"""The service's TLS certificate could not be verified (this client's own code)."""

AUTH_CODES = frozenset({"UNAUTHORIZED", "AUTH_LOCKED", "TLS_REQUIRED", "REMOTE_KEY_REQUIRED", "OPERATOR_LOCAL_ONLY"})
"""Codes of :class:`ReyaAuthError`."""

LIMIT_CODES = frozenset({"RATE_LIMITED", "API_BUSY", "SESSION_LIMIT"})
"""Codes of :class:`ReyaRateLimitError`."""

FORBIDDEN_CODES = frozenset({"PROFILE_NOT_ALLOWED", "SECRET_NOT_ALLOWED"})
"""Codes of :class:`ReyaForbiddenError`."""


class ReyaError(Exception):
    """A call failed: the service refused it, the tool reported an error, or the request did
    not complete.

    Attributes:
        code: Stable UPPER_SNAKE code to branch on (see ``ErrorCode``).
        message: What went wrong.
        hint: What to do next, or "".
        status: The HTTP status, or None when the service did not answer.
        result: The whole result envelope when the service sent one (its notices, the page it
            was on), else None.
        retry_after: Seconds the service asked to wait before trying again (``Retry-After``,
            sent with RATE_LIMITED and AUTH_LOCKED), else None.
    """

    def __init__(
        self,
        code: str,
        message: str,
        hint: str = "",
        *,
        status: Optional[int] = None,
        result: Optional[Result] = None,
        retry_after: Optional[float] = None,
    ) -> None:
        self.code = code
        self.message = message
        self.hint = hint
        self.status = status
        self.result = result
        self.retry_after = retry_after
        super().__init__(self._text())

    def _text(self) -> str:
        s = f"{self.code}: {self.message}"
        if self.hint:
            s += f" (hint: {self.hint})"
        return s

    def __str__(self) -> str:
        return self._text()

    def __repr__(self) -> str:
        return f"{type(self).__name__}(code={self.code!r}, message={self.message!r}, status={self.status!r})"


class ReyaConnectionError(ReyaError):
    """The service could not be reached (code ``SERVICE_UNAVAILABLE``), or its TLS certificate
    could not be verified (code ``TLS_UNTRUSTED``)."""


class ReyaTimeoutError(ReyaError):
    """The answer did not come in time (code ``TIMEOUT``). When the client's own timeout ran out,
    ``status`` is None and the request was abandoned, which makes the service cancel the call."""


class ReyaCancelledError(ReyaError):
    """The call was cancelled (code ``CANCELLED``): by a :class:`CancelToken`, or by the service."""


class ReyaAuthError(ReyaError):
    """The credential or the transport was refused: ``UNAUTHORIZED`` (unknown, wrong, revoked or
    expired; the service does not say which), ``AUTH_LOCKED`` (too many refused credentials from
    this address; see ``retry_after``), ``TLS_REQUIRED`` (plain HTTP from another machine),
    ``REMOTE_KEY_REQUIRED`` (the agent token from another machine: use an API key),
    ``OPERATOR_LOCAL_ONLY``. This client never retries these."""


class ReyaRateLimitError(ReyaError):
    """Over a limit: ``RATE_LIMITED`` (the API key's request budget; ``retry_after`` says when to
    retry), ``API_BUSY`` or ``SESSION_LIMIT`` (the key's or the service's share of clients,
    streams or sessions)."""


class ReyaForbiddenError(ReyaError):
    """The API key may not use this profile (``PROFILE_NOT_ALLOWED``) or secret
    (``SECRET_NOT_ALLOWED``); ``GET /v1/auth`` (``whoami()``) lists what it may use."""


def error_class(code: str) -> "type[ReyaError]":
    """The ReyaError subclass for a code."""
    if code == "TIMEOUT":
        return ReyaTimeoutError
    if code == "CANCELLED":
        return ReyaCancelledError
    if code in ("SERVICE_UNAVAILABLE", TLS_UNTRUSTED):
        return ReyaConnectionError
    if code in AUTH_CODES:
        return ReyaAuthError
    if code in LIMIT_CODES:
        return ReyaRateLimitError
    if code in FORBIDDEN_CODES:
        return ReyaForbiddenError
    return ReyaError
