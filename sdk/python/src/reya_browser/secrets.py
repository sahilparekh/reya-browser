"""Secret placeholders.

Agents never handle secret values. A tool argument that accepts a secret (``fill`` values,
``act`` text, a session's proxy login) takes a placeholder naming it, and the service types the
real value from its vault, only on sites the secret allows, masking it in everything it returns.
This module builds those placeholders; it never accepts or sees a value. Providing values is
the operator's job (``reya-browser secret add``) and is not part of this client.
"""

from __future__ import annotations

import re
from typing import Optional

from .errors import ReyaError

__all__ = ["secret_ref", "totp_ref"]

_NAME = re.compile(r"[A-Z][A-Z0-9_]{1,63}")


def _check(name: str) -> str:
    if not isinstance(name, str) or not _NAME.fullmatch(name):
        # The argument is not echoed: a caller who passed a value by mistake must not see it logged.
        raise ReyaError(
            "SECRET_PLACEHOLDER_INVALID",
            "a secret name is 2-64 characters of A-Z, 0-9 and _, starting with a letter",
            "Pass the secret's name, such as ACME_PASSWORD, never its value.",
        )
    return name


def secret_ref(name: str, field: Optional[str] = None) -> str:
    """The placeholder ``<secret>NAME</secret>`` for a vault secret.

    ``field`` picks ``username`` or ``password`` of a secret that holds both (a basic-auth
    secret): ``<secret>NAME.password</secret>``.
    """
    _check(name)
    if field is None:
        return f"<secret>{name}</secret>"
    if field not in ("username", "password"):
        raise ReyaError("SECRET_PLACEHOLDER_INVALID", "a secret placeholder field must be username or password")
    return f"<secret>{name}.{field}</secret>"


def totp_ref(name: str) -> str:
    """The placeholder ``<totp>NAME</totp>``: the current one-time code of a TOTP secret."""
    return f"<totp>{_check(name)}</totp>"
