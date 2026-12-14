import asyncio
import json
from contextlib import asynccontextmanager

import pytest

from connector.runtimes.ap_agent import workflow_options
from connector.runtimes.codex.ipc import local_owner
from connector.server.snapshot_body import snapshot_body


def test_team_options_cannot_change_service_or_raise_budget():
    config = {"budget_per_request": 5}
    team = {"providers": {"architect": "codex"}, "instructions": {"architect": "Design first"}}
    options = workflow_options({"agentPlatform": {**team, "simulation": True}}, config)
    assert options == {**team, "budget_per_request": 5, "profile": "fake"}
    for invalid in (
        {"endpoint": "untrusted"}, {"providers": {"other": "codex"}},
        {"budget": True}, {"budget": 6}, {"instructions": {"architect": "a" * 3001}},
    ):
        with pytest.raises(ValueError):
            workflow_options({"agentPlatform": invalid}, config)


def test_snapshot_keeps_identity_of_oversized_local_item():
    item = {"id": "abc", "orderSeq": 42, "content": {"text": "x" * (16 * 1024 * 1024)}}
    with snapshot_body("codex", "instance", "session", {"externalSessionId": "local"}, iter([item])) as body:
        raw = body.read()
    assert len(raw) < 4096
    result = json.loads(raw)["notifications"][1]["params"]["items"][0]
    assert result["id"] == "abc" and result["orderSeq"] == 42
    assert result["source"]["runtime"] == "codex"
    assert result["content"]["truncated"] and len(result["contentHash"]) == 64
    assert len(item["content"]["text"]) == 16 * 1024 * 1024


def test_native_interrupt_requires_exact_active_turn_and_receipt(monkeypatch, tmp_path):
    secret = tmp_path / "token"
    secret.write_text("a" * 48)
    monkeypatch.setenv("RUNWEFT_CODEX_OWNER_TOKEN_FILE", str(secret))
    calls = []
    turn = {"id": "current", "status": "inProgress"}

    @asynccontextmanager
    async def connect(*args, **kwargs):
        yield None

    async def rpc(ws, method, params):
        calls.append(method)
        if method == "thread/loaded/list":
            return {"data": ["local"]}
        if method == "thread/turns/list":
            return {"data": [turn]}
        if method == "turn/interrupt":
            assert params == {"threadId": "local", "turnId": "current"}
            turn["status"] = "interrupted"
        if method == "turn/start":
            raise TimeoutError
        return {}

    monkeypatch.setattr(local_owner, "connect", connect)
    monkeypatch.setattr(local_owner, "_rpc", rpc)

    async def check():
        assert await local_owner.control("other", turn_id="current") is None
        assert (await local_owner.control("local", turn_id="old")).code == "turn_changed"
        assert (await local_owner.control("local", turn_id="current", probe=True)).ok
        assert (await local_owner.control("local", text="busy")).code == "session_busy"
        assert "turn/interrupt" not in calls and "turn/start" not in calls
        assert (await local_owner.control("local", turn_id="current")).result["interrupted"]
        assert calls[-1] == "thread/turns/list"
        assert (await local_owner.control("local", text="next")).code == "outcome_unknown"
        assert calls.count("turn/start") == 1

    asyncio.run(check())
