"""Agent Platform Runtime Protocol operations and acknowledged SSE replay."""

import asyncio
import json
from typing import Any

import httpx
import pytest

from connector.runtime_protocol.host import RuntimeHostClient
from connector.runtime_protocol.models import RuntimeAttachment, RuntimeTimelineItem
from connector.runtimes.ap_agent import (
    ROLES,
    AgentPlatformProvider,
    AgentPlatformRuntime,
)
from connector.runtimes.providers import default_runtime_providers


class RecordingHost(RuntimeHostClient):
    """Capture live calls separately from acknowledged database writes."""

    def __init__(self) -> None:
        self.live: list[tuple[str, Any]] = []
        self.durable: list[dict[str, Any]] = []
        self.receipt: dict[str, Any] = {}
        self.finished = asyncio.Event()
        self.fail_once = True

    @property
    def connector_id(self) -> str:
        return "connector"

    @property
    def runtime_id(self) -> str:
        return "rti_platform"

    async def session_meta_upsert(self, *args: Any, **kwargs: Any) -> None:
        self.live.append(("meta", kwargs))

    async def timeline_item_upsert(self, item: RuntimeTimelineItem) -> None:
        self.live.append(("message", item))

    async def session_state_update(self, *args: Any, **kwargs: Any) -> None:
        self.live.append(("state", kwargs["metadata"]["ap_state"]))

    async def notice_upsert(self, notice: Any) -> None:
        self.live.append(("notice", notice.status))

    async def runtime_health_update(self, status: str, *args: Any) -> None:
        self.live.append(("health", status))

    async def sync_state_read(self, key: str) -> dict[str, Any]:
        return self.receipt

    async def sync_state_write(self, key: str, value: dict[str, Any]) -> None:
        self.receipt = dict(value)
        if value.get("finished"):
            self.finished.set()

    async def publish_runtime_notifications(
        self,
        runtime: str,
        notifications: list[dict[str, Any]],
        **kwargs: Any,
    ) -> None:
        assert runtime == "ap-researcher" and kwargs["runtime_id"] == self.runtime_id
        if (
            self.fail_once
            and notifications[0]["method"] == "timeline.sync"
            and notifications[0]["params"]["items"][0]["id"] == "ap-2"
        ):
            self.fail_once = False
            raise ConnectionError("temporary ingest failure")
        self.durable.extend(notifications)


def test_provider_config(monkeypatch: pytest.MonkeyPatch) -> None:
    """Exercise discovery, configuration, and environment-key validation."""

    async def exercise() -> None:
        providers = {
            provider.runtime_type: provider for provider in default_runtime_providers()
        }
        assert all(
            isinstance(providers[f"ap-{role}"], AgentPlatformProvider) for role in ROLES
        )
        with pytest.raises(ValueError, match="Unknown"):
            AgentPlatformProvider("gate")
        provider = AgentPlatformProvider("researcher")
        schema = (await provider.discover()).config_schema
        assert schema.schema["properties"]["api_key"]["writeOnly"]
        for overrides in (
            {"endpoint": 123},
            {"endpoint": "file:///tmp/api"},
            {"endpoint": "https://u:p@host"},
            {"endpoint": "https://host:bad"},
            {"api_key": "bad key"},
            {"api_key": "${not_valid}"},
            {"budget_per_request": True},
            {"budget_per_request": 0},
            {"budget_per_request": float("nan")},
            {"profile": "unknown"},
            {"scenario": ""},
            {"wsl_paths": "yes"},
            {"unknown": False},
        ):
            with pytest.raises((ValueError, TypeError)):
                await provider.validate_config({"api_key": "test-token", **overrides})
        config = await provider.validate_config({"api_key": "${AP_TEST_RUNTIME_TOKEN}"})
        monkeypatch.delenv("AP_TEST_RUNTIME_TOKEN", raising=False)
        with pytest.raises(ValueError, match="AP_TEST_RUNTIME_TOKEN"):
            await provider.create_runtime(config, RecordingHost())
        monkeypatch.setenv("AP_TEST_RUNTIME_TOKEN", "test-token")
        runtime = await provider.create_runtime(config, RecordingHost())
        try:
            assert runtime.identity.runtime_id == "rti_platform"
            assert runtime.identity.protocol_version == "1.1"
            assert (await runtime.get_config()).values["profile"] == "mixed"
        finally:
            await runtime.stop()

    asyncio.run(exercise())


def event(index: int, kind: str, **fields: Any) -> dict[str, Any]:
    """Create a numbered event matching the Platform's SSE and replay payloads."""
    return {"id": index, "order": index, "kind": kind, "run_id": "run-test", **fields}


