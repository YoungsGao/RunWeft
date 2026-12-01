from __future__ import annotations

import asyncio
import json
from types import SimpleNamespace
from unittest.mock import AsyncMock

from test_claude_runtime import _RecordingHost, _runtime

from connector.runtimes.claude import desktop, runtime as claude_runtime
from connector.runtimes.claude.desktop_settings import DesktopSettings, model_menu_id
from connector.runtimes.claude.history.state import history_cursor_key


EXTERNAL_ID = "11111111-2222-4333-8444-555555555555"
LOCAL_ID = "local_66666666-7777-4888-8999-aaaaaaaaaaaa"
USER_UUID = "5f7ba525-0847-42c6-9b60-92bc4d479d39"


def make_session(tmp_path):
    metadata = tmp_path / f"{LOCAL_ID}.json"
    transcript = tmp_path / f"{EXTERNAL_ID}.jsonl"
    metadata.write_text(
        json.dumps({"sessionId": LOCAL_ID, "cliSessionId": EXTERNAL_ID, "completedTurns": 1}),
        encoding="utf-8",
    )
    transcript.write_bytes(b"")
    return desktop.DesktopSession(metadata, LOCAL_ID, EXTERNAL_ID, transcript)


def test_desktop_turn_uses_original_session_and_confirms_reply(monkeypatch, tmp_path):
    session = make_session(tmp_path)
    monkeypatch.setattr(claude_runtime, "find_desktop_session", lambda external_id: session)

    async def run():
        host = _RecordingHost()
        runtime = _runtime(host=host)
        runtime._desktop.history = AsyncMock()

        async def submit(bound_session, content):
            assert bound_session == session and content == "ping"
            rows = [
                {"type": "user", "entrypoint": "sdk-py", "uuid": USER_UUID, "message": {"content": "ping"}},
                {"type": "user", "entrypoint": desktop.DESKTOP_ENTRYPOINT, "uuid": USER_UUID, "message": {"content": "ping"}},
                {"type": "assistant", "entrypoint": desktop.DESKTOP_ENTRYPOINT, "message": {"content": [{"type": "text", "text": "pong"}]}},
            ]
            session.transcript.write_bytes(b"".join(
                json.dumps({**row, "sessionId": EXTERNAL_ID}).encode() + b"\n" for row in rows
            ))
            session.metadata.write_text(
                json.dumps({"sessionId": LOCAL_ID, "cliSessionId": EXTERNAL_ID, "completedTurns": 2}),
                encoding="utf-8",
            )
            return "submitted"

        sender = AsyncMock(side_effect=submit)
        monkeypatch.setattr(desktop, "submit_prompt", sender)
        result = await runtime.start_turn("session", EXTERNAL_ID, "ping", client_message_id="web-id")
        assert result.ok and result.result["transport"] == "claude.desktop"
        assert await runtime.start_turn("session", EXTERNAL_ID, "ping", client_message_id="web-id") == result
        sender.assert_awaited_once()
        await asyncio.wait_for(runtime._desktop._runs[EXTERNAL_ID].task, 2)
        runtime._desktop.history.sync_session_timeline.assert_awaited_once_with("session", EXTERNAL_ID)
        assert not runtime._sessions
        assert host.session_turn_ends[-1]["outcome"] == "completed"
        assert host.session_state_updates[-1]["status"] == "idle"

    asyncio.run(run())


def test_unopened_desktop_session_does_not_resume_using_sdk(monkeypatch, tmp_path):
    session = make_session(tmp_path)
    monkeypatch.setattr(claude_runtime, "find_desktop_session", lambda external_id: session)
    monkeypatch.setattr(desktop, "submit_prompt", AsyncMock(return_value="session_not_open"))

    async def run():
        runtime = _runtime()
        result = await runtime.start_turn("session", EXTERNAL_ID, "ping")
        assert not result.ok and result.code == "claude_desktop_session_not_open"
        assert not runtime._sessions

    asyncio.run(run())


