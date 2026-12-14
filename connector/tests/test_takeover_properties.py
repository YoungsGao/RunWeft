"""Generated interleavings for an external owner, its history and the Connector."""

import asyncio
from contextlib import asynccontextmanager
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

from hypothesis import given, settings
from hypothesis import strategies as st
from test_codex_incremental_reads import boot
from test_codex_runtime import FakeCodexClient

from connector.runtime_protocol import RuntimeOperationResult, RuntimeTimelineItem, SessionState
from connector.server.runtime_host import _timeline_item_payload
from connector.server.runtime_rpc_payloads import server_payload_without_turn_data
from connector.server.runtime_turn_rpc import dispatch_session_send_message
from connector.runtimes.codex.domain.capabilities import (
    CodexCapabilityContext,
    session_can_interrupt,
    session_can_steer,
)
from connector.runtimes.codex.ipc import local_owner
from connector.runtimes.codex.runtime import CodexRuntime, _CodexIpcWriteRoute
from connector.runtimes.codex.sessions.history_index import NativeThreadActivity
from connector.runtimes.codex.sessions.reader import reconcile_native_activity

ids = st.text(alphabet="abc0123456789-", min_size=1, max_size=20)
terminal = st.sampled_from(["interrupted", "failed", "completed"])
active = st.sampled_from(["running", "waiting", "waiting_approval", "blocked"])


@given(
    ids, st.integers(0, 6), st.booleans(), st.booleans(), st.booleans(), st.booleans()
)
def test_only_matching_active_owner_can_interrupt(
    tid, page, owned, exact, running, lost
):
    """Pagination, re-used cursors and stale clicks must never target a different turn."""
    writes = []
    latest = {"id": tid, "status": "inProgress" if running else "completed"}

    @asynccontextmanager
    async def connection(*args, **kwargs):
        yield None

    async def rpc(ws, method, params):
        if method == "thread/loaded/list":
            index = int(params.get("cursor", 0))
            return {
                "data": ["target" if owned and index == page else "other"],
                "nextCursor": str(min(index + 1, page)),
            }
        if method == "thread/turns/list":
            assert params["threadId"] == "target"
            return {"data": [latest]}
        if method == "turn/interrupt":
            writes.append(params)
            if lost:
                raise TimeoutError
            latest["status"] = "interrupted"
        else:
            assert method == "initialize"
        return {}

    async def check():
        turn = tid if exact else tid + "!"
        probe = await local_owner.control("target", turn_id=turn, probe=True)
        allowed = owned and exact and running
        assert bool(probe and probe.ok) == allowed
        assert not writes
        reply = await local_owner.control("target", turn_id=turn)
        assert writes == ([{"threadId": "target", "turnId": tid}] if allowed else [])
        if not owned:
            assert reply is None
        elif not allowed:
            assert reply.code == "turn_changed"
        elif lost:
            assert reply.code == "outcome_unknown"
        else:
            assert (
                reply.ok
                and reply.result["interrupted"]
                and latest["status"] == "interrupted"
            )

    with (
        patch.dict("os.environ", RUNWEFT_CODEX_OWNER_TOKEN_FILE="test-only"),
        patch.object(Path, "read_text", return_value="a" * 48),
        patch.object(local_owner, "connect", connection),
        patch.object(local_owner, "_rpc", rpc),
    ):
        asyncio.run(check())


@settings(max_examples=48, deadline=None)
@given(
    ids,
    st.text(min_size=1, max_size=80),
    st.booleans(),
    st.sampled_from(["absent", "accepted", "uncertain", "busy", "queue-lost"]),
)
def test_one_delivery_across_route_changes(mid, content, followed, outcome):
    async def check():
        client = FakeCodexClient()
        enqueue = AsyncMock(return_value="receipt")
        if outcome == "queue-lost":
            enqueue.side_effect = TimeoutError
        client.enqueue_external = enqueue
        runtime, _, _ = boot(Path("unused.json"), client)
        routes = [_CodexIpcWriteRoute("blocked")]
        if followed:
            routes.insert(0, _CodexIpcWriteRoute("followed", thread=object()))
        controller = SimpleNamespace(
            start_turn=AsyncMock(
                return_value=RuntimeOperationResult(False, "codex_ipc_no_client_found")
            )
        )
        owner = {
            "absent": None,
            "queue-lost": None,
            "accepted": RuntimeOperationResult(result={"turnId": mid}),
            "uncertain": RuntimeOperationResult(False, "outcome_unknown"),
            "busy": RuntimeOperationResult(False, "session_busy"),
        }[outcome]
        with (
            patch.dict("os.environ", RUNWEFT_CODEX_NATIVE_QUEUE="1"),
            patch.object(CodexRuntime, "_ipc_route_for_write", side_effect=routes),
            patch.object(CodexRuntime, "_ipc_controller", return_value=controller),
            patch.object(
                local_owner, "control", new=AsyncMock(return_value=owner)
            ) as send,
        ):
            result = await runtime.start_turn(
                "session", "thread", content, client_message_id=mid
            )
        send.assert_awaited_once_with("thread", text=content, message_id=mid)
        assert controller.start_turn.await_count == int(followed)
        if owner is not None:
            enqueue.assert_not_awaited()
            assert result is owner
        else:
            enqueue.assert_awaited_once_with("thread", content, mid)
            if outcome == "queue-lost":
                assert result.code == "native_queue_unconfirmed"
            else:
                assert result.ok and result.result["nativeQueueId"] == "receipt"

    asyncio.run(check())


