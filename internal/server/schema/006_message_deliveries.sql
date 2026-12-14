CREATE TABLE IF NOT EXISTS message_deliveries (
    session_id VARCHAR(190) NOT NULL,
    client_id VARCHAR(160) NOT NULL,
    status VARCHAR(24) NOT NULL,
    preview VARCHAR(96) NOT NULL,
    native_queue_id VARCHAR(190) NULL,
    turn_id VARCHAR(190) NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (session_id, client_id),
    INDEX (session_id, status, updated_at),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
