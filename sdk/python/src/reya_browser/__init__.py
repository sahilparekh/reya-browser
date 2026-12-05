"""Python client for the Reya Browser agent API.

>>> from reya_browser import Client
>>> with Client() as rb:                                   # doctest: +SKIP
...     s = rb.create_session(name="demo", headless=True)
...     r = s.open(url="https://example.com")
...     print(r.title, r.snapshot.text if r.snapshot else "")

Every tool the service serves is a method with typed keyword arguments (generated from the
service's own tool catalog); every call returns a :class:`Result` or raises
:class:`ReyaError`. Only the agent API is covered: operator functions (providing secrets,
takeover, dashboard links, webhooks, recordings management) are not part of this client.
"""

from ._auth import AuthInfo, KeyInfo, KeyRestrictions
from ._cancel import CancelToken
from ._client import (
    AsyncClient,
    AsyncEventStream,
    AsyncSession,
    Client,
    EventStream,
    Session,
)
from . import _generated
from ._generated import *  # noqa: F403 - the generated result and parameter types
from ._protocol import Event, Gap, StreamItem, __version__
from .errors import (
    ReyaAuthError,
    ReyaCancelledError,
    ReyaConnectionError,
    ReyaError,
    ReyaForbiddenError,
    ReyaRateLimitError,
    ReyaTimeoutError,
)
from .secrets import secret_ref, totp_ref

__all__ = [
    "AuthInfo",
    "KeyInfo",
    "KeyRestrictions",
    "ReyaAuthError",
    "ReyaForbiddenError",
    "ReyaRateLimitError",
    "AsyncClient",
    "AsyncEventStream",
    "AsyncSession",
    "CancelToken",
    "Client",
    "Event",
    "EventStream",
    "Gap",
    "ReyaCancelledError",
    "ReyaConnectionError",
    "ReyaError",
    "ReyaTimeoutError",
    "Session",
    "StreamItem",
    "__version__",
    "secret_ref",
    "totp_ref",
]
__all__ += _generated.__all__