@given(
    st.one_of(active, st.sampled_from(["idle", "error"])),
    st.booleans(),
    st.booleans(),
    st.booleans(),
)
def test_stop_and_steer_have_distinct_ownership_rules(status, sdk, owner, connected):
    ctx = CodexCapabilityContext(
        "connector",
        1,
        connected,
        "session",
        "thread",
        status,
        sdk,
        native_interrupt=owner,
    )
    assert session_can_interrupt(ctx) == (
        connected and status not in {"idle", "error"} and (sdk or owner)
    )
    assert session_can_steer(ctx) == (connected and status == "running" and sdk)


@given(ids, active, terminal)
def test_history_never_ends_a_newer_sdk_turn(turn, status, outcome):
    cached = SessionState(
        "session", "thread", "codex", status, metadata={"turn_id": turn}
    )
    for evidence in (
        NativeThreadActivity("idle", turn + "-old", outcome, "terminal"),
        NativeThreadActivity("running", turn + "-old", "inProgress", "recent"),
    ):
        assert (
            reconcile_native_activity(
                session_id="session",
                external_session_id="thread",
                cached=cached,
                native_activity=evidence,
            )
            is cached
        )


@settings(max_examples=22, deadline=None)
@given(st.lists(ids, min_size=2, max_size=7, unique=True), terminal)
def test_observed_turn_supersedes_history_without_stealing_sdk_handles(turns, outcome):
    async def check():
        runtime, _, _ = boot(Path("unused.json"), FakeCodexClient())
        states = runtime._session_states
        first = None
        for turn in turns:
            observed = reconcile_native_activity(
                session_id="s",
                external_session_id="t",
                cached=states.get("s"),
                native_activity=NativeThreadActivity(
                    "running", turn, "inProgress", "owner"
                ),
            )
            current = await runtime._turns.reconcile_history_state(
                observed, states.get("s")
            )
            first = first or current
            assert states.get("s").metadata["turn_id"] == turn
            assert "s" not in runtime._active_turn_ids
        # A suspended read finishing after the newer one must have no effect.
        assert await runtime._turns.reconcile_history_state(first, first) is current
        end = reconcile_native_activity(
            session_id="s",
            external_session_id="t",
            cached=current,
            native_activity=NativeThreadActivity(
                "idle", turns[-1], outcome, "terminal"
            ),
        )
        assert (
            await runtime._turns.reconcile_history_state(end, current)
        ).status == "idle"
        assert states.get("s").status == "idle"

    with patch.dict("os.environ", RUNWEFT_CODEX_OWNER_TOKEN_FILE="test-only"):
        asyncio.run(check())


@settings(max_examples=20, deadline=None)
@given(ids, st.sampled_from(["turn", "thread", "same"]))
def test_stop_cannot_redirect_to_a_new_turn_during_refresh(tid, change):
    async def check():
        runtime, _, _ = boot(Path("unused.json"), FakeCodexClient())
        meta = {"source": "codex.thread_history.state", "turn_id": tid}
        await runtime._session_states.update("s", "thread", "running", metadata=meta)
        latest = SessionState(
            "s",
            "next" if change == "thread" else "thread",
            "codex",
            "running",
            metadata={**meta, "turn_id": tid + "!" if change == "turn" else tid},
        )
        with (
            patch.object(CodexRuntime, "get_session_state", return_value=latest),
            patch.object(
                local_owner, "control", return_value=RuntimeOperationResult()
            ) as stop,
        ):
            result = await runtime._interrupt_session("s")
        if change == "same":
            stop.assert_awaited_once_with("thread", turn_id=tid)
            assert result.ok
        else:
            stop.assert_not_awaited()
            assert result.code == "turn_changed"

    asyncio.run(check())