def test_native_approval_routes_only_the_current_tool_in_the_original_session(monkeypatch, tmp_path):
    session = make_session(tmp_path)
    monkeypatch.setattr(claude_runtime, "find_desktop_session", lambda external_id: session)
    card = {
        "key": "a" * 64, "kind": "write", "title": "Allow Claude to write test.txt?",
        "details": "C:\\Temp\\test.txt\r\nPath is outside allowed working directories",
    }
    actions = []

    def tool_row(tool_id):
        return {
            "type": "assistant", "entrypoint": desktop.DESKTOP_ENTRYPOINT, "sessionId": EXTERNAL_ID,
            "message": {"content": [{
                "type": "tool_use", "id": tool_id, "name": "Write",
                "input": {"file_path": "C:\\Temp\\test.txt", "content": "private file contents"},
            }]},
        }

    def write(row, mode="w"):
        with session.transcript.open(mode, encoding="utf-8") as stream:
            stream.write(json.dumps(row) + "\n")

    async def helper(bound_session, request, **_):
        assert bound_session == session
        if request["operation"] == "respond_approval":
            actions.append(request)
            return {"status": "approval_submitted"}
        assert request == {"operation": "approval"}
        return {"status": "approval", "data": card}

    monkeypatch.setattr(desktop, "call_desktop_helper", helper)
    monkeypatch.setattr("connector.runtimes.claude.desktop_approvals.POLL_SECONDS", 0.01)

    async def run():
        host = _RecordingHost()
        runtime = _runtime(host=host)

        async def next_notice(predicate):
            async with asyncio.timeout(2):
                while True:
                    for notice in await runtime.get_session_notices("session", EXTERNAL_ID):
                        if predicate(notice):
                            return notice
                    await asyncio.sleep(0.01)

        write(tool_row("first"))
        try:
            notice = await next_notice(lambda _: True)
            assert [item["actionId"] for item in notice.actions] == ["approve", "reject"]
            assert "private file contents" not in str(notice)
            assert notice.context["toolInput"] == {"file_path": "C:\\Temp\\test.txt"}
            assert not (await runtime.respond_interaction("other", notice.notice_id, "approve")).ok
            assert not (await runtime.respond_interaction("session", notice.notice_id, "always_allow")).ok
            # The native element may look identical when a later turn calls the same tool.
            write(tool_row("second"))
            assert not (await runtime.respond_interaction("session", notice.notice_id, "approve")).ok
            assert not actions
            next_request = await next_notice(lambda item: item.notice_id != notice.notice_id)
            result = await runtime.respond_interaction(
                "session", next_request.notice_id, "reject", {"key": "spoofed"},
            )
            assert result.ok
            request, = actions
            assert request["operation"] == "respond_approval"
            assert request["key"] == card["key"] and request["action"] == "reject"
            assert request["transcript"] == str(session.transcript)
            assert request["length"] == session.transcript.stat().st_size
            assert host.notice_upserts[-1].status == "resolved"
            assert host.notice_upserts[-1].context["decision"] == "rejected"
            assert not (await runtime.respond_interaction("session", next_request.notice_id, "approve")).ok
        finally:
            await runtime._desktop.stop()

    asyncio.run(run())


def test_native_approval_ignores_resolved_tools_and_ambiguous_targets(tmp_path):
    from connector.runtimes.claude.desktop_approvals import NativeTool, match_approval, pending_tools

    desktop_session = make_session(tmp_path)
    base = {"sessionId": EXTERNAL_ID, "entrypoint": desktop.DESKTOP_ENTRYPOINT}
    tool_id = "call_1"
    command = {"type": "tool_use", "id": tool_id, "name": "Bash", "input": {"command": "echo hello"}}
    with desktop_session.transcript.open("w", encoding="utf-8") as stream:
        for role, content in [
            ("assistant", command),
            ("user", {"type": "tool_result", "tool_use_id": tool_id}),
        ]:
            stream.write(json.dumps({**base, "type": role, "message": {"content": [content]}}) + "\n")
    assert not pending_tools(desktop_session)

    tool = NativeTool(tool_id, "Bash", "command", "echo hello")
    card = {"key": "c" * 64, "kind": "bash", "title": "Allow Claude to run?", "details": "echo hello"}
    assert match_approval(card, (tool,)).tool == tool
    assert match_approval({**card, "details": "echo hello\necho extra"}, (tool,)) is None
    assert match_approval(card, (tool, NativeTool("call_2", "Bash", "command", "echo hello"))) is None


def test_desktop_state_refreshes_selections_without_changing_turn_status(monkeypatch):
    settings = {EXTERNAL_ID: DesktopSettings("gateway-model", "xhigh", "bypassPermissions")}
    monkeypatch.setattr(claude_runtime, "read_desktop_settings", lambda: settings)

    async def run():
        runtime = _runtime()
        await runtime._session_states.update("session", EXTERNAL_ID, "running")
        state = await runtime.get_session_state("session", EXTERNAL_ID)
        assert state.status == "running"
        catalogs = state.metadata["selectionCatalogs"]
        model, = catalogs["model"]["models"]
        permission, = catalogs["permission"]["permissions"]
        assert model["displayName"] == "gateway-model"
        assert model["reasoningItems"][0]["selectionId"] == state.selections["model"]
        assert permission["id"] == "bypassPermissions"
        assert permission["selectionId"] == state.selections["permission"]

        settings[EXTERNAL_ID] = DesktopSettings("claude-fable-5", None, "plan")
        refreshed = await runtime.get_session_state("session", EXTERNAL_ID)
        assert refreshed.status == "running"
        assert refreshed.selections != state.selections
        assert refreshed.metadata["selectionCatalogs"]["model"]["models"][0]["displayName"] == "Claude Fable 5"

    asyncio.run(run())


