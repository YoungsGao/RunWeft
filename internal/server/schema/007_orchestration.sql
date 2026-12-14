CREATE TABLE IF NOT EXISTS team_templates (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    name VARCHAR(128) NOT NULL,
    plan JSON NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE (user_id, name),
    FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS team_runs (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    request_id VARCHAR(160) NOT NULL,
    fingerprint CHAR(64) NOT NULL,
    goal TEXT NOT NULL,
    plan JSON NOT NULL,
    status VARCHAR(24) NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE (user_id, request_id),
    INDEX (status, updated_at),
    INDEX (user_id, created_at),
    FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS team_steps (
    run_id VARCHAR(48) NOT NULL,
    node_id VARCHAR(48) NOT NULL,
    session_id VARCHAR(48) NULL UNIQUE,
    status VARCHAR(24) NOT NULL,
    detail VARCHAR(512) NOT NULL DEFAULT '',
    output TEXT NOT NULL,
    outcome VARCHAR(24) NOT NULL DEFAULT '',
    end_seq BIGINT NOT NULL DEFAULT 0,
    turn_id VARCHAR(190) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (run_id, node_id),
    FOREIGN KEY (run_id) REFERENCES team_runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS tool_grants (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    token_hash CHAR(64) NOT NULL UNIQUE,
    devices JSON NOT NULL,
    writable BOOLEAN NOT NULL,
    workspace BOOLEAN NOT NULL,
    approvals BOOLEAN NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
