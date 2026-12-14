"""Cross-platform durability properties. Use only disposable stores."""

import asyncio
import hashlib
import json
import os
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import pytest
from hypothesis import given, settings
from hypothesis import strategies as st
from test_codex_incremental_reads import NativeHistory, boot, prepare

from connector.core.runtime_logs import RuntimeLogStore
from connector.server import snapshot_body
from connector.server.runtime_storage import RuntimeStorageManager
from connector.server.sync_state import JsonSyncStateStore


@settings(max_examples=14, deadline=None)
@given(st.lists(st.booleans(), min_size=1, max_size=5))
def test_rollout_growth_survives_coarse_windows_timestamps(writes):
    async def run(root):
        client = NativeHistory(root / "native", count=1)
        runtime, _, _ = boot(root / "sync.json", client)
        await (await prepare(runtime)).commit()
        client.requests.clear()
        for write in writes:
            if write:
                stat = client.path.stat()
                client.turns.append(client.turn(len(client.turns)))
                client.persist()
                os.utime(client.path, ns=(stat.st_atime_ns, stat.st_mtime_ns))
            changed = await runtime.list_changed_session_history()
            assert len(changed) == int(write)
            if write:
                (session,) = changed
                delta = await runtime.prepare_session_timeline_sync(
                    session.session_id, "thread_1"
                )
                assert len(delta.snapshot.items) == 1
                await delta.commit()
            assert not await runtime.list_changed_session_history()
        assert all(method != "thread/list" for method, _ in client.requests)

    with TemporaryDirectory() as tmp:
        asyncio.run(run(Path(tmp)))


@settings(max_examples=24, deadline=None)
@given(st.lists(st.sampled_from([5, 32, 33, 87]), max_size=7))
def test_storage_migration_never_publishes_half_a_directory(errors):
    with TemporaryDirectory() as tmp:
        root = Path(tmp)
        manager = RuntimeStorageManager(
            JsonSyncStateStore(root / "state"), root / "legacy"
        )
        target = root / "conn" / "instance"
        rename = Path.rename
        attempts = []

        def publish(folder, dest):
            if dest == target:
                assert not dest.exists()
                for file in ["sync-state.json", "kv.json"]:
                    assert json.loads((folder / file).read_text())["version"] == 1
                attempts.append(folder)
                if len(attempts) <= len(errors):
                    error = PermissionError("simulated lock")
                    error.winerror = errors[len(attempts) - 1]
                    raise error
            return rename(folder, dest)

        permanent = errors.index(87) if 87 in errors else len(errors)
        with patch.object(Path, "rename", publish), patch("time.sleep"):
            if permanent < len(errors) or len(errors) >= 5:
                with pytest.raises(PermissionError):
                    manager.prepare("conn", "instance")
                assert not target.exists()
            else:
                manager.prepare("conn", "instance")
            assert len(attempts) == min(5, permanent + 1)
            assert not any(path.exists() for path in attempts)
        state, kv = manager.prepare("conn", "instance")
        assert state.path.is_file() and kv.path.is_file()


@settings(max_examples=10, deadline=None)
@given(st.lists(st.integers(0, 8), min_size=2, max_size=18))
def test_journal_writers_share_one_monotonic_sequence(events):
    with TemporaryDirectory() as tmp:
        writers = [RuntimeLogStore(Path(tmp)) for _ in range(2)]

        def write(index):
            writers[index].append(
                [
                    {"producer": "test", "eventId": str(event)}
                    for event in events[index::2]
                ]
            )

        with ThreadPoolExecutor(max_workers=2) as pool:
            list(pool.map(write, range(2)))
        rows = RuntimeLogStore(Path(tmp)).rows()
        assert {row["eventId"] for row in rows} == set(map(str, events))
        assert [row["seq"] for row in rows] == list(range(1, len(set(events)) + 1))


@given(st.text(min_size=1, max_size=128), st.sampled_from([-1, 0, 1]))
def test_snapshot_limit_uses_encoded_bytes_and_preserves_identity(text, offset):
    item = {"id": "large", "orderSeq": 5, "content": {"text": text * 20}}
    raw = json.dumps(
        item, sort_keys=True, ensure_ascii=False, separators=(",", ":")
    ).encode()
    items = [{"id": "before"}, item, {"id": "after"}]
    with (
        patch.object(snapshot_body, "SNAPSHOT_ITEM_BYTES", len(raw) + offset),
        snapshot_body.snapshot_body(
            "codex", "instance", "sid", {"externalSessionId": "tid"}, iter(items)
        ) as stream,
    ):
        result = json.loads(stream.read())["notifications"][1]["params"]["items"]
    assert [i["id"] for i in result] == ["before", "large", "after"]
    assert item["content"]["text"] == text * 20
    if offset >= 0:
        assert result == items
    else:
        assert result[1]["content"]["truncated"]
        assert result[1]["contentHash"] == hashlib.sha256(raw).hexdigest()
        assert result[1]["orderSeq"] == 5 and result[1]["source"]["runtime"] == "codex"


@given(
    st.sampled_from(["exe", "bat", "cmd", "ps1", "com", "txt", "json", "log", "gif"]),
    st.booleans(),
)
def test_windows_codex_paths_require_an_executable_suffix(suffix, upper):
    from connector.runtime_protocol import RuntimeInvalidRequestError
    from connector.runtimes.codex import provider_config

    path = "codex." + (suffix.upper() if upper else suffix)
    with (
        patch.object(provider_config, "os", name="windows") as system,
        patch.object(Path, "is_file", return_value=True),
    ):
        system.name = "nt"
        system.access.return_value = True
        if suffix in {"txt", "json", "log", "gif"}:
            with pytest.raises(RuntimeInvalidRequestError):
                provider_config.validate_codex_executable_path(path)
        else:
            provider_config.validate_codex_executable_path(path)
