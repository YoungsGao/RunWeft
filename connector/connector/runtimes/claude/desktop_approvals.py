from __future__ import annotations

import asyncio
import hashlib
import json
import ntpath
import re
from collections import deque
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, replace
from typing import TYPE_CHECKING, Any

from connector.logging import logger
from connector.runtime_protocol import RuntimeOperationResult, SessionNotice
from connector.runtime_protocol.errors import RuntimeNoticePublishError
from connector.runtime_protocol.host import RuntimeHostClient
from connector.runtimes.claude.domain.approvals import (
    ClaudeApprovalDecision,
    approval_notice,
    notice_transition,
)

if TYPE_CHECKING:
    from connector.runtimes.claude.desktop import DesktopSession

DESKTOP_ENTRYPOINT = "claude-desktop-3p"
NOTICE_PREFIX = "notice_claude_approval_desktop_"
TRANSCRIPT_TAIL = 1024 * 1024
POLL_SECONDS = 3.0
IDLE_PROBE_SECONDS = 30.0
CLOSED_GRACE_SECONDS = 60.0
FILE_TOOLS = {"read", "write", "edit"}
WINDOWS_EPOCH_TICKS = 621355968000000000


@dataclass(frozen=True, slots=True)
class NativeTool:
    id: str
    name: str
    field: str
    value: str


def pending_tools(desktop: DesktopSession) -> tuple[NativeTool, ...]:
    with desktop.transcript.open("rb") as stream:
        stream.seek(0, 2)
        start = max(0, stream.tell() - TRANSCRIPT_TAIL)
        stream.seek(start)
        if start:
            stream.readline(TRANSCRIPT_TAIL)
        tail = stream.read(TRANSCRIPT_TAIL)
    # A concurrent writer may still be appending the final row.
    lines = tail.split(b"\n")[:-1]
    tools: dict[str, NativeTool] = {}
    for line in lines:
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if not isinstance(row, dict) or row.get("sessionId") != desktop.external_id:
            continue
        if row.get("entrypoint") != DESKTOP_ENTRYPOINT or row.get("isSidechain") or row.get("isMeta"):
            continue
        message = row.get("message")
        if not isinstance(message, dict):
            continue
        content = message.get("content")
        blocks = [block for block in content if isinstance(block, dict)] if isinstance(content, list) else []
        if row.get("type") == "user":
            results = [block for block in blocks if block.get("type") == "tool_result"]
            for block in results:
                tool_id = block.get("tool_use_id")
                if isinstance(tool_id, str):
                    tools.pop(tool_id, None)
            if not results and (isinstance(content, str) or any(b.get("type") == "text" for b in blocks)):
                tools.clear()
        elif row.get("type") == "assistant":
            for block in blocks:
                tool_id, name, arguments = block.get("id"), block.get("name"), block.get("input")
                if (
                    block.get("type") != "tool_use"
                    or not isinstance(tool_id, str) or not tool_id or len(tool_id) > 256
                    or not isinstance(name, str) or not isinstance(arguments, dict)
                ):
                    continue
                kind = name.lower()
                field = "command" if kind == "bash" else "file_path" if kind in FILE_TOOLS else None
                value = arguments.get(field)
                if isinstance(value, str) and 0 < len(value) <= 8192:
                    tools[tool_id] = NativeTool(tool_id, name, field, value)
    return tuple(tools.values())


@dataclass(frozen=True, slots=True)
class NativeApproval:
    key: str
    tool: NativeTool
    title: str
    details: str


def match_approval(data: Any, tools: tuple[NativeTool, ...]) -> NativeApproval | None:
    if not isinstance(data, dict):
        return None
    key, kind, title, details = (data.get(name) for name in ("key", "kind", "title", "details"))
    if not all(isinstance(value, str) and value for value in (key, kind, title, details)):
        return None
    if not re.fullmatch(r"[0-9a-f]{64}", key) or len(title) > 512 or len(details) > 8192:
        return None
    lines = details.splitlines()
    paths = {ntpath.normcase(line) for line in lines}
    matches = [
        tool for tool in tools
        if tool.name.lower() == kind and (
            tool.value.splitlines() == lines if tool.field == "command" else ntpath.normcase(tool.value) in paths
        )
    ]
    if len(matches) != 1:
        return None
    return NativeApproval(key, matches[0], title, details)


@dataclass(slots=True)
class ApprovalWatch:
    desktop: DesktopSession
    requested_at: float
    task: asyncio.Task[None] | None = None
    native: NativeApproval | None = None
    notice: SessionNotice | None = None
    closing: SessionNotice | None = None


