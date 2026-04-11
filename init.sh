#!/bin/bash
# init.sh — Scaffold go-config-vault project structure
set -e

PROJECT_NAME="${1:-go-config-vault}"
MODULE="github.com/kasidit-wansudon/${PROJECT_NAME}"
echo "🚀 Scaffolding ${PROJECT_NAME}..."

mkdir -p cmd/vault-server server backend client watcher migrations examples/service

cat > go.mod <<EOF
module ${MODULE}

go 1.21

require (
    github.com/go-sql-driver/mysql v1.8.1
    gopkg.in/yaml.v3 v3.0.1
)
EOF

cat > cmd/vault-server/main.go <<'EOF'
package main

import (
    "log"
    "net/http"
    "os"
)

func main() {
    port := os.Getenv("PORT")
    if port == "" {
        port = "8080"
    }
    log.Printf("🔐 Config Vault server starting on :%s", port)
    log.Fatal(http.ListenAndServe(":"+port, nil))
}
EOF

cat > backend/interface.go <<'EOF'
package backend

import "context"

// Backend stores and retrieves configuration values.
type Backend interface {
    Get(ctx context.Context, namespace, key string) (string, error)
    Set(ctx context.Context, namespace, key, value string, secret bool) error
    Delete(ctx context.Context, namespace, key string) error
    List(ctx context.Context, namespace string) (map[string]string, error)
    Watch(ctx context.Context, namespace string, onChange func(key, value string)) error
}
EOF

cat > client/client.go <<'EOF'
package client

import (
    "encoding/json"
    "fmt"
    "net/http"
    "time"
)

// Client retrieves config values from a vault server.
type Client struct {
    baseURL   string
    namespace string
    token     string
    cache     map[string]cacheEntry
    httpClient *http.Client
}

type cacheEntry struct {
    value     string
    expiresAt time.Time
}

// NewClient creates a vault client.
func NewClient(baseURL string, opts ...Option) *Client {
    c := &Client{
        baseURL:    baseURL,
        cache:      make(map[string]cacheEntry),
        httpClient: &http.Client{Timeout: 5 * time.Second},
    }
    for _, o := range opts {
        o(c)
    }
    return c
}

// Option configures the client.
type Option func(*Client)

func WithNamespace(ns string) Option  { return func(c *Client) { c.namespace = ns } }
func WithAuthToken(t string) Option   { return func(c *Client) { c.token = t } }

// Get retrieves a config value.
func (c *Client) Get(key string) string {
    url := fmt.Sprintf("%s/v1/config/%s/%s", c.baseURL, c.namespace, key)
    req, _ := http.NewRequest("GET", url, nil)
    req.Header.Set("Authorization", "Bearer "+c.token)
    resp, err := c.httpClient.Do(req)
    if err != nil || resp.StatusCode != 200 {
        return ""
    }
    defer resp.Body.Close()
    var result struct{ Value string `json:"value"` }
    json.NewDecoder(resp.Body).Decode(&result)
    return result.Value
}
EOF

cat > config.example.yaml <<'EOF'
server:
  port: 8080
  auth_token: "change-me-in-production"

backends:
  - type: yaml
    path: ./configs/

namespaces:
  app/production:
    database_url: "mysql://prod:3306/app"
    redis_url: "redis://prod-redis:6379"
    jwt_secret: "MASKED"
  app/staging:
    database_url: "mysql://staging:3306/app"
EOF

cat > migrations/mysql_up.sql <<'EOF'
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
EOF

cat > .gitignore <<'EOF'
/bin/
*.exe
vendor/
configs/*.yaml
EOF

echo "✅ Scaffold complete!"
echo "  go mod tidy && go run ./cmd/vault-server"
