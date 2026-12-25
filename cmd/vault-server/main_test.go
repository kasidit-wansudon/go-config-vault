package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/client"
)

func write(t *testing.T, text string) string {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// The example configuration, as the README tells people to use it.
func TestExampleConfig(t *testing.T) {
	example, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	text := strings.NewReplacer("port: 8080", "port: 0", "# host:", "host:", "./configs/", dir).Replace(string(example))
	t.Setenv("VAULT_TOKEN", "admin")
	t.Setenv("APP_TOKEN", "app")
	t.Setenv("CFG__APP__PRODUCTION__REDIS_URL", "redis://from-env")
	os.MkdirAll(filepath.Join(dir, "app"), 0o700)
	os.WriteFile(filepath.Join(dir, "app", "production.yaml"), []byte("redis_url: from-file\nport: 1234\n"), 0o600)

	ctx, stop := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- run(ctx, write(t, text), slog.New(slog.DiscardHandler), ready) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	c := client.NewClient("http://"+addr, client.WithNamespace("app/production"), client.WithAuthToken("app"), client.WithWatch())
	defer c.Close()
	for key, want := range map[string]string{
		"redis_url":    "redis://from-env",
		"port":         "1234",
		"database_url": "mysql://prod:3306/app",
		"jwt_secret":   "example-only",
	} {
		if got, err := c.Lookup(t.Context(), key); got != want {
			t.Errorf("%s = %q, want %q (%v)", key, got, want, err)
		}
	}
	time.Sleep(200 * time.Millisecond) // the client is waiting for changes by now
	start := time.Now()
	stop()
	if err := <-done; err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("shutdown took %v: %v", time.Since(start), err)
	}
}

func TestBadConfigsAreRefused(t *testing.T) {
	t.Setenv("DSN_WITH_PASSWORD", "root:hunter2@nonsense")
	for text, want := range map[string]string{
		"server: {auth_token: '${NOT_SET_ANYWHERE}'}": "NOT_SET_ANYWHERE",
		"server: {auth_tokn: x}":                      "auth_tokn",
		"server: {port: 0}":                           "no tokens",
		"server: {auth_token: x, encryption_key: c2hvcnQ=}\nbackends: [{type: env, prefix: X}]": "want 32",
		"server: {tokens: [{name: shop, token: y}]}":                                            "name its namespaces",
		"server: {auth_token: x, tls_cert: a.pem}":                                              "tls_key",
		"server: {auth_token: x}\nbackends: [{type: yaml, path: ./does-not-exist}]":             "backend 1 (yaml)",
		"server: {auth_token: x}\nbackends: [{type: redis}]":                                    "want yaml, mysql or env",
		"server: {auth_token: x}\nbackends: [{type: env}]":                                      "prefix",
		"server: {auth_token: x}\nbackends: [{type: mysql, dsn: '${DSN_WITH_PASSWORD}'}]":       "cannot parse the DSN",
		"server: {auth_token: x}\nnamespaces: {production: {a: b}}":                             "<app>/<environment>",
		"server: {auth_token: x, tokens: [{name: admin, token: y, namespaces: [a/b]}]}":         "another one",
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // or an accepted one would run on
		err := run(ctx, write(t, text), slog.New(slog.DiscardHandler), nil)
		cancel()
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s\n  error %v, want %q", text, err, want)
		}
	}
}