def test_desktop_settings_change_marks_unchanged_history_for_sync():
    async def run():
        host = _RecordingHost()
        reader = _runtime(host=host)._session_reader
        sdk_session = SimpleNamespace(session_id=EXTERNAL_ID, last_modified=1000)
        settings = DesktopSettings("gateway-model", "xhigh", "default")
        first = await reader._session_meta_from_sdk_session(
            sdk_session, external_session_id=EXTERNAL_ID, force=False, desktop_settings=settings,
        )
        sync = first.metadata["sync"]
        await host.sync_state_write(sync["key"], {"marker": sync["marker"]})
        await host.sync_state_write(history_cursor_key(EXTERNAL_ID), {"messageCount": 1})
        unchanged = await reader._session_meta_from_sdk_session(
            sdk_session, external_session_id=EXTERNAL_ID, force=False, desktop_settings=settings,
        )
        changed = await reader._session_meta_from_sdk_session(
            sdk_session, external_session_id=EXTERNAL_ID, force=False,
            desktop_settings=DesktopSettings("gateway-model", "xhigh", "plan"),
        )
        assert not unchanged.metadata["sync"]["requires_timeline_sync"]
        assert changed.metadata["sync"]["requires_timeline_sync"]

    asyncio.run(run())


def test_desktop_native_choices_and_confirmed_writes(monkeypatch, tmp_path):
    session = make_session(tmp_path)
    monkeypatch.setattr(claude_runtime, "find_desktop_session", lambda external_id: session)
    metadata = {"sessionId": LOCAL_ID, "cliSessionId": EXTERNAL_ID,
                "model": "model-a", "effort": "xhigh", "permissionMode": "default"}
    session.metadata.write_text(json.dumps(metadata), encoding="utf-8")
    monkeypatch.setattr(claude_runtime, "read_desktop_settings", lambda: {
        EXTERNAL_ID: DesktopSettings.from_metadata(json.loads(session.metadata.read_text(encoding="utf-8"))),
    })

    def models(selected):
        return [{"name": name, "selected": name == selected} for name in ("Model A 1", "Model B 2")]

    async def call(bound_session, request, **kwargs):
        assert bound_session == session
        if request["operation"] == "settings":
            return {"status": "settings", "data": {
                "model": models("Model A 1"),
                "permission": [{"name": "Ask permissions 1"}, {"name": "Plan mode 2"}],
                "effort": [{"value": 3, "max": 4}],
            }}
        if request["kind"] == "model":
            assert request["value"] == "Model B 2"
            metadata["model"] = "model-b"
            response = models("Model B 2")
        elif request["kind"] == "effort":
            assert request["value"] == 2 and request["expectedModel"] == "Model B 2"
            metadata["effort"] = "high"
            response = [{"value": 2, "max": 4}]
        else:
            assert request["kind"] == "permission" and request["value"] == "Plan mode 2"
            metadata["permissionMode"] = "plan"
            response = [{"name": "Plan mode 2", "selected": True}]
        session.metadata.write_text(json.dumps(metadata), encoding="utf-8")
        return {"status": "settings", "data": response}

    async def run():
        runtime = _runtime()
        helper = AsyncMock(side_effect=call)
        monkeypatch.setattr(desktop, "call_desktop_helper", helper)
        catalog = await runtime.read_session_selection_catalog("session", EXTERNAL_ID, "model")
        assert [item["displayName"] for item in catalog["models"]] == ["Model A", "Model B"]
        assert len(catalog["models"][0]["reasoningItems"]) == 5
        permission_catalog = await runtime.read_session_selection_catalog("session", EXTERNAL_ID, "permission")
        plan = next(item["selectionId"] for item in permission_catalog["permissions"] if item["id"] == "plan")
        assert (await runtime.update_session_selections(
            "session", EXTERNAL_ID, {"model": model_menu_id("Model B 2")},
        )).ok
        assert (await runtime.update_session_selections(
            "session", EXTERNAL_ID, {"model": model_menu_id("Model B 2", "high")},
        )).ok
        assert (await runtime.update_session_selections("session", EXTERNAL_ID, {"permission": plan})).ok
        state = await runtime.get_session_state("session", EXTERNAL_ID)
        assert state.selections == {"model": model_menu_id("Model B 2", "high"), "permission": plan}
        before = helper.await_count
        result = await runtime.update_session_selections("session", EXTERNAL_ID, {"permission": "some-other-mode"})
        assert not result.ok and helper.await_count == before

    asyncio.run(run())
