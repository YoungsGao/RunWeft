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
