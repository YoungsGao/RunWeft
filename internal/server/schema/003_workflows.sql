CREATE TABLE IF NOT EXISTS queue_states (
    session_id VARCHAR(190) PRIMARY KEY,
    revision BIGINT NOT NULL DEFAULT 0,
    paused BOOLEAN NOT NULL DEFAULT FALSE,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS queued_messages (
    id VARCHAR(48) PRIMARY KEY,
    session_id VARCHAR(190) NOT NULL,
    client_id VARCHAR(160) NOT NULL,
    position INT NOT NULL,
    status VARCHAR(16) NOT NULL,
    content MEDIUMTEXT NOT NULL,
    attachments JSON NOT NULL,
    interrupt_requested BOOLEAN NOT NULL,
    error_code VARCHAR(64) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE (session_id, client_id),
    INDEX (session_id, position),
    INDEX (status, updated_at),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS operation_receipts (
    scope_key CHAR(64) NOT NULL,
    operation_id VARCHAR(160) NOT NULL,
    fingerprint CHAR(64) NOT NULL,
    status VARCHAR(16) NOT NULL,
    reply MEDIUMBLOB NULL,
    created_at DATETIME(6) NOT NULL,
    PRIMARY KEY (scope_key, operation_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS run_claims (
    session_id VARCHAR(190) PRIMARY KEY,
    client_id VARCHAR(160) NOT NULL,
    status VARCHAR(16) NOT NULL,
    turn_id VARCHAR(190) NULL,
    started_at DATETIME(6) NOT NULL,
    start_seq BIGINT NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS workflow_records (
    id VARCHAR(160) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    connector_id VARCHAR(48) NOT NULL,
    project_id VARCHAR(48) NOT NULL,
    runtime_id VARCHAR(128) NOT NULL,
    runtime_type VARCHAR(64) NOT NULL,
    session_id VARCHAR(190) NULL,
    parent_id VARCHAR(160) NULL,
    consumed_by VARCHAR(160) NULL,
    kind VARCHAR(16) NOT NULL,
    client_id VARCHAR(160) NOT NULL,
    fingerprint CHAR(64) NOT NULL,
    revision BIGINT NOT NULL DEFAULT 0,
    phase VARCHAR(32) NOT NULL,
    state JSON NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (user_id, kind, id),
    UNIQUE (user_id, kind, client_id),
    INDEX (connector_id, runtime_id, kind),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS session_projections (
    session_id VARCHAR(190) NOT NULL,
    kind VARCHAR(16) NOT NULL,
    revision BIGINT NOT NULL,
    body JSON NOT NULL,
    PRIMARY KEY (session_id, kind),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS plan_revisions (
    session_id VARCHAR(190) NOT NULL,
    plan_id VARCHAR(160) NOT NULL,
    revision BIGINT NOT NULL,
    body JSON NOT NULL,
    PRIMARY KEY (session_id, plan_id, revision),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS attachments (
    id VARCHAR(64) PRIMARY KEY,
    session_id VARCHAR(190) NOT NULL,
    name VARCHAR(255) NOT NULL,
    media_type VARCHAR(180) NOT NULL,
    size BIGINT NOT NULL,
    sha256 CHAR(64) NOT NULL,
    created_at DATETIME(6) NOT NULL,
    INDEX (session_id),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS session_shares (
    id VARCHAR(64) PRIMARY KEY,
    session_id VARCHAR(190) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    body JSON NOT NULL,
    created_at DATETIME(6) NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS file_grants (
    token_hash CHAR(64) PRIMARY KEY,
    purpose VARCHAR(16) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    connector_id VARCHAR(48) NOT NULL,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    consumed_at DATETIME(6) NULL,
    INDEX (expires_at),
    FOREIGN KEY (connector_id) REFERENCES devices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS file_transfers (
    id VARCHAR(64) PRIMARY KEY,
    token_hash CHAR(64) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    connector_id VARCHAR(48) NOT NULL,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    connector_path TEXT NOT NULL,
    name VARCHAR(255) NOT NULL,
    media_type VARCHAR(180) NOT NULL,
    size BIGINT NOT NULL,
    sha256 CHAR(64) NOT NULL,
    status VARCHAR(16) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at),
    FOREIGN KEY (connector_id) REFERENCES devices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS instance_values (
    name VARCHAR(80) PRIMARY KEY,
    body JSON NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS model_profiles (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    name VARCHAR(128) NOT NULL,
    source VARCHAR(16) NOT NULL DEFAULT 'manual',
    preferences JSON NULL,
    revision BIGINT NOT NULL,
    offers JSON NOT NULL,
    sealed_key BLOB NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    INDEX (user_id, created_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS tokens_links (
    user_id VARCHAR(48) PRIMARY KEY,
    issuer VARCHAR(255) NOT NULL,
    account JSON NOT NULL,
    key_id VARCHAR(160) NOT NULL DEFAULT '',
    status VARCHAR(24) NOT NULL,
    sealed_tokens MEDIUMBLOB NOT NULL,
    access_expiry DATETIME(6) NOT NULL,
    linked_at DATETIME(6) NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS tokens_challenges (
    ticket_hash CHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    issuer VARCHAR(255) NOT NULL,
    redirect_uri VARCHAR(512) NOT NULL,
    state_hash CHAR(64) NULL UNIQUE,
    browser_hash CHAR(64) NULL,
    verifier MEDIUMBLOB NULL,
    previous_link DATETIME(6) NULL,
    consumed_at DATETIME(6) NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS model_channels (
    user_id VARCHAR(48) PRIMARY KEY,
    channel VARCHAR(48) NOT NULL,
    revision BIGINT NOT NULL,
    started_at DATETIME(6) NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS model_assignments (
    connector_id VARCHAR(48) NOT NULL,
    runtime_id VARCHAR(128) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    channel_override VARCHAR(48) NULL,
    desired VARCHAR(48) NOT NULL,
    actual VARCHAR(48) NOT NULL,
    revision BIGINT NOT NULL,
    state VARCHAR(24) NOT NULL,
    confirmed_global BOOLEAN NOT NULL DEFAULT FALSE,
    reason VARCHAR(64) NULL,
    target_runtime_id VARCHAR(128) NOT NULL DEFAULT '',
    offer_format VARCHAR(32) NOT NULL DEFAULT '',
    saved_native MEDIUMBLOB NULL,
    rollback_config MEDIUMBLOB NULL,
    plan_config MEDIUMBLOB NULL,
    before_revision BIGINT NOT NULL DEFAULT 0,
    before_active BOOLEAN NOT NULL DEFAULT FALSE,
    target_active BOOLEAN NOT NULL DEFAULT FALSE,
    operation_id VARCHAR(160) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (connector_id, runtime_id),
    INDEX (user_id, state),
    FOREIGN KEY (connector_id, runtime_id) REFERENCES runtime_instances(connector_id, runtime_id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS usage_entries (
    id VARCHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    connector_id VARCHAR(48) NOT NULL,
    session_id VARCHAR(190) NOT NULL,
    runtime_type VARCHAR(64) NOT NULL,
    kind VARCHAR(32) NOT NULL,
    outcome VARCHAR(32) NULL,
    duration_ms BIGINT NULL,
    created_at DATETIME(6) NOT NULL,
    INDEX (created_at, kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS shell_tasks (
    id VARCHAR(64) PRIMARY KEY,
    connector_id VARCHAR(48) NOT NULL,
    session_id VARCHAR(190) NOT NULL,
    status VARCHAR(16) NOT NULL,
    body JSON NOT NULL,
    created_at DATETIME(6) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at),
    FOREIGN KEY (connector_id) REFERENCES devices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS terminal_bindings (
    id VARCHAR(64) PRIMARY KEY,
    connector_id VARCHAR(48) NOT NULL,
    session_id VARCHAR(190) NOT NULL,
    root TEXT NOT NULL,
    cwd TEXT NOT NULL,
    INDEX (connector_id, session_id),
    FOREIGN KEY (connector_id) REFERENCES devices(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
