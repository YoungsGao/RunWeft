from unittest.mock import patch

import pytest
from connector.runtime_protocol import RuntimeInvalidRequestError, SessionState
from connector.runtimes.claude import provider_config as claude
from connector.runtimes.codex import provider_config as codex
from connector.server.runtime_rpc_payloads import session_state_payload
from connector.server.sync_state import JsonSyncStateStore


def test_environment_keeps_provider_specific_restrictions(monkeypatch):
    monkeypatch.setenv("CODEX_HOME", "inherited")
    for provider in (claude, codex):
        for name in ("AGENT_SERVER_URL", "AGENT_CONNECTOR_EXTRA"):
            with pytest.raises(RuntimeInvalidRequestError):
                provider.merge_environment({name: None})
    with pytest.raises(RuntimeInvalidRequestError):
        codex.merge_environment({"CODEX_HOME": "other"})
    assert "CODEX_HOME" not in claude.merge_environment({"CODEX_HOME": None})
    assert codex.merge_environment(None)["CODEX_HOME"] == "inherited"


@pytest.mark.parametrize("runtime_id", [None, "rti_1"])
def test_session_payload_preserves_optional_id_and_copies_fields(runtime_id):
    state = SessionState("s", "ext", "codex", "idle", runtime_id=runtime_id)
    data = session_state_payload(state)
    assert ("runtimeId" in data) == (runtime_id is not None)
    assert data.get("runtimeId") == runtime_id
    assert data["error"] is None
    data["metadata"]["changed"] = True
    assert not state.metadata


def test_failed_sync_state_replace_keeps_previous_file_and_allows_retry(tmp_path):
    path = tmp_path / "state.json"
    store = JsonSyncStateStore(path)
    key = ("codex", "device", "thread")
    store.set(*key, cursor={"position": 1})
    store.flush()
    store.set(*key, cursor={"position": 2})
    with patch("os.replace", side_effect=OSError), pytest.raises(OSError):
        store.flush()
    assert list(tmp_path.iterdir()) == [path]
    assert JsonSyncStateStore(path).get(*key).cursor == {"position": 1}
    assert store.flush()
    assert JsonSyncStateStore(path).get(*key).cursor == {"position": 2}
