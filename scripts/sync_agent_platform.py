"""Copy historical Agent Platform runs from SQLite to the MySQL archive."""

from __future__ import annotations

import argparse
import json
import sqlite3
import subprocess
import time
from collections.abc import Iterator
from contextlib import closing
from pathlib import Path
from typing import Any

TABLES = {
    "events": ("run_id", "id"),
    "transitions": ("run_id", "seq"),
    "stage_attempts": ("run_id", "seq"),
    "sessions": ("run_id", "id"),
    "invocations": ("run_id", "seq"),
    "hitl_requests": ("run_id", "seq"),
}


def snapshots(db: sqlite3.Connection) -> Iterator[dict[str, Any]]:
    """Yield one complete snapshot per run from a stable SQLite read transaction."""
    for item in db.execute("SELECT id,state,version,data FROM runs ORDER BY id"):
        run = dict(item)
        run["data"] = json.loads(run["data"])
        for table, (key, order) in TABLES.items():
            rows = db.execute(
                f"SELECT * FROM {table} WHERE {key}=? ORDER BY {order}", (run["id"],),
            )
            run[table] = [dict(row) for row in rows]
        run["event_cursor"] = run["events"][-1]["id"] if run["events"] else 0
        yield run


def archive_sql(source: str, run: dict[str, Any]) -> str:
    """Encode all SQLite text as hex literals and fence older snapshots in MySQL."""
    encoded = [
        "CONVERT(X'" + value.encode().hex() + "' USING utf8mb4)"
        for value in (source, run["id"], run["state"], json.dumps(run, ensure_ascii=False))
    ]
    scope, rid, state, snapshot = encoded
    version, cursor = int(run["version"]), int(run["event_cursor"])
    newer = (
        "(incoming.version > agent_platform_archive.version OR "
        "(incoming.version = agent_platform_archive.version AND "
        "incoming.event_cursor >= agent_platform_archive.event_cursor))"
    )
    return (
        "INSERT INTO agent_platform_archive (source,run_id,state,version,event_cursor,snapshot,updated_at) "
        f"VALUES ({scope},{rid},{state},{version},{cursor},{snapshot},UTC_TIMESTAMP(6)) AS incoming "
        "ON DUPLICATE KEY UPDATE "
        f"state=IF({newer},incoming.state,agent_platform_archive.state),"
        f"snapshot=IF({newer},incoming.snapshot,agent_platform_archive.snapshot),"
        f"updated_at=IF({newer},incoming.updated_at,agent_platform_archive.updated_at),"
        f"event_cursor=IF({newer},incoming.event_cursor,agent_platform_archive.event_cursor),"
        "version=GREATEST(incoming.version,agent_platform_archive.version);\n"
    )


def send_batch(command: list[str], batch: list[str]) -> None:
    """Commit an idempotent batch with bounded retries on a failed connection."""
    sql = ("START TRANSACTION;\n" + "".join(batch) + "COMMIT;\n").encode()
    for attempt in range(3):
        try:
            result = subprocess.run(command, input=sql, capture_output=True, timeout=60, check=False)
        except subprocess.TimeoutExpired:
            if attempt == 2:
                raise RuntimeError("MySQL archive write timed out") from None
        else:
            if result.returncode == 0:
                return
            if attempt == 2:
                raise RuntimeError("MySQL archive write failed; verify credentials and migration 005")
        time.sleep(0.25 * 2**attempt)


def main() -> None:
    """Read the source in place and update the migrated control-plane database."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sqlite", type=Path, required=True)
    parser.add_argument("--source", required=True, help="Stable identifier for this SQLite database")
    parser.add_argument("--database", required=True, help="MySQL database with schema 005")
    parser.add_argument("--mysql", default="mysql", help="MySQL 8 client executable")
    parser.add_argument("--mysql-defaults", type=Path, help="Optional MySQL client option file")
    args = parser.parse_args()
    if not 0 < len(args.source) <= 128 or "\x00" in args.source:
        parser.error("--source must contain 1 to 128 characters")
    command = [args.mysql]
    if args.mysql_defaults is not None:
        command.append(f"--defaults-extra-file={args.mysql_defaults.resolve()}")
    command.extend(["--batch", "--binary-mode", f"--database={args.database}"])
    count, batch, batch_bytes = 0, [], 0
    with closing(sqlite3.connect(args.sqlite.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        db.row_factory = sqlite3.Row
        db.execute("BEGIN")
        for run in snapshots(db):
            statement = archive_sql(args.source, run)
            if batch and (len(batch) == 25 or batch_bytes + len(statement) > 4 << 20):
                send_batch(command, batch)
                batch, batch_bytes = [], 0
            batch.append(statement)
            batch_bytes += len(statement)
            count += 1
        if batch:
            send_batch(command, batch)
    print(f"Archived {count} Agent Platform runs")


if __name__ == "__main__":
    main()
