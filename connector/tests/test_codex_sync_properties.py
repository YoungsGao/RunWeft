"""Regression properties for independently owned Codex windows and model catalogs."""

import asyncio
import json
import sqlite3
from contextlib import closing
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import pytest
from hypothesis import given, settings
from hypothesis import strategies as st
from test_codex_incremental_reads import NativeHistory, boot
from test_codex_runtime import FakeCodexClient

from connector.runtimes.codex.ipc import local_owner
from connector.runtimes.codex.runtime import CodexRuntime, _CodexIpcWriteRoute
from connector.runtimes.codex.sdk import binary
from connector.runtimes.codex.sdk.client import CodexSdkClient, codex_turn_start_payload
from connector.runtimes.codex.sdk.runtime_client import CodexStartTurnRequest
from connector.runtimes.codex.sessions.rollout_settings import MAX_SCAN_BYTES

slugs = st.from_regex(r"gpt-[0-9]{1,3}\.[0-9]{1,2}-[a-z]{1,8}", fullmatch=True)
efforts = st.sampled_from(["low", "high", "max", "ultra", "persistent", "future"])


@given(slugs, efforts, st.booleans(), st.booleans())
@settings(max_examples=24, deadline=None)
def test_busy_cold_read_matches_native_settings_even_beyond_tail(
    model, effort, long, full
):
    async def run(root):
        client = NativeHistory(root, count=1)
        client.turns[0]["status"] = "inProgress"
        client.persist()
        client.results["model/list"]["models"] = [{"id": model, "efforts": [effort]}]
        with client.path.open("ab") as file:
            offset = file.tell()
            payload = {
                "turn_id": "turn_0",
                "model": model,
                "effort": effort,
                "approval_policy": "never" if full else "on-request",
                "approvals_reviewer": "user",
                "sandbox_policy": {
                    "type": "danger-full-access" if full else "workspace-write"
                },
            }
            file.write(
                json.dumps({"type": "turn_context", "payload": payload}).encode()
                + b"\n"
            )
            if long:
                file.write(b'{"response":"' + b"x" * MAX_SCAN_BYTES + b'"}\n')
        with closing(sqlite3.connect(client.db_path)) as db, db:
            db.execute(
                "ALTER TABLE thread_turns ADD COLUMN rollout_byte_offset INTEGER"
            )
            db.execute("UPDATE thread_turns SET rollout_byte_offset=?", (offset,))
        runtime, _, _ = boot(root / "checkpoint", client)
        state = await runtime.get_session_state("session", "thread_1")
        assert state.status == "running"
        assert state.metadata["turn_id"] == "turn_0"
        selected = (await runtime.list_model_catalog()).models[0].reasoning_items[0]
        permissions = (await runtime.list_permission_catalog()).permissions
        mode = "full_access" if full else "request_approval"
        assert state.selections == {
            "model": selected.selection_id,
            "permission": next(p.selection_id for p in permissions if p.id == mode),
        }
        assert not any(op == "thread/resume" for op, _ in client.requests)
        params = codex_turn_start_payload(
            CodexStartTurnRequest("thread_1", "test", model=model, effort=effort)
        )
        assert (params["model"], params["effort"]) == (model, effort)

    with TemporaryDirectory() as folder:
        asyncio.run(run(Path(folder)))


@given(slugs, efforts, st.booleans(), st.booleans())
@settings(max_examples=25, deadline=None)
def test_live_catalog_refresh_is_scoped_deduplicated_and_preserves_last_good(
    model, effort, hidden, gateway
):
    async def run(home):
        client = FakeCodexClient()
        runtime, _, _ = boot(home / "checkpoint", client)
        runtime.config.values["codexHome"] = str(home)
        if gateway:
            runtime.config.values["modelGateway"] = {"name": "different provider"}
        first = await runtime.list_model_catalog()
        extra = {
            "slug": model,
            "visibility": "hide" if hidden else "list",
            "supported_reasoning_levels": [{"effort": effort}],
            "base_instructions": "private",
        }
        cache = home / "models_cache.json"
        cache.write_text(json.dumps({"models": [extra, extra, None]}))
        refreshed = await runtime.list_model_catalog()
        assert sum(m.id == model for m in refreshed.models) == int(
            not hidden and not gateway
        )
        assert "private" not in str(refreshed)
        assert refreshed.models[: len(first.models)] == first.models
        client.results["model/list"]["models"].append(
            {"id": model, "efforts": [effort]}
        )
        runtime._lifecycle._refresh_after = 0
        reads = await asyncio.gather(*(runtime.list_model_catalog() for _ in range(6)))
        assert all(sum(m.id == model for m in result.models) == 1 for result in reads)
        assert sum(op == "model/list" for op, _ in client.requests) == 2
        cache.write_text("{")
        runtime._lifecycle._refresh_after = 0
        client.list_models = AsyncMock(side_effect=TimeoutError)
        assert await runtime.list_model_catalog() == reads[-1]

    with TemporaryDirectory() as folder:
        asyncio.run(run(Path(folder)))


