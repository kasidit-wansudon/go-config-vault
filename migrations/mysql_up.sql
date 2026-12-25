CREATE TABLE IF NOT EXISTS config_entries (
    id           INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    -- Binary collation: without it DB_URL and db_url would be the same key.
    namespace    VARCHAR(200) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    config_key   VARCHAR(200) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    config_value TEXT         NOT NULL,
    is_secret    TINYINT(1)   NOT NULL DEFAULT 0,
    updated_by   VARCHAR(100),
    created_at   DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    UNIQUE KEY uq_namespace_key (namespace, config_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
