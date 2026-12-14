import asyncio
import json
import sys

import pytest
from connector.runtime_protocol.errors import RuntimeInvalidRequestError
from connector.runtimes.custom_agents import custom_agent, local_agents
from hypothesis import given
from hypothesis import strategies as st


@given(
    st.sampled_from(["args", "env", "command", "shell", "cliPath"]),
    st.text(max_size=32),
)
def test_remote_config_cannot_override_installed_command(field, value):
    provider = custom_agent(
        {"agent_id": "fixture", "name": "Fixture", "command": sys.executable}
    )
    with pytest.raises(RuntimeInvalidRequestError):
        asyncio.run(provider.validate_config({field: value}))


def test_only_explicit_local_entries_are_discovered(tmp_path, monkeypatch):
    path = tmp_path / "agents.json"
    monkeypatch.setenv("RUNWEFT_AGENTS_FILE", str(path))
    base = {
        "agent_id": "fixture",
        "name": "Fixture",
        "command": sys.executable,
        "enabled": True,
    }
    path.write_text(
        json.dumps(
            [
                dict(base, enabled=False, agent_id="off"),
                dict(base, command="relative", agent_id="relative"),
                dict(base, agent_id="reserved", env={"AA_SECRET": "secret"}),
                base,
                base,
            ]
        ),
        encoding="utf8",
    )
    assert [a.runtime_type for a in local_agents()] == ["custom-fixture"]