@given(st.sampled_from(["match", "change", "reset", "unknown"]), st.booleans())
def test_locked_writer_never_drops_an_explicit_change(action, echo):
    async def run():
        client = FakeCodexClient()
        client.results["thread/read"] = {
            "thread": {"id": "thread", "model": "gpt-plain"}
        }
        client.enqueue_external = AsyncMock(return_value="receipt")
        runtime, _, _ = boot(Path("unused.json"), client)
        actual = (await runtime.list_model_catalog()).models[1].selection_id
        selection = {
            "model": actual
            if action == "match"
            else None
            if action == "reset"
            else "changed"
        }
        if action == "unknown":
            selection = {"other": actual}
        with (
            patch.dict("os.environ", RUNWEFT_CODEX_NATIVE_QUEUE="1"),
            patch.object(
                CodexRuntime,
                "_ipc_route_for_write",
                return_value=_CodexIpcWriteRoute("blocked"),
            ),
            patch.object(local_owner, "control", AsyncMock(return_value=None)),
        ):
            if echo:
                response = await runtime.update_session_selections(
                    "session", "thread", selection
                )
                assert response.ok == (action == "match")
            result = await runtime.start_turn(
                "session", "thread", "text", selection, client_message_id="id"
            )
            assert result.ok == (action == "match")
            assert client.enqueue_external.await_count == int(action == "match")
            assert not any(op == "thread/resume" for op, _ in client.requests)

    asyncio.run(run())


@given(st.integers(min_value=1, max_value=9), st.booleans())
def test_model_discovery_follows_all_pages_and_rejects_cursor_cycles(count, cycle):
    async def page(method, params, response_model):
        assert method == "model/list" and params["includeHidden"] is False
        i = int(params["cursor"])
        return {
            "data": [{"id": str(i)}],
            "nextCursor": str(i + 1) if i < count else "1" if cycle else None,
        }

    async def run():
        sdk = SimpleNamespace(
            models=AsyncMock(return_value={"data": [{"id": "0"}], "nextCursor": "1"}),
            _client=SimpleNamespace(request=page),
        )
        client = CodexSdkClient(sdk)
        if cycle:
            with pytest.raises(RuntimeError, match="pagination"):
                await client.list_models()
        else:
            assert [m["id"] for m in (await client.list_models()).models] == [
                str(i) for i in range(count + 1)
            ]

    asyncio.run(run())


@given(st.booleans(), st.booleans(), st.booleans(), st.booleans())
def test_only_opted_in_system_runtime_prefers_signed_desktop(
    enabled, signed, pinned, system
):
    with TemporaryDirectory() as folder:
        exe = Path(folder) / "OpenAI/Codex/bin/version/codex.exe"
        exe.parent.mkdir(parents=True)
        exe.touch()
        with (
            patch.dict(
                "os.environ",
                RUNWEFT_CODEX_NATIVE_QUEUE=str(int(enabled)),
                LOCALAPPDATA=folder,
            ),
            patch.object(binary.sys, "platform", "win32"),
            patch.object(binary, "_signed_desktop_binary", return_value=signed),
            patch.object(binary, "codex_version_error", return_value=None),
            patch.object(
                binary, "find_executable_on_path", side_effect=lambda name, _: name
            ),
        ):
            choice = binary.select_codex_runtime_binary(
                "prefer_system" if system else "sdk_bundled",
                {},
                binary.LoginShellPathResult(None, None),
                configured_path="manual" if pinned else None,
            )
            if pinned:
                assert choice.codex_bin == "manual"
            elif not system:
                assert choice.source == "sdk_bundled"
            else:
                assert choice.codex_bin == (str(exe) if enabled and signed else "codex")


@given(st.sampled_from("CDEZ"), st.text(alphabet="abc XYZ中文019#%", min_size=1, max_size=30))
def test_windows_extended_drive_history_opens_same_readonly_database(drive, folder):
    from pathlib import PureWindowsPath
    from connector.runtimes.codex.sessions.history_index import _readonly_uri

    local = PureWindowsPath(drive + ":/", folder, "thread_history_1.sqlite")
    extended = PureWindowsPath("\\\\?\\" + str(local))
    assert _readonly_uri(extended) == local.as_uri() + "?mode=ro"
    assert _readonly_uri(local) == _readonly_uri(extended)


