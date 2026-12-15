-- Offline only. Restore the pre-upgrade backup for exact runtime settings and in-flight work.
-- A fresh 008 install has no legacy tables. The 007 binary expects these to exist.
CREATE TABLE IF NOT EXISTS agent_platform_runtimes (
    connector_id VARCHAR(48) PRIMARY KEY,
    config_yaml TEXT NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    FOREIGN KEY (connector_id) REFERENCES devices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS agent_platform_session_states (
    session_id VARCHAR(190) PRIMARY KEY,
    run_id VARCHAR(128) NOT NULL,
    source_version BIGINT NOT NULL,
    stage VARCHAR(32) NOT NULL,
    reason VARCHAR(255) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS agent_platform_archive (
    source VARCHAR(128) NOT NULL,
    run_id VARCHAR(128) NOT NULL,
    state VARCHAR(32) NOT NULL,
    version BIGINT NOT NULL,
    event_cursor BIGINT NOT NULL,
    snapshot JSON NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (source, run_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

UPDATE sessions
SET source_availability='available', source_availability_reason=NULL, source_availability_updated_at=UTC_TIMESTAMP(6)
WHERE source_availability_reason='runtime_retired'
  AND runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor');

DELETE FROM schema_migrations WHERE version = '008_retire_workflows.sql';
