CREATE TABLE IF NOT EXISTS async_jobs (
    id VARCHAR(64) PRIMARY KEY,
    user_id VARCHAR(48) NOT NULL,
    kind VARCHAR(24) NOT NULL,
    subject_id VARCHAR(64) NOT NULL,
    status VARCHAR(12) NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    replays INT NOT NULL DEFAULT 0,
    available_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    last_error VARCHAR(48) NOT NULL DEFAULT '',
    INDEX (status, available_at, id),
    INDEX (status, updated_at, id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS usage_daily_counts (
    day DATE NOT NULL,
    runtime_type VARCHAR(64) NOT NULL,
    kind VARCHAR(32) NOT NULL,
    user_id VARCHAR(48) NOT NULL,
    event_count BIGINT UNSIGNED NOT NULL,
    PRIMARY KEY (day, runtime_type, kind, user_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS attachment_thumbnails (
    attachment_id VARCHAR(64) PRIMARY KEY,
    png MEDIUMBLOB NOT NULL,
    FOREIGN KEY (attachment_id) REFERENCES attachments(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