@pytest.mark.parametrize("opens", [True, False])
def test_external_stop_navigation_never_sends_an_interrupt(monkeypatch, opens):
    from test_codex_ipc_deeplink import THREAD, _Client, _Desktop, _Follower, _runtime

    desktop = _Desktop(opens=opens)
    desktop.install(monkeypatch)
    client = _Client()
    client.initialized = False
    follower = _Follower([])
    runtime = _runtime(follower, client)
    result = asyncio.run(runtime.execute_command("sess_1", "open-in-codex-app", THREAD))
    assert result.ok == opens
    assert desktop.opened == [f"codex://threads/{THREAD}"]
    assert client.calls == [] and follower.follow_calls == []
    assert not result.result.get("interrupted")


@given(slugs, efforts, st.booleans(), st.booleans())
@settings(max_examples=16, deadline=None)
def test_managed_thread_defaults_are_visible_without_sending_unrequested_overrides(
    model, effort, choose_model, choose_permission
):
    from connector.runtimes.codex.sdk.runtime_client import CodexThreadResult

    async def run(home):
        client = FakeCodexClient()
        client.results["model/list"]["models"] = [{"id": model, "efforts": [effort, "other"]}]
        runtime, _, _ = boot(home / "checkpoint", client)
        choices = (await runtime.list_model_catalog()).models[0].reasoning_items
        permissions = {p.id: p.selection_id for p in (await runtime.list_permission_catalog()).permissions}
        client.start_thread = AsyncMock(return_value=CodexThreadResult(
            "thread_new", {"id": "thread_new"},
            {"model": model, "reasoningEffort": effort, "approvalPolicy": "on-request",
             "approvalsReviewer": "user", "sandbox": {"type": "workspaceWrite"}},
        ))
        selections = {}
        if choose_model:
            selections["model"] = choices[1].selection_id
        if choose_permission:
            selections["permission"] = permissions["auto_review"]
        result = await runtime.create_and_start_session(
            "sess_team_1", "hello", cwd=str(home), selections=selections,
        )
        assert result.ok
        state = await runtime.get_session_state("sess_team_1", "thread_new")
        assert state.status == "running"
        assert state.selections == {
            "model": choices[0].selection_id, "permission": permissions["request_approval"], **selections,
        }
        sent = next(p for op, p in client.requests if op == "turn/start")
        assert sent.get("model") == (model if choose_model else None)
        assert sent.get("effort") == ("other" if choose_model else None)
        assert sent.get("sandbox") == ("workspace-write" if choose_permission else None)
        assert client.start_thread.await_args.args[0].approvals_reviewer == ("auto_review" if choose_permission else None)
        assert not any(op == "thread/resume" for op, _ in client.requests)

    with TemporaryDirectory() as folder:
        asyncio.run(run(Path(folder)))


@given(st.booleans(), st.booleans(), st.booleans())
@settings(deadline=None)
def test_managed_selection_recovery_respects_pending_choices_and_turn_identity(pending, stale, partial):
    async def run(home):
        client = NativeHistory(home, count=1)
        client.results["model/list"]["models"] = [{"id": "astra", "efforts": ["high", "low"]}]
        runtime, _, _ = boot(home / "checkpoint", client)
        with client.path.open("a") as f:
            f.write(json.dumps({"type":"turn_context","payload":{
                "turn_id":"older" if stale else "turn_0", "model":"astra","effort":"high",
                "approval_policy":"on-request","approvals_reviewer":"user",
                "sandbox_policy":{"type":"workspace-write"},
            }}) + "\n")
        choices = (await runtime.list_model_catalog()).models[0].reasoning_items
        existing = {"model": choices[1].selection_id} if partial else {}
        await runtime._session_states.update(
            "sess_team_1", "thread_1", "running", selections=existing,
            metadata={"source":"codex.turn/start","turn_id":"turn_0",
                      "pendingSelectionScopes":["permission"] if pending else []},
        )
        state = await runtime.get_session_state("sess_team_1", "thread_1")
        assert state.status == "running"
        if pending or stale:
            assert state.selections == existing
        else:
            assert state.selections["model"] == existing.get("model", choices[0].selection_id)
            assert state.selections["permission"] == (await runtime.list_permission_catalog()).permissions[0].selection_id
        assert not any(op == "thread/resume" for op, _ in client.requests)

    with TemporaryDirectory() as folder:
        asyncio.run(run(Path(folder)))