def test_run_operations_and_sse_retry() -> None:
    """Replay from the last acknowledged event and preserve run bindings."""

    async def exercise() -> None:
        host = RecordingHost()
        events = [
            event(1, "run_created", message="Do it", client_message_id="initial"),
            event(2, "assistant", message="I found the issue"),
            event(
                3,
                "transition",
                seq=1,
                source="RESEARCHING",
                target="AWAITING_HUMAN",
                reason="needs detail",
            ),
            event(
                4,
                "transition",
                seq=2,
                source="AWAITING_HUMAN",
                target="ARCHITECTING",
                reason="HUMAN_RESUME",
            ),
            event(
                5,
                "transition",
                seq=3,
                source="ARCHITECTING",
                target="DONE",
                reason="ACCEPTED",
            ),
        ]
        run = {
            "id": "run-test",
            "session_id": "session-1",
            "title": "Task",
            "started": 1000,
            "state": "DONE",
            "version": 3,
            "reason": "ACCEPTED",
            "event_cursor": 5,
        }
        last_ids: list[int] = []
        attempts = 0
        submitted: list[dict[str, Any]] = []

        def handle(request: httpx.Request) -> httpx.Response:
            nonlocal attempts
            path = request.url.path
            assert request.headers["Authorization"] == "Bearer test-token"
            if path.endswith("/health"):
                return httpx.Response(200, json={"status": "ok"})
            if path.endswith("/sessions") and request.method == "POST":
                attempts += 1
                if attempts == 1:
                    return httpx.Response(503)
                data = json.loads(request.content)
                assert data["repo"] == "/mnt/d/work/project"
                assert (
                    data["role"] == "researcher"
                    and data["client_message_id"] == "initial"
                )
                return httpx.Response(200, json=run)
            if path.endswith("/sessions"):
                return httpx.Response(200, json={"items": [run], "next": None})
            if path.endswith("/missing"):
                return httpx.Response(404, json={"detail": "missing"})
            if path.endswith("/decision"):
                data = json.loads(request.content)
                submitted.append(data)
                if data["note"] == "conflict":
                    return httpx.Response(409, json={"detail": "Run has changed"})
                return httpx.Response(
                    200,
                    json={
                        **run,
                        "state": "ABORTED"
                        if data["action"] == "abort"
                        else "ARCHITECTING",
                    },
                )
            if path.endswith("/events"):
                after, limit = (int(request.url.params[k]) for k in ("after", "limit"))
                records = events[after : after + limit]
                return httpx.Response(
                    200,
                    json={
                        "items": records,
                        "next": records[-1]["id"]
                        if after + limit < len(events)
                        else None,
                    },
                )
            if path.endswith("/stream"):
                after = int(request.headers["Last-Event-ID"])
                last_ids.append(after)
                blocks = [
                    f"id: {item['id']}\ndata: {json.dumps(item)}\n\n"
                    for item in events[after:]
                ]
                return httpx.Response(
                    200,
                    headers={"content-type": "text/event-stream"},
                    text=": keepalive\n\n".join(blocks),
                )
            return httpx.Response(200, json=run)

        config = await AgentPlatformProvider("researcher").validate_config(
            {
                "api_key": "test-token",
                "profile": "fake",
                "wsl_paths": True,
            }
        )
        runtime = AgentPlatformRuntime(
            "researcher",
            config,
            host,
            "test-token",
            transport=httpx.MockTransport(handle),
        )
        try:
            assert runtime.sync_mode == "events"
            assert (await runtime.get_runtime_capabilities()).capabilities
            assert (
                await runtime.get_session_capabilities("session-1")
            ).session_id == "session-1"
            assert not (
                await runtime.create_and_start_session("session-1", "missing cwd")
            ).ok
            created = await runtime.create_and_start_session(
                "session-1",
                "Do it",
                cwd=r"D:\work\project",
                client_message_id="initial",
            )
            assert created.result["externalSessionId"] == "run-test" and attempts == 2
            await asyncio.wait_for(host.finished.wait(), 3)
            assert last_ids == [0, 1]
            assert host.receipt == {"cursor": 5, "finished": True}
            assert ("state", "DONE") in host.live and ("notice", "open") in host.live
            assert ("notice", "resolved") in host.live
            assert any(
                kind == "message" and item.role == "assistant"
                for kind, item in host.live
            )
            assert sum(n["method"] == "session.turnEnded" for n in host.durable) == 2
            await runtime.start()
            await runtime.resynchronize()
            assert (await runtime.list_sessions())[0].external_session_id == "run-test"
            assert await runtime.get_session_state("missing") is None
            assert (await runtime.get_session_state("session-1")).status == "idle"
            assert not (await runtime.start_turn("session-1", "wrong-id", "test")).ok
            assert not (
                await runtime.start_turn(
                    "session-1", "run-test", "", attachments=(RuntimeAttachment("a"),)
                )
            ).ok
            assert (
                await runtime.start_turn(
                    "session-1", "run-test", "reply", client_message_id="msg-1"
                )
            ).ok
            assert submitted[-1]["client_message_id"] == "msg-1"
            assert (await runtime.interrupt_session("session-1")).result[
                "apState"
            ] == "ABORTED"
            run.update(state="AWAITING_HUMAN", version=1, reason="needs detail")
            notice = (await runtime.get_session_notices("session-1"))[0]
            assert notice.actions[0]["actionId"] == "resume"
            assert not (
                await runtime.respond_interaction("session-1", "wrong", "resume")
            ).ok
            assert (
                await runtime.respond_interaction(
                    "session-1", notice.notice_id, "resume"
                )
            ).ok
            assert submitted[-1]["version"] == 1
            assert (
                await runtime.respond_interaction(
                    "session-1", notice.notice_id, "resume", {"note": "conflict"}
                )
            ).code == "run_conflict"
            part = await runtime.get_session_snapshot("session-1", limit=1)
            assert len(part.items) == 1 and not part.complete
            await runtime.resynchronize("session-1", "run-test")
            run["state"] = "DONE"
            assert (await runtime.get_session_snapshot("session-1")).complete
            assert not await runtime.get_session_notices("session-1")
        finally:
            await runtime.stop()

    asyncio.run(exercise())
