CREATE TABLE IF NOT EXISTS config_entries (
    id           INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    namespace    VARCHAR(200)  NOT NULL,
    config_key   VARCHAR(200)  NOT NULL,
    config_value TEXT          NOT NULL,
    is_secret    TINYINT(1)    NOT NULL DEFAULT 0,
    updated_by   VARCHAR(100),
    created_at   DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    UNIQUE KEY uq_namespace_key (namespace, config_key),
    INDEX idx_namespace (namespace)
) ENGINE=InnoDB;
