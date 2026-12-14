"""Run selection and at-least-once delivery properties, without live models."""

import asyncio
from unittest.mock import AsyncMock

import httpx
import pytest
from hypothesis import given, settings
from hypothesis import strategies as st
from test_ap_agent import RecordingHost, event

from connector.runtimes.ap_agent import (
    AgentPlatformProvider,
    AgentPlatformRuntime,
    workflow_options,
)

choices = {
    "researcher": ["codex", "claude", "antigravity"],
    "architect": ["codex", "claude"],
    "developer": ["codex"],
    "reviewer": ["codex"],
    "acceptor": ["antigravity"],
}


@given(
    st.fixed_dictionaries(
        {role: st.sampled_from(names) for role, names in choices.items()}
    ),
    st.dictionaries(st.sampled_from(list(choices)), st.text(max_size=80)),
    st.integers(1, 10000),
    st.booleans(),
)
def test_team_round_trip_is_per_run_and_never_raises_server_limit(
    providers, notes, cents, simulation
):
    limit = cents / 100
    config = {"profile": "real", "budget_per_request": limit}
    plan = {
        "providers": providers,
        "instructions": notes,
        "simulation": simulation,
        "budget": limit,
    }
    result = workflow_options({"agentPlatform": plan}, config)
    assert result["providers"] == providers and result["instructions"] == notes
    assert result["budget_per_request"] == limit
    assert result.get("profile", "real") == ("fake" if simulation else "real")
    assert workflow_options({}, config) == {}
    assert config == {"profile": "real", "budget_per_request": limit}
    for invalid in (limit + 0.01, -limit, 0, True, float("nan"), float("inf")):
        with pytest.raises(ValueError):
            workflow_options({"agentPlatform": {**plan, "budget": invalid}}, config)


@given(
    st.sampled_from(list(choices)),
    st.sampled_from(["codex", "claude", "antigravity", "other"]),
)
def test_only_supported_role_assignments_reach_engine(role, name):
    payload = {"agentPlatform": {"providers": {role: name}}}
    if name in choices[role]:
        assert workflow_options(payload, {})["providers"][role] == name
    else:
        with pytest.raises(ValueError):
            workflow_options(payload, {})


@settings(max_examples=20, deadline=None)
@given(
    st.lists(st.integers(1, 5000), unique=True, min_size=4, max_size=9).map(sorted),
    st.integers(0, 99),
    st.sampled_from(["DONE", "ABORTED"]),
)
def test_cursor_and_human_notices_follow_acknowledged_events_only(ids, fault, end):
    async def check():
        host = RecordingHost()
        host.fail_once = False
        config = await AgentPlatformProvider("researcher").validate_config(
            {
                "endpoint": "http://localhost:8000",
                "profile": "fake",
                "api_key": "test-key",
            }
        )
        runtime = AgentPlatformRuntime(
            "researcher",
            config,
            host,
            "test",
            transport=httpx.MockTransport(lambda _: httpx.Response(503)),
        )
        stages = (
            ["RESEARCHING"]
            + ["DEVELOPING"] * (len(ids) - 4)
            + ["AWAITING_HUMAN", "REVIEWING", end]
        )
        cursor = 0
        try:
            for n, (idx, stage) in enumerate(zip(ids, stages, strict=True)):
                data = event(
                    idx,
                    "transition",
                    seq=n + 1,
                    source=stages[n - 1] if n else "INIT",
                    target=stage,
                )
                args = ("session", "run-test", "key", [data])
                if n == fault % len(ids):
                    publish = host.publish_runtime_notifications
                    host.publish_runtime_notifications = AsyncMock(
                        side_effect=ConnectionError
                    )
                    with pytest.raises(ConnectionError):
                        await runtime._flush_events(*args)
                    assert host.receipt.get("cursor", 0) == cursor
                    host.publish_runtime_notifications = publish
                cursor = await runtime._flush_events(*args)
                assert cursor == host.receipt["cursor"] == idx
                assert host.live[-1] == ("state", stage)
            notices = [value for topic, value in host.live if topic == "notice"]
            assert notices == ["open", "resolved"]
            endings = [
                n["params"]["outcome"]
                for n in host.durable
                if n["method"] == "session.turnEnded"
            ]
            assert endings == [
                "completed",
                "interrupted" if end == "ABORTED" else "completed",
            ]
        finally:
            await runtime.stop()

    asyncio.run(check())
