CREATE TABLE IF NOT EXISTS bootstrap_lock (
    id INT PRIMARY KEY
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

INSERT IGNORE INTO bootstrap_lock (id) VALUES (1);

CREATE TABLE IF NOT EXISTS users (
    id VARCHAR(48) PRIMARY KEY,
    email VARCHAR(254) NOT NULL UNIQUE,
    display_name VARCHAR(64) NOT NULL,
    role VARCHAR(8) NOT NULL,
    disabled BOOLEAN NOT NULL DEFAULT FALSE,
    password_salt VARCHAR(128) NOT NULL,
    password_hash CHAR(64) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS user_tokens (
    token_hash CHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    kind VARCHAR(16) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS oauth_codes (
    code_hash CHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    client_id VARCHAR(64) NOT NULL,
    redirect_uri VARCHAR(255) NOT NULL,
    scope VARCHAR(512) NOT NULL,
    challenge CHAR(43) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    consumed_at DATETIME(6) NULL,
    INDEX (expires_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS mobile_logins (
    token_hash CHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    device_name VARCHAR(80) NULL,
    expires_at DATETIME(6) NOT NULL,
    requested_at DATETIME(6) NULL,
    approved_at DATETIME(6) NULL,
    rejected_at DATETIME(6) NULL,
    consumed_at DATETIME(6) NULL,
    INDEX (expires_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS devices (
    id VARCHAR(48) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    installation_id CHAR(36) NULL,
    name VARCHAR(255) NOT NULL,
    kind VARCHAR(8) NOT NULL,
    device_os VARCHAR(8) NULL,
    token_hash CHAR(64) NOT NULL,
    deleted_at DATETIME(6) NULL,
    last_seen_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    preferences JSON NOT NULL,
    capability_revision BIGINT NULL,
    capabilities JSON NULL,
    confirm_quit_on_shutdown BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE (user_id, installation_id),
    INDEX (user_id, deleted_at, created_at),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pairings (
    id VARCHAR(48) PRIMARY KEY,
    code CHAR(6) NULL UNIQUE,
    status VARCHAR(16) NOT NULL,
    server_url VARCHAR(2048) NULL,
    connector_id VARCHAR(48) NULL,
    sealed_token VARBINARY(256) NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
