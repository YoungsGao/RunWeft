from __future__ import annotations

import asyncio
import json
import os
import secrets
import subprocess
from collections.abc import Mapping
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any

from connector.logging import logger
from connector.runtime_protocol import RuntimeOperationResult, RuntimeSessionStateCache, RuntimeStatus
from connector.runtime_protocol.host import RuntimeHostClient
from connector.runtimes.claude.desktop_approvals import DESKTOP_ENTRYPOINT, DesktopApprovals
from connector.runtimes.claude.desktop_settings import (
    DESKTOP_SOURCE,
    EDITABLE_EFFORTS,
    SESSION_ID,
    DesktopChoices,
    DesktopSettings,
    desktop_metadata_files,
    menu_names,
    model_menu_id,
    read_metadata,
)
from connector.runtimes.claude.domain.pending_messages import ClaudePendingClientMessageRegistry
from connector.runtimes.claude.domain.session import ClaudeSession
from connector.runtimes.claude.history.syncer import ClaudeHistorySyncer
from connector.runtimes.claude.timeline.messages import stable_message_item_id

POLL_INTERVAL = 1.0
DELIVERY_TIMEOUT = 30.0
TURN_TIMEOUT = 1800.0


class DesktopUnavailable(ValueError):
    pass


def completed_turns(metadata: dict[str, Any]) -> int:
    value = metadata.get("completedTurns")
    return value if type(value) is int and value >= 0 else 0


def normalize_prompt(text: str) -> str:
    return text.replace("\r\n", "\n").replace("\r", "\n").strip()


@dataclass(frozen=True, slots=True)
class DesktopSession:
    metadata: Path
    local_id: str
    external_id: str
    transcript: Path


def find_desktop_session(external_id: str | None) -> DesktopSession | None:
    if not external_id or not SESSION_ID.fullmatch(external_id):
        return None
    sessions: list[tuple[Path, str]] = []
    for path in desktop_metadata_files():
        metadata = read_metadata(path)
        if metadata.get("cliSessionId") != external_id:
            continue
        local_id = metadata.get("sessionId")
        if (
            not isinstance(local_id, str)
            or not local_id.startswith("local_")
            or not SESSION_ID.fullmatch(local_id[6:])
            or path.stem != local_id
        ):
            raise DesktopUnavailable("Claude Desktop session identity could not be verified.")
        sessions.append((path, local_id))
    if not sessions:
        return None
    transcripts = list((Path.home() / ".claude" / "projects").glob(f"*/{external_id}.jsonl"))
    if len(sessions) != 1 or len(transcripts) != 1:
        raise DesktopUnavailable("Claude Desktop has no unique local transcript for this session.")
    return DesktopSession(*sessions[0], external_id, transcripts[0])


@dataclass(slots=True)
class DesktopRun:
    desktop: DesktopSession
    session_id: str
    turn_id: str
    client_message_id: str | None
    content: str
    completed_before: int
    offset: int
    file_id: tuple[int, int]
    task: asyncio.Task[None] | None = None
    native_id: str | None = None
    reply_seen: bool = False

    @property
    def result(self) -> RuntimeOperationResult:
        return RuntimeOperationResult(result={
            "turnId": self.turn_id,
            "externalSessionId": self.desktop.external_id,
            "transport": DESKTOP_SOURCE,
        })

    def read_transcript(self) -> tuple[int, str | None, bool]:
        offset, native_id, reply_seen = self.offset, self.native_id, self.reply_seen
        with self.desktop.transcript.open("rb") as stream:
            stat = os.fstat(stream.fileno())
            if (stat.st_dev, stat.st_ino) != self.file_id or stat.st_size < offset:
                raise DesktopUnavailable("Claude Desktop replaced the transcript during the turn.")
            stream.seek(offset)
            while line := stream.readline():
                if not line.endswith(b"\n"):
                    break
                offset = stream.tell()
                try:
                    row = json.loads(line)
                except ValueError:
                    continue
                if not isinstance(row, dict) or row.get("entrypoint") != DESKTOP_ENTRYPOINT:
                    continue
                if row.get("sessionId") != self.desktop.external_id or row.get("isSidechain"):
                    continue
                message = row.get("message")
                if not isinstance(message, dict):
                    continue
                content = message.get("content")
                text = content if isinstance(content, str) else "\n".join(
                    block["text"] for block in (content if isinstance(content, list) else ())
                    if isinstance(block, dict) and block.get("type") == "text"
                    and isinstance(block.get("text"), str)
                )
                if native_id is None and row.get("type") == "user" and normalize_prompt(text) == self.content:
                    uuid = row.get("uuid")
                    if isinstance(uuid, str) and SESSION_ID.fullmatch(uuid):
                        native_id = uuid
                elif native_id and row.get("type") == "assistant" and text.strip():
                    reply_seen = True
        return offset, native_id, reply_seen