@given(ids, st.booleans())
@settings(max_examples=25, deadline=None)
def test_acknowledgement_cannot_clear_a_replacement_turn(tid, replace_turn):
    async def check():
        client = FakeCodexClient()
        runtime, _, _ = boot(Path("unused.json"), client)
        await runtime._session_states.update(
            "s", "thread", "running", metadata={"turn_id": tid}
        )
        runtime._active_turn_ids["s"] = tid

        async def interrupt(request):
            assert request.turn_id == tid
            if replace_turn:
                runtime._active_turn_ids["s"] = tid + "!"
                await runtime._session_states.update(
                    "s", "thread", "running", metadata={"turn_id": tid + "!"}
                )

        client.interrupt_turn = AsyncMock(side_effect=interrupt)
        stale = await runtime.interrupt_session("s", expected_turn_id=tid + "!")
        assert stale.code == "turn_changed"
        client.interrupt_turn.assert_not_awaited()
        result = await runtime.interrupt_session("s", expected_turn_id=tid)
        assert result.ok
        client.interrupt_turn.assert_awaited_once()
        assert runtime._active_turn_ids.get("s") == (
            tid + "!" if replace_turn else None
        )
        assert runtime._session_states.get("s").status == (
            "running" if replace_turn else "idle"
        )

    asyncio.run(check())


@given(ids, st.booleans(), st.booleans())
@settings(max_examples=24, deadline=None)
def test_private_and_managed_controls_agree_across_snapshot_fields(tid, managed, busy):
    async def check():
        runtime, _, _ = boot(Path("unused.json"), FakeCodexClient())
        state = SessionState(
            "s",
            "thread",
            "codex",
            "running" if busy else "idle",
            metadata={
                "source": "codex.thread_history.state",
                "turn_id": tid,
                "externalTextOnly": True,
            },
        )
        with (
            patch.dict("os.environ", RUNWEFT_CODEX_OWNER_TOKEN_FILE="test"),
            patch.object(CodexRuntime, "_external_text_only", return_value=True),
            patch.object(
                local_owner,
                "control",
                return_value=RuntimeOperationResult() if managed else None,
            ),
        ):
            caps = await runtime._control_snapshot("s", "thread", state)
        actions = {entry.capability_id: entry for entry in caps.capabilities}
        control = actions["session.send_message"].metadata["control"]
        assert control == caps.metadata["control"]
        assert control["turnId"] == (tid if busy else None)
        assert control["owner"] == ("managed" if managed else "external")
        assert (
            control["interrupt"]
            == actions["session.interrupt"].available
            == (managed and busy)
        )
        assert not control["settingsWritable"] and not control["attachments"]
        assert (
            not actions["runtime.attachment"].available
            and not actions["session.steer"].available
        )

    asyncio.run(check())


@given(ids, st.sampled_from(["user", "assistant"]), st.booleans(), st.booleans())
def test_delivery_turn_survives_transport_projection(turn, role, correlated, codex):
    source = {"runtime": "codex" if codex else "other"}
    if correlated:
        source["clientMessageId"] = "client"
    item = RuntimeTimelineItem(
        id="item", session_id="s", turn_id=turn, type="message", status="done",
        role=role, source=source, order_seq=1, content_hash="hash",
        content={"turnId": "private"},
    )
    notice = {
        "items": [_timeline_item_payload(item)],
        "state": {
            "sessionId": "s", "externalSessionId": "t", "runtime": "codex",
            "status": "running", "metadata": {"turn_id": turn, "nested": {"turn_id": "private"}},
        },
        "metadata": {"turnId": "private", "control": {
            "threadId": "t", "turnId": turn, "sendMode": "direct",
            "settingsWritable": False, "interrupt": True,
        }},
    }
    wire = server_payload_without_turn_data(notice)
    assert wire == server_payload_without_turn_data(wire)
    assert wire["state"]["metadata"] == {"turn_id": turn, "nested": {}}
    assert wire["metadata"]["control"]["turnId"] == turn
    assert "turnId" not in wire["metadata"]
    message = wire["items"][0]
    assert message["content"] == {}
    expected = turn if codex and correlated and role == "user" else None
    assert message.get("turnId") == expected


@given(ids, st.booleans(), st.booleans(), st.booleans())
def test_only_successful_direct_send_exposes_turn_reference(turn, ok, native, codex):
    result = {"turnId": turn, "turn": {"private": True}}
    if native:
        result["nativeQueueId"] = "queue"
    runtime = SimpleNamespace(
        start_turn=AsyncMock(return_value=RuntimeOperationResult(ok=ok, result=result))
    )
    payload = asyncio.run(dispatch_session_send_message(runtime, {
        "runtime": "codex" if codex else "other", "sessionId": "s",
        "content": "text", "clientMessageId": "client",
    }))
    assert payload.get("turnId") == (turn if ok and codex and not native else None)
    assert "turn" not in payload
