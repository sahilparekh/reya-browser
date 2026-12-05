"""Errors raised by the client.

Every failure is a :class:`ReyaError` carrying the service's stable ``code``, its ``message``
and its ``hint`` (what to do next). Failures that happen before the service answers use the
service's own codes where one fits (``SERVICE_UNAVAILABLE``, ``TIMEOUT``, ``CANCELLED``,
``UNAUTHORIZED``, ``SERVICE_VERSION_MISMATCH``); an answer that is not the service's JSON
envelope is ``BAD_RESPONSE``, the one code only this client uses.

Messages never contain the token, request bodies or headers.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Optional

if TYPE_CHECKING:
    from ._generated import Result

__all__ = [
    "BAD_RESPONSE",
    "ReyaCancelledError",
    "ReyaConnectionError",
    "ReyaError",
    "ReyaTimeoutError",
]

BAD_RESPONSE = "BAD_RESPONSE"
"""The answer was not the service's JSON envelope (this client's own code)."""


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
    """

    def __init__(
        self,
        code: str,
        message: str,
        hint: str = "",
        *,
        status: Optional[int] = None,
        result: Optional[Result] = None,
    ) -> None:
        self.code = code
        self.message = message
        self.hint = hint
        self.status = status
        self.result = result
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
    """The service could not be reached (code ``SERVICE_UNAVAILABLE``)."""


class ReyaTimeoutError(ReyaError):
    """The answer did not come in time (code ``TIMEOUT``). When the client's own timeout ran out,
    ``status`` is None and the request was abandoned, which makes the service cancel the call."""


class ReyaCancelledError(ReyaError):
    """The call was cancelled (code ``CANCELLED``): by a :class:`CancelToken`, or by the service."""