async def call_desktop_helper(
    desktop: DesktopSession, request: dict[str, Any], *, timeout: float = 15,
) -> dict[str, Any]:
    binary = Path(os.environ["SystemRoot"]) / "System32/WindowsPowerShell/v1.0/powershell.exe"
    helper = Path(__file__).with_name("desktop_windows.ps1")
    process = await asyncio.create_subprocess_exec(
        str(binary), "-NoLogo", "-NoProfile", "-NonInteractive",
        "-ExecutionPolicy", "RemoteSigned", "-STA", "-File", str(helper),
        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.DEVNULL, creationflags=subprocess.CREATE_NO_WINDOW,
    )
    try:
        payload = json.dumps({**request, "sessionId": desktop.local_id}).encode("utf-8")
        output, _ = await asyncio.wait_for(process.communicate(payload), timeout=timeout)
    except TimeoutError:
        if process.returncode is None:
            process.kill()
        await process.wait()
        return {"status": "submission_unknown"}
    except asyncio.CancelledError:
        if process.returncode is None:
            process.kill()
        await process.wait()
        raise
    if process.returncode != 0:
        return {"status": "composer_unavailable"}
    try:
        result = json.loads(output)
    except ValueError:
        result = None
    return result if isinstance(result, dict) else {"status": "submission_unknown"}


async def submit_prompt(desktop: DesktopSession, content: str) -> str:
    result = await call_desktop_helper(desktop, {"operation": "send", "content": content})
    return str(result.get("status", "submission_unknown"))


HANDLER_ERRORS = {
    "session_not_open": "Open the original Claude Desktop Code session before sending.",
    "composer_unavailable": "Claude Desktop's Code composer could not be identified.",
    "draft_or_busy": "Claude Desktop has a draft or is busy. Finish it before sending here.",
    "focus_required": "Bring the original Claude Desktop Code window to the foreground and unlock the desktop.",
    "input_not_inserted": "Windows could not send the text to the verified Claude Desktop composer.",
    "draft_changed": "Claude Desktop did not confirm the exact draft. Check the original window before retrying.",
}


def selection_failure(code: str, message: str) -> RuntimeOperationResult:
    return RuntimeOperationResult(ok=False, code=f"claude_desktop_{code}", message=message)


