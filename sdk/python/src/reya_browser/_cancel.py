"""Cancellation for the synchronous client."""

from __future__ import annotations

import threading
from typing import Callable, List

__all__ = ["CancelToken"]


class CancelToken:
    """Abandons calls of the synchronous client from another thread.

    Pass it as ``cancel=`` to any call; :meth:`cancel` closes the call's connection, the call
    raises :class:`~reya_browser.ReyaCancelledError`, and the service cancels the work (a tool
    call stops at its next step). One token may serve many calls; once cancelled it stays
    cancelled. The asynchronous client uses ordinary task cancellation instead.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._cancelled = False
        self._callbacks: List[Callable[[], None]] = []

    @property
    def cancelled(self) -> bool:
        """True once :meth:`cancel` was called."""
        with self._lock:
            return self._cancelled

    def cancel(self) -> None:
        """Cancel every call that uses this token, now and later."""
        with self._lock:
            if self._cancelled:
                return
            self._cancelled = True
            callbacks, self._callbacks = self._callbacks, []
        for cb in callbacks:
            try:
                cb()
            except Exception:  # noqa: BLE001 - closing a socket must not raise into the canceller
                pass

    def _register(self, cb: Callable[[], None]) -> Callable[[], None]:
        """Run cb on cancel (at once if already cancelled); returns a function that unregisters."""
        with self._lock:
            if not self._cancelled:
                self._callbacks.append(cb)

                def unregister() -> None:
                    with self._lock:
                        if cb in self._callbacks:
                            self._callbacks.remove(cb)

                return unregister
        cb()
        return lambda: None

    def __repr__(self) -> str:
        return f"CancelToken(cancelled={self.cancelled})"