class DesktopApprovals:
    def __init__(
        self, host: RuntimeHostClient, dispatch: asyncio.Lock,
        call_helper: Callable[[DesktopSession, dict[str, Any]], Awaitable[dict[str, Any]]],
    ) -> None:
        self.host = host
        self._dispatch = dispatch
        self._call_helper = call_helper
        self._watches: dict[tuple[str, str], ApprovalWatch] = {}
        self._attempted: deque[tuple[str, str, str]] = deque(maxlen=128)

    def observe(self, desktop: DesktopSession, session_id: str) -> tuple[SessionNotice, ...]:
        key = (session_id, desktop.external_id)
        now = asyncio.get_running_loop().time()
        watch = self._watches.get(key)
        if watch is None:
            watch = self._watches[key] = ApprovalWatch(desktop, now)
            watch.task = asyncio.create_task(self._watch(key, watch))
        watch.requested_at = now
        return (watch.notice,) if watch.notice else ()

    async def stop(self) -> None:
        tasks = [watch.task for watch in self._watches.values() if watch.task is not None]
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)

    async def _watch(self, key: tuple[str, str], watch: ApprovalWatch) -> None:
        loop = asyncio.get_running_loop()
        last_open_at = watch.requested_at
        probe_at = 0.0
        try:
            while True:
                try:
                    tools = await asyncio.to_thread(pending_tools, watch.desktop)
                    if tools or watch.notice or watch.closing or loop.time() >= probe_at:
                        async with self._dispatch:
                            await self._publish_closed(watch)
                            response = await self._call_helper(watch.desktop, {"operation": "approval"})
                            if response.get("status") == "approval":
                                last_open_at = loop.time()
                                await self._update(key[0], watch, match_approval(response.get("data"), tools))
                            elif response.get("status") == "session_not_open":
                                await self._update(key[0], watch, None)
                            probe_at = loop.time() + IDLE_PROBE_SECONDS
                except Exception:
                    logger.warning("Claude Desktop approval sync will retry session_id={}", key[0])
                if loop.time() - max(last_open_at, watch.requested_at) >= CLOSED_GRACE_SECONDS:
                    async with self._dispatch:
                        await self._update(key[0], watch, None)
                    return
                await asyncio.sleep(POLL_SECONDS)
        finally:
            self._watches.pop(key, None)

    def _attempt_key(self, watch: ApprovalWatch, native: NativeApproval) -> tuple[str, str, str]:
        return (watch.desktop.external_id, native.key, native.tool.id)

    async def _update(
        self, session_id: str, watch: ApprovalWatch, native: NativeApproval | None,
    ) -> None:
        if native and self._attempt_key(watch, native) in self._attempted:
            native = None
        if native == watch.native:
            return
        if watch.notice:
            await self._close(watch, "expired")
        if native is None:
            return
        desktop = watch.desktop
        tool = native.tool
        identity = json.dumps([desktop.external_id, native.key, tool.id], separators=(",", ":"))
        digest = hashlib.sha256(identity.encode()).hexdigest()
        notice = approval_notice(
            session_id, desktop.external_id, tool.id, tool.name, {tool.field: tool.value}, {},
            approval_id=f"desktop_{digest}",
        )
        notice = replace(
            notice,
            title=native.title,
            message=native.details,
            actions=(
                {"actionId": "approve", "label": "Allow once", "style": "primary"},
                {"actionId": "reject", "label": "Deny", "style": "danger"},
            ),
            metadata={"source": "claude.desktop"},
        )
        watch.native, watch.notice = native, notice
        try:
            await self.host.notice_upsert(notice)
        except RuntimeNoticePublishError:
            watch.native, watch.notice = None, None
            raise

    async def _close(
        self, watch: ApprovalWatch, status: str, decision: ClaudeApprovalDecision | None = None,
    ) -> None:
        notice = watch.notice
        watch.native, watch.notice = None, None
        if notice is not None:
            watch.closing = notice_transition(
                notice, status, decision=decision, response_required=False, clear_blocking=True, clear_actions=True,
            )
            await self._publish_closed(watch)

    async def _publish_closed(self, watch: ApprovalWatch) -> None:
        if watch.closing is not None:
            try:
                await self.host.notice_upsert(watch.closing)
            except RuntimeNoticePublishError:
                return
            watch.closing = None

    async def respond(self, session_id: str, notice_id: str, action_id: str) -> RuntimeOperationResult:
        if action_id not in {"approve", "reject"}:
            return RuntimeOperationResult(ok=False, code="invalid_action", message="Choose Allow once or Deny.")
        expired = RuntimeOperationResult(
            ok=False, code="notice_not_found", message="This Claude Desktop approval is no longer available.",
        )
        async with self._dispatch:
            watch = next((w for (sid, _), w in self._watches.items()
                          if sid == session_id and w.notice and w.notice.notice_id == notice_id), None)
            if watch is None or watch.native is None:
                return expired
            native = watch.native
            attempt = self._attempt_key(watch, native)
            transcript = watch.desktop.transcript
            try:
                before = transcript.stat()
                tools = await asyncio.to_thread(pending_tools, watch.desktop)
                after = transcript.stat()
            except OSError:
                await self._close(watch, "expired")
                return expired
            changed = (
                before.st_size != after.st_size or before.st_mtime_ns != after.st_mtime_ns
                or (before.st_dev, before.st_ino) != (after.st_dev, after.st_ino)
            )
            if attempt in self._attempted or changed or native.tool not in tools:
                await self._close(watch, "expired")
                return expired
            self._attempted.append(attempt)
            try:
                result = await self._call_helper(watch.desktop, {
                    "operation": "respond_approval", "key": native.key, "action": action_id,
                    "transcript": str(transcript),
                    "length": after.st_size,
                    "writeTicks": str(WINDOWS_EPOCH_TICKS + after.st_mtime_ns // 100),
                })
            except OSError:
                result = {}
            status = result.get("status")
            if status == "approval_submitted":
                await self._close(watch, "resolved", ClaudeApprovalDecision(action_id == "approve", action_id))
                return RuntimeOperationResult(result={"noticeId": notice_id, "actionId": action_id})
            await self._close(watch, "expired")
            if status in {"approval_stale", "session_not_open"}:
                return expired
            return RuntimeOperationResult(
                ok=False, code="claude_desktop_approval_unconfirmed",
                message="Check the original Claude Desktop window for the outcome of this approval.",
            )