class ClaudeDesktopBridge:
    def __init__(
        self,
        host: RuntimeHostClient,
        states: RuntimeSessionStateCache,
        history: ClaudeHistorySyncer,
        pending_messages: ClaudePendingClientMessageRegistry,
        catalog_revision: int,
    ) -> None:
        self.host = host
        self.states = states
        self.history = history
        self.pending_messages = pending_messages
        self.catalog_revision = catalog_revision
        self._runs: dict[str, DesktopRun] = {}
        self._choices: dict[str, DesktopChoices] = {}
        self._choices_until: dict[str, float] = {}
        # The input focus belongs to the interactive Windows desktop.
        self._dispatch = asyncio.Lock()
        self.approvals = DesktopApprovals(
            host, self._dispatch,
            lambda desktop, request: call_desktop_helper(desktop, request, timeout=4.5),
        )

    def choices(self, external_id: str) -> DesktopChoices | None:
        return self._choices.get(external_id)

    def _read_settings(self, desktop: DesktopSession) -> DesktopSettings:
        metadata = read_metadata(desktop.metadata)
        if metadata.get("sessionId") != desktop.local_id or metadata.get("cliSessionId") != desktop.external_id:
            raise DesktopUnavailable("Claude Desktop changed the underlying session.")
        return DesktopSettings.from_metadata(metadata)

    async def read_setting_choices(self, desktop: DesktopSession) -> DesktopChoices | None:
        external_id = desktop.external_id
        loop = asyncio.get_running_loop()
        async with self._dispatch:
            if loop.time() < self._choices_until.get(external_id, 0) or external_id in self._runs:
                return self.choices(external_id)
            try:
                response = await call_desktop_helper(desktop, {"operation": "settings", "kind": "all"}, timeout=3.8)
                settings = self._read_settings(desktop)
            except (OSError, DesktopUnavailable):
                return self.choices(external_id)
            data = response.get("data")
            if response.get("status") == "settings" and isinstance(data, dict):
                self._choices[external_id] = DesktopChoices.from_menu(data, settings)
                self._choices_until[external_id] = loop.time() + 12
            return self.choices(external_id)

    async def update_selections(
        self, desktop: DesktopSession, selections: Mapping[str, str | None],
    ) -> RuntimeOperationResult:
        if len(selections) != 1:
            return selection_failure("invalid_scope", "Change one Claude Desktop setting at a time.")
        kind, selection = next(iter(selections.items()))
        if kind not in {"model", "permission"} or not selection:
            return selection_failure("invalid_scope", "Choose a setting offered by Claude Desktop.")
        external_id = desktop.external_id
        async with self._dispatch:
            if external_id in self._runs:
                return selection_failure("busy", "Wait for the Claude Desktop turn to finish.")
            choices = self.choices(external_id)
            if choices is None:
                return selection_failure("catalog_unavailable", "Open the original Code session and reload its available settings.")
            try:
                settings = self._read_settings(desktop)
                if kind == "permission":
                    allowed = choices.permission_options(self.catalog_revision)
                    entry = next(((name, item.id) for name, item in allowed.items()
                                  if item.selection_id == selection), None)
                    if entry is None:
                        return selection_failure("choice_changed", "This permission is no longer offered by Claude Desktop.")
                    name, expected = entry
                else:
                    name = next((item for item in choices.models if model_menu_id(item) == selection), None)
                    expected = None
                    if name is None:
                        name = choices.selected_model if settings.model == choices.observed_model else None
                        expected = next((effort for effort in choices.efforts
                                         if name and model_menu_id(name, effort) == selection), None)
                        if expected is None:
                            return selection_failure("choice_changed", "This setting is no longer offered by Claude Desktop.")
                        kind = "effort"

                value: str | int = EDITABLE_EFFORTS.index(expected) if kind == "effort" else name
                response = await call_desktop_helper(desktop, {
                    "operation": "select_setting", "kind": kind, "value": value,
                    **({"expectedModel": name} if kind == "effort" else {}),
                }, timeout=3.3)
                if response.get("status") != "settings":
                    self._choices_until.pop(external_id, None)
                    return selection_failure(
                        "unconfirmed",
                        "Claude Desktop could not apply the selection. Open the original window and check for a confirmation.",
                    )
                if kind == "model":
                    models, selected = menu_names(response.get("data"))
                    if selected != name:
                        self._choices_until.pop(external_id, None)
                        return selection_failure("unconfirmed", "Claude Desktop did not select the requested model.")
                    # Model labels are gateway-specific. The checked native menu
                    # entry confirms the choice even when the stored model is an alias.
                    current = self._read_settings(desktop)
                    if name != choices.selected_model:
                        # Desktop persists the gateway alias after its menu has already
                        # switched. Give that write time to settle before publishing.
                        for _ in range(9):
                            if current.model != settings.model:
                                break
                            await asyncio.sleep(0.14)
                            current = self._read_settings(desktop)
                    self._choices[external_id] = replace(
                        choices, models=models, selected_model=selected, observed_model=current.model,
                    )
                    self._choices_until.pop(external_id, None)
                    return RuntimeOperationResult()
                for attempt in range(10):
                    current = self._read_settings(desktop)
                    if getattr(current, kind) == expected:
                        return RuntimeOperationResult()
                    if attempt < 9:
                        await asyncio.sleep(0.14)
                return selection_failure(
                    "unconfirmed", "Claude Desktop has not confirmed the selection. Check the original window.",
                )
            except (DesktopUnavailable, OSError):
                return selection_failure("unavailable", "Claude Desktop's original session is unavailable.")

    async def start_turn(
        self,
        desktop: DesktopSession,
        session_id: str,
        content: str,
        client_message_id: str | None,
    ) -> RuntimeOperationResult:
        content = normalize_prompt(content)
        if not content or len(content) > 8000 or any(ord(ch) < 32 and ch != "\n" for ch in content):
            return RuntimeOperationResult(
                ok=False, code="claude_desktop_invalid_text",
                message="Send plain text between 1 and 8,000 characters to Claude Desktop.",
            )
        async with self._dispatch:
            prior = self._runs.get(desktop.external_id)
            if prior is not None:
                if client_message_id and prior.client_message_id == client_message_id and prior.content == content:
                    return prior.result
                return RuntimeOperationResult(
                    ok=False, code="claude_desktop_busy",
                    message="This Claude Desktop session is already working on a message.",
                )
            try:
                metadata = read_metadata(desktop.metadata)
                if metadata.get("sessionId") != desktop.local_id or metadata.get("cliSessionId") != desktop.external_id:
                    raise DesktopUnavailable("Claude Desktop changed the underlying session.")
                stat = desktop.transcript.stat()
                run = DesktopRun(
                    desktop, session_id, f"turn_claude_desktop_{secrets.token_urlsafe(12)}",
                    client_message_id, content, completed_turns(metadata), stat.st_size,
                    (stat.st_dev, stat.st_ino),
                )
                status = await submit_prompt(desktop, content)
            except (DesktopUnavailable, OSError) as exc:
                message = str(exc) if isinstance(exc, DesktopUnavailable) else "Could not open Claude Desktop's local bridge."
                return RuntimeOperationResult(ok=False, code="claude_desktop_unavailable", message=message)
            if status not in {"submitted", "submission_unknown"}:
                return RuntimeOperationResult(
                    ok=False, code=f"claude_desktop_{status}",
                    message=HANDLER_ERRORS.get(status, "Claude Desktop could not accept the prompt."),
                )
            self._runs[desktop.external_id] = run
            run.task = asyncio.create_task(self._watch(run))
            return run.result

    async def stop(self) -> None:
        await self.approvals.stop()
        async with self._dispatch:
            tasks = [run.task for run in self._runs.values() if run.task is not None]
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)

    async def _watch(self, run: DesktopRun) -> None:
        desktop = run.desktop
        metadata = {"source": DESKTOP_SOURCE, "turn_id": run.turn_id}
        try:
            error: str | None = None
            try:
                await self._publish_state(run, "running")
                self.approvals.observe(desktop, run.session_id)
                await self._follow_transcript(run)
            except (DesktopUnavailable, TimeoutError) as exc:
                error = str(exc) or "Claude Desktop did not confirm completion in time. Check the original session."
            except Exception:
                logger.exception("Claude Desktop turn sync failed session_id={}", run.session_id)
                error = "Claude Desktop's transcript could not be synchronized."
            await self.host.session_turn_ended(
                run.session_id, "claude", desktop.external_id, run.turn_id,
                outcome="failed" if error else "completed", metadata=metadata,
            )
            await self._publish_state(run, "error" if error else "idle", error)
        finally:
            self._runs.pop(desktop.external_id, None)

    async def _publish_state(
        self, run: DesktopRun, status: RuntimeStatus, error: str | None = None,
    ) -> None:
        desktop = run.desktop
        current = await asyncio.to_thread(read_metadata, desktop.metadata)
        selections, catalogs = DesktopSettings.from_metadata(current).state_fields(
            self.catalog_revision, self.choices(desktop.external_id),
        )
        await self.states.update(
            run.session_id, desktop.external_id, status, selections=selections,
            error={"code": "claude_desktop_sync_failed", "message": error} if error else None,
            metadata={"source": DESKTOP_SOURCE, "turn_id": run.turn_id, "selectionCatalogs": catalogs,
                      "desktopSelectionEditable": True},
            replace_selections=True,
        )

    async def _follow_transcript(self, run: DesktopRun) -> None:
        desktop = run.desktop
        loop = asyncio.get_running_loop()
        delivery_deadline = loop.time() + DELIVERY_TIMEOUT
        async with asyncio.timeout(TURN_TIMEOUT):
            while True:
                offset, native_id, reply_seen = await asyncio.to_thread(run.read_transcript)
                if native_id and native_id != run.native_id:
                    self._bind_native_message(run, native_id)
                    run.native_id = native_id
                if run.native_id is None and loop.time() >= delivery_deadline:
                    raise DesktopUnavailable("Claude Desktop did not record the message. Check the original session before retrying.")
                if run.native_id and offset != run.offset:
                    try:
                        await self.history.sync_session_timeline(run.session_id, desktop.external_id)
                    except Exception:
                        logger.warning("Claude Desktop history sync will retry session_id={}", run.session_id)
                        await asyncio.sleep(POLL_INTERVAL)
                        continue
                run.offset, run.reply_seen = offset, reply_seen
                if run.reply_seen:
                    current = await asyncio.to_thread(read_metadata, desktop.metadata)
                    if current.get("cliSessionId") != desktop.external_id and current:
                        raise DesktopUnavailable("Claude Desktop changed the underlying session.")
                    if completed_turns(current) > run.completed_before:
                        return
                await asyncio.sleep(POLL_INTERVAL)

    def _bind_native_message(self, run: DesktopRun, native_id: str) -> None:
        external_id = run.desktop.external_id
        self.pending_messages.register_live_message(
            session_id=run.session_id, external_session_id=external_id,
            client_message_id=run.client_message_id,
            platform_item_id=stable_message_item_id(ClaudeSession(run.session_id, external_id), native_id),
            text=run.content, attachments=(),
        )
        self.pending_messages.bind_live_native_message(
            session_id=run.session_id, external_session_id=external_id,
            client_message_id=run.client_message_id, native_message_id=native_id, text=run.content,
        )
