"""What GET /v1/auth answers: the credential a client uses and, for an API key, its limits."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Dict, List, Mapping, Optional

__all__ = ["AuthInfo", "KeyInfo", "KeyRestrictions"]


def _strs(v: Any) -> List[str]:
    return [x for x in v if isinstance(x, str)] if isinstance(v, list) else []


def _int(v: Any) -> int:
    return v if isinstance(v, int) and not isinstance(v, bool) else 0


def _opt_str(v: Any) -> Optional[str]:
    return v if isinstance(v, str) and v else None


@dataclass(frozen=True)
class KeyRestrictions:
    """What an API key is narrowed to. Empty lists and zeros mean the service's defaults: every
    tool, every secret, throwaway sessions only (no persistent profile), the default rate and
    shares."""

    #: Client addresses or networks the key is accepted from; empty accepts any.
    cidrs: List[str] = field(default_factory=list)
    #: Tools the key may call; empty allows every tool the service serves.
    tools: List[str] = field(default_factory=list)
    #: Persistent profiles the key may use ("*": any); empty allows throwaway sessions only.
    profiles: List[str] = field(default_factory=list)
    #: The only vault secrets the key may use; empty allows every secret.
    secrets: List[str] = field(default_factory=list)
    #: Requests per minute; 0 means the service's default.
    rate_per_min: int = 0
    #: Sessions, API clients and event streams the key may hold at once; 0 means its default share.
    max_sessions: int = 0
    max_clients: int = 0
    max_streams: int = 0

    @classmethod
    def from_json(cls, d: Mapping[str, Any]) -> KeyRestrictions:
        return cls(
            cidrs=_strs(d.get("cidrs")),
            tools=_strs(d.get("tools")),
            profiles=_strs(d.get("profiles")),
            secrets=_strs(d.get("secrets")),
            rate_per_min=_int(d.get("rate_per_min")),
            max_sessions=_int(d.get("max_sessions")),
            max_clients=_int(d.get("max_clients")),
            max_streams=_int(d.get("max_streams")),
        )


@dataclass(frozen=True)
class KeyInfo:
    """An API key as its holder may see it: never the key itself."""

    #: The key's public id (the 16 hex characters after rbk_).
    id: str
    #: The name the operator gave it.
    name: str
    #: Always "agent".
    role: str
    #: "active" (a key that answers this is active).
    status: str
    #: When it was made, rotated, expires or was revoked (RFC 3339), when it was.
    created: str
    expires: Optional[str]
    revoked: Optional[str]
    rotated: Optional[str]
    #: How many times its secret was rotated.
    generation: int
    restrict: KeyRestrictions

    @classmethod
    def from_json(cls, d: Mapping[str, Any]) -> KeyInfo:
        r = d.get("restrict")
        return cls(
            id=str(d.get("id") or ""),
            name=str(d.get("name") or ""),
            role=str(d.get("role") or ""),
            status=str(d.get("status") or ""),
            created=str(d.get("created") or ""),
            expires=_opt_str(d.get("expires")),
            revoked=_opt_str(d.get("revoked")),
            rotated=_opt_str(d.get("rotated")),
            generation=_int(d.get("generation")),
            restrict=KeyRestrictions.from_json(r if isinstance(r, dict) else {}),
        )


@dataclass(frozen=True)
class AuthInfo:
    """Who the service takes this client for (``whoami()``)."""

    #: "key" or "agent_token".
    credential: str
    #: Whether the service counts the request as coming from another machine.
    remote: bool
    #: Whether it came over TLS (the service's own, or a trusted proxy's).
    tls: bool
    #: The API key's description, when the credential is a key.
    key: Optional[KeyInfo]
    raw: Dict[str, Any] = field(default_factory=dict, repr=False, compare=False)

    @classmethod
    def from_json(cls, d: Mapping[str, Any]) -> AuthInfo:
        k = d.get("key")
        return cls(
            credential=str(d.get("credential") or ""),
            remote=d.get("remote") is True,
            tls=d.get("tls") is True,
            key=KeyInfo.from_json(k) if isinstance(k, dict) else None,
            raw=dict(d),
        )
