from __future__ import annotations

import asyncio
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field

from connector.logging import logger
from connector.runtimes.codex.notifications import CodexNotificationProjector
from connector.runtimes.codex.sdk.runtime_client import (
    CodexModelListResult,
    CodexNotificationMessage,
    CodexRuntimeClient,
)


@dataclass(slots=True)
class CodexRuntimeLifecycle:
    client: CodexRuntimeClient | None
    notifications: CodexNotificationProjector
    started: bool = False
    model_list_result: CodexModelListResult | None = None
    on_handled: Callable[[CodexNotificationMessage], Awaitable[None]] | None = None

    _refresh_after: float = 0
    _refresh_lock: asyncio.Lock = field(default_factory=asyncio.Lock)

    async def models(self) -> CodexModelListResult | None:
        # Shared by inventory sync, the picker and session-state projection.
        if self.client is not None and time.monotonic() >= self._refresh_after:
            async with self._refresh_lock:
                if time.monotonic() >= self._refresh_after:
                    await self.bootstrap()
        return self.model_list_result

    async def start(self) -> None:
        if self.started:
            return
        if self.client is not None:
            await self.client.start(self.handle_notification)
            await self.bootstrap()
        self.started = True

    async def stop(self) -> None:
        if self.client is not None:
            await self.client.stop()
        self.started = False

    async def bootstrap(self) -> None:
        if self.client is None:
            return
        try:
            self.model_list_result = await self.client.list_models()
            self._refresh_after = time.monotonic() + 60
        except Exception as exc:  # noqa: BLE001
            self._refresh_after = time.monotonic() + 10
            logger.debug("codex model refresh failed error={}", exc)

    async def handle_notification(self, message: CodexNotificationMessage) -> None:
        await self.notifications.handle(message)
        if self.on_handled is not None:
            await self.on_handled(message)
