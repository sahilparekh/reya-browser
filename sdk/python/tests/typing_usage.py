"""Not run: type-checked with mypy --strict to check what users write type-checks (and what is
wrong does not: the type: ignore comments must stay needed, which --warn-unused-ignores checks)."""

from __future__ import annotations

import asyncio
from typing import List, Optional

from reya_browser import (
    AsyncClient,
    BatchStep,
    CancelToken,
    Client,
    ErrorCode,
    Event,
    NetworkRoute,
    ReyaError,
    Result,
    Session,
    secret_ref,
)


def sync_usage() -> Optional[str]:
    with Client(timeout=60) as rb:
        s: Session = rb.create_session(name="a", headless=True, block=["images"])
        r: Result = s.open(url="https://example.com", wait_until="load")
        s.fill(fields={"@e1": "ops@acme.test", "@e2": secret_ref("ACME_PASS"), "@e3": True}, submit="@e4")
        s.wait(for_="url", value="/home", timeout_ms=10_000, cancel=CancelToken())
        steps: List[BatchStep] = [{"tool": "click", "args": {"target": "@e5"}}]
        s.batch(steps=steps)
        route: NetworkRoute = {"match": "**/ads/**", "action": "block"}
        s.network(action="route", route=route)
        try:
            s.click(target="@e9")
        except ReyaError as e:
            if e.code == ErrorCode.STALE_REF:
                s.snapshot()
        with s.stream_events(types=["download.*"]) as st:
            for item in st:
                if isinstance(item, Event):
                    print(item.type, item.data)
        s.wait(for_="nope")  # type: ignore[arg-type]
        s.click()  # type: ignore[call-arg]
        s.open(url=1)  # type: ignore[arg-type]
        return r.snapshot.text if r.snapshot else None


async def async_usage() -> None:
    async with AsyncClient() as rb:
        s = await rb.create_session(name="b")
        r = await s.open(url="about:blank")
        print(r.ok, r.title)
        task = asyncio.ensure_future(s.wait(for_="time", value="5000"))
        task.cancel()
        async for item in await s.stream_events():
            print(item)
