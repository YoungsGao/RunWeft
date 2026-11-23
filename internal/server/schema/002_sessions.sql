CREATE TABLE IF NOT EXISTS runtime_types (
    connector_id VARCHAR(48) NOT NULL,
    runtime_type VARCHAR(64) NOT NULL,
    descriptor JSON NOT NULL,
    present BOOLEAN NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (connector_id, runtime_type),
    FOREIGN KEY (connector_id) REFERENCES devices(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS runtime_instances (
    connector_id VARCHAR(48) NOT NULL,
    runtime_id VARCHAR(128) NOT NULL,
    runtime_type VARCHAR(64) NOT NULL,
    name VARCHAR(128) NOT NULL,
    sealed_config MEDIUMBLOB NULL,
    config_revision BIGINT NOT NULL DEFAULT 0,
    active BOOLEAN NOT NULL DEFAULT FALSE,
    status VARCHAR(24) NOT NULL,
    status_error JSON NULL,
    phase JSON NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (connector_id, runtime_id),
    INDEX (connector_id, runtime_type),
    FOREIGN KEY (connector_id) REFERENCES devices(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS projects (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    connector_id VARCHAR(48) NOT NULL,
    name VARCHAR(255) NOT NULL,
    workspace_path VARCHAR(4096) NOT NULL,
    path_hash CHAR(64) NOT NULL,
    manually_created BOOLEAN NOT NULL,
    pinned_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE (user_id, connector_id, path_hash),
    INDEX (user_id, connector_id, name),
    FOREIGN KEY (connector_id) REFERENCES devices(id),
    FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS sessions (
    id VARCHAR(190) PRIMARY KEY,
    connector_id VARCHAR(48) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    project_id VARCHAR(48) NULL,
    runtime_type VARCHAR(64) NOT NULL,
    runtime_id VARCHAR(128) NOT NULL,
    external_session_id VARCHAR(384) NULL,
    external_key CHAR(64) NULL,
    title VARCHAR(255) NULL,
    title_locked BOOLEAN NOT NULL DEFAULT FALSE,
    cwd VARCHAR(4096) NULL,
    takeover BOOLEAN NOT NULL DEFAULT FALSE,
    pinned_at DATETIME(6) NULL,
    archived_at DATETIME(6) NULL,
    user_archived BOOLEAN NOT NULL DEFAULT FALSE,
    source_availability VARCHAR(24) NOT NULL DEFAULT 'available',
    source_availability_reason VARCHAR(255) NULL,
    source_availability_updated_at DATETIME(6) NULL,
    source_observation_origin VARCHAR(24) NULL,
    source_observed_at DATETIME(6) NULL,
    source_changed_at DATETIME(6) NULL,
    last_activity_at DATETIME(6) NULL,
    last_synced_at DATETIME(6) NULL,
    last_item_at DATETIME(6) NULL,
    last_item_order_seq INT NULL,
    last_read_seq BIGINT NOT NULL DEFAULT 0,
    latest_turn_end_seq BIGINT NOT NULL DEFAULT 0,
    sequence BIGINT NOT NULL DEFAULT 0,
    meta_seq BIGINT NOT NULL DEFAULT 0,
    reset_seq BIGINT NOT NULL DEFAULT 0,
    timeline_observed_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE (connector_id, runtime_id, external_key),
    INDEX (user_id, archived_at, last_activity_at, id),
    INDEX (project_id, archived_at, id),
    FOREIGN KEY (connector_id) REFERENCES devices(id),
    FOREIGN KEY (user_id) REFERENCES users(id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS session_inventory_scans (
    connector_id VARCHAR(48) NOT NULL,
    runtime_id VARCHAR(128) NOT NULL,
    scan_token VARCHAR(128) NOT NULL,
    started_at DATETIME(6) NOT NULL,
    finished BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (connector_id, runtime_id),
    FOREIGN KEY (connector_id) REFERENCES devices(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS timeline_items (
    session_id VARCHAR(190) NOT NULL,
    id VARCHAR(190) NOT NULL,
    order_seq INT NOT NULL,
    source_order_seq INT NOT NULL,
    source_revision BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    updated_seq BIGINT NOT NULL,
    fingerprint CHAR(64) NOT NULL,
    observed_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    body JSON NOT NULL,
    PRIMARY KEY (session_id, id),
    INDEX (session_id, deleted, order_seq, id),
    INDEX (session_id, deleted, updated_seq),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS timeline_receipts (
    session_id VARCHAR(190) NOT NULL,
    fingerprint CHAR(64) NOT NULL,
    PRIMARY KEY (session_id, fingerprint),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS ws_tickets (
    token_hash CHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    client_id VARCHAR(190) NOT NULL,
    scope VARCHAR(200) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS interaction_receipts (
    session_id VARCHAR(190) NOT NULL,
    notice_id VARCHAR(190) NOT NULL,
    revision BIGINT NOT NULL,
    status VARCHAR(24) NOT NULL,
    created_at DATETIME(6) NOT NULL,
    PRIMARY KEY (session_id, notice_id, revision),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
