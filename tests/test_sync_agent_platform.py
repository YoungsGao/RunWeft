"""Unit tests for the SQLite archive reader and retryable MySQL writer."""

import importlib.util
import json
import sqlite3
import subprocess
import tempfile
import unittest
from contextlib import closing
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "sync_agent_platform", Path(__file__).resolve().parents[1] / "scripts" / "sync_agent_platform.py",
)
archive = importlib.util.module_from_spec(spec)
spec.loader.exec_module(archive)


class AgentPlatformArchiveTests(unittest.TestCase):
    def test_snapshot_includes_related_rows_and_encodes_sql_data(self) -> None:
        with closing(sqlite3.connect(":memory:")) as db:
            db.row_factory = sqlite3.Row
            db.execute("CREATE TABLE runs (id TEXT, state TEXT, version INTEGER, data TEXT)")
            db.execute("INSERT INTO runs VALUES (?,?,?,?)", ("run", "DONE", 6, json.dumps({"note": "用户's input"})))
            for table, (_, order) in archive.TABLES.items():
                db.execute(f"CREATE TABLE {table} (run_id TEXT, {order} INTEGER)")
                db.execute(f"INSERT INTO {table} VALUES ('run', 2), ('run', 1), ('another', 5)")
            run, = archive.snapshots(db)
            self.assertEqual(run["event_cursor"], 2)
            for table, (_, order) in archive.TABLES.items():
                self.assertEqual([row[order] for row in run[table]], [1, 2])
            sql = archive.archive_sql("owner's database", run)
            self.assertIn("ON DUPLICATE KEY UPDATE", sql)
            self.assertIn("incoming.event_cursor >= agent_platform_archive.event_cursor", sql)
            self.assertNotIn("用户", sql)
            self.assertNotIn("owner's database", sql)
            self.assertIn("owner's database".encode().hex(), sql)

    def test_command_uses_readonly_source_and_retries_transaction(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "ap.db"
            with closing(sqlite3.connect(path)) as db:
                db.execute("CREATE TABLE runs (id TEXT, state TEXT, version INTEGER, data TEXT)")
                db.execute("INSERT INTO runs VALUES ('r','DONE',6,'{}')")
                for table, (_, order) in archive.TABLES.items():
                    db.execute(f"CREATE TABLE {table} (run_id TEXT, {order} INTEGER)")
                db.commit()
            args = ["sync", "--sqlite", str(path), "--source", "local", "--database", "target"]
            with (
                patch.object(archive.subprocess, "run", side_effect=[
                    subprocess.TimeoutExpired("mysql", 60), subprocess.CompletedProcess("mysql", 0),
                ]) as run,
                patch.object(archive.time, "sleep"),
                patch("sys.argv", args),
                patch("builtins.print"),
            ):
                archive.main()
            self.assertEqual(run.call_count, 2)
            self.assertEqual(run.call_args_list[0], run.call_args_list[1])
            request = run.call_args.kwargs["input"]
            self.assertTrue(request.startswith(b"START TRANSACTION;\n") and request.endswith(b"COMMIT;\n"))
            with (
                patch.object(archive.subprocess, "run", return_value=subprocess.CompletedProcess("mysql", 1)),
                patch.object(archive.time, "sleep"),
                self.assertRaisesRegex(RuntimeError, "archive write failed"),
            ):
                archive.send_batch(["mysql"], ["UPDATE example;\n"])


if __name__ == "__main__":
    unittest.main()
