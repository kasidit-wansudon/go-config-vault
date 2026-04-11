# go-config-vault

Centralized configuration server for Go services. Supports environment namespacing, secret masking, hot reload, and multiple backends.

[![Go Version](https://img.shields.io/badge/Go-1.21+-blue)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

## Features

- Namespaced configs: `app/production/database_url`
- Hot reload: services pick up changes without restart
- Backends: YAML file, MySQL, environment variables
- Secret masking: sensitive values hidden in logs and API
- HTTP REST API: GET / SET / DELETE
- Go client SDK with local cache + watch

## Architecture

```
Config Server (HTTP :8080)
    ├── Backends: YAML / MySQL / Env
    ├── Watcher: inotify / poll (hot reload)
    └── Client SDK
            ├── Local cache (TTL)
            └── Watch channel (notify on change)
```

## Installation

```bash
# Server binary
go install github.com/kasidit-wansudon/go-config-vault/cmd/vault-server@latest

# Client SDK
go get github.com/kasidit-wansudon/go-config-vault
```

## Configuration File

```yaml
# config.yaml
server:
  port: 8080
  auth_token: "your-secret-token"

backends:
  - type: yaml
    path: ./configs/

namespaces:
  app/production:
    database_url: "mysql://prod:3306/app"
    redis_url: "redis://prod-redis:6379"
    jwt_secret: "MASKED"         # marked as secret — never returned via API
  app/staging:
    database_url: "mysql://staging:3306/app"
```

## Client SDK

```go
client := vault.NewClient("http://vault-server:8080",
    vault.WithNamespace("app/production"),
    vault.WithAuthToken(os.Getenv("VAULT_TOKEN")),
    vault.WithWatch(),       // enable hot reload
    vault.WithCacheTTL(30*time.Second),
)

// Get value
dbURL := client.Get("database_url")

// Watch for changes
client.Watch("database_url", func(newVal string) {
    log.Printf("DB URL changed to: %s", newVal)
    reconnectDB(newVal)
})
```

## HTTP API

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/v1/config/{namespace}/{key}` | Get config value |
| `PUT` | `/v1/config/{namespace}/{key}` | Set config value |
| `DELETE` | `/v1/config/{namespace}/{key}` | Delete config key |
| `GET` | `/v1/config/{namespace}` | List all keys in namespace |
| `GET` | `/v1/namespaces` | List all namespaces |
| `GET` | `/health` | Health check |

### Response Format

```json
{
  "namespace": "app/production",
  "key": "database_url",
  "value": "mysql://prod:3306/app",
  "masked": false,
  "updated_at": "2026-04-11T10:00:00Z"
}
```

## Database Schema (MySQL backend)

```sql
CREATE TABLE config_entries (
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
```

## Project Structure

```
go-config-vault/
├── cmd/vault-server/main.go    # Standalone server binary
├── server/
│   ├── server.go               # HTTP server setup
│   └── handler.go              # REST handlers
├── backend/
│   ├── interface.go
│   ├── yaml.go
│   ├── mysql.go
│   └── env.go
├── client/
│   ├── client.go               # Client SDK
│   └── watch.go                # Hot-reload watcher
└── migrations/mysql_up.sql
```

## Related Projects

- [deploy-kit](https://github.com/kasidit-wansudon/deploy-kit) — reads deploy config
- [oak-cli](https://github.com/kasidit-wansudon/oak-cli) — `oak config get/set`

## License

MIT
