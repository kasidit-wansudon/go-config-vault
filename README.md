# go-config-vault

A small configuration server for a handful of Go services: values live in YAML
files, MySQL or environment variables, services read them over HTTP and are told
when one changes, and secrets are shown only to the tokens that need them.

It is meant for one team that wants to stop copying `.env` files around. It is
not a replacement for HashiCorp Vault; see [what it does not do](#what-it-does-not-do).

## Try it

Needs Go 1.26.

```bash
git clone https://github.com/kasidit-wansudon/go-config-vault && cd go-config-vault
cp config.example.yaml config.yaml && mkdir configs
export VAULT_TOKEN=$(openssl rand -hex 24) APP_TOKEN=$(openssl rand -hex 24)
go run ./cmd/vault-server
```

In a second terminal with the same two variables, watch a value as a service would:

```bash
VAULT_TOKEN=$APP_TOKEN go run ./examples/watch app/production database_url
```

And change it in a third:

```bash
curl -X PUT localhost:8080/v1/config/app/production/database_url \
     -H "Authorization: Bearer $VAULT_TOKEN" -d '{"value": "mysql://new:3306/app"}'
```

The watcher prints `changed mysql://new:3306/app` immediately. The new value is in
`configs/app/production.yaml`; edit that file by hand and the watcher follows
within two seconds.

To install the server alone:
`go install github.com/kasidit-wansudon/go-config-vault/cmd/vault-server@latest`,
then `vault-server -config config.yaml`.

## In a service

```go
import vault "github.com/kasidit-wansudon/go-config-vault/client"

client := vault.NewClient("http://vault-server:8080",
	vault.WithNamespace("app/production"),
	vault.WithAuthToken(os.Getenv("VAULT_TOKEN")),
	vault.WithWatch(),
	vault.WithErrorHandler(func(err error) { log.Print(err) }),
)
defer client.Close()

dbURL := client.Get("database_url")            // "" if there is none
key, err := client.Lookup(ctx, "jwt_secret")   // says why: ErrNotFound, ErrMasked, ...

client.Watch("database_url", func(newVal string) { reconnectDB(newVal) })
```

- The client holds a copy of its namespace, so `Get` is a map lookup. Without
  watching, the copy is renewed after `WithCacheTTL` (30 seconds).
- If the server is away, the last known values stay in use and the error handler
  is told. A service that starts while the server is down gets an error from
  `Lookup`, and its `Watch` callbacks run as soon as the values are known.
- Callbacks run one after the other. When a value changes faster than its callback works,
  steps in between are skipped, the last one never is. Deleting a key does not
  run the callback, so `reconnectDB` is not called with an empty string.

## Where values come from

[config.example.yaml](config.example.yaml) shows every setting. Backends are a
stack: the first that has a key wins, and changes go to the first that can be
written.

| Backend | |
|---|---|
| `env` | `CFG__APP__PRODUCTION__DATABASE_URL` is `database_url` in `app/production`. Read-only, read at start. |
| `yaml` | One file per namespace, `configs/app/production.yaml`. Changes through the API keep comments and order; anchors and aliases are written out. |
| `mysql` | Table [`config_entries`](migrations/mysql_up.sql), which several servers can share. `create_table: true` creates it. |
| `namespaces:` in the configuration | Defaults below everything else. Read-only. |

If an environment variable fixes a key, changing it through the API is refused
with 409 instead of having no effect. If a backend fails, requests fail: the
server does not fall back to a default that is probably wrong.

A namespace is always `<app>/<environment>`, in lower case.

## Secrets

In YAML a secret has a tag, over HTTP a flag, and for `env` you list patterns:

```yaml
database_url: mysql://db/app
jwt_secret: !secret 9f2c7d
```

- **Who sees them.** Only a token with `read_secrets: true`. All others, including
  the `auth_token` for administration, get `"value": "", "masked": true`. Give each
  service its own token for its own namespaces; one that names none is refused.
- **At rest.** With `encryption_key` set, secrets written through the API are
  stored encrypted (AES-256-GCM), bound to their namespace and key: pasted
  somewhere else, they do not open. Secrets you type into a file yourself stay as they
  are until they are next written through the API.
- **On the way.** Set `tls_cert` and `tls_key`, or put the server behind a proxy
  that does TLS. Without either, tokens and secrets cross the network in the open.
- Values and tokens do not appear in the server's log. A secret that is changed
  without mentioning `"secret"` stays one.

## HTTP API

All requests except `/health` need `Authorization: Bearer <token>`.

| | |
|---|---|
| `GET /v1/config/{app}/{env}/{key}` | One value |
| `PUT /v1/config/{app}/{env}/{key}` | Set it: `{"value": "...", "secret": true}` |
| `DELETE /v1/config/{app}/{env}/{key}` | 204, or 404 if there was nothing |
| `GET /v1/config/{app}/{env}` | All values: `{"namespace": "...", "entries": [...]}` with an `ETag` |
| `GET /v1/config/{app}/{env}?wait=30s` | With the last `ETag` in `If-None-Match`: answers when something changes, or 304 after at most a minute |
| `GET /v1/namespaces` | Those the token may see |
| `GET /health` | 503 if a backend cannot be read |

```json
{
  "namespace": "app/production",
  "key": "database_url",
  "value": "mysql://prod:3306/app",
  "secret": false,
  "masked": false,
  "updated_at": "2026-12-25T10:00:00Z"
}
```

`updated_at` is the time of the file for `yaml` and missing for read-only values;
only `mysql` remembers `updated_by`, the name of the token.

Watching is that `wait` request, repeated. Any HTTP client can do it. Changes
made through the same server are answered at once. For files and for other servers on the
same MySQL table, the server looks every `poll_interval` (2s), once per namespace
no matter how many clients wait.

## What it does not do

- No history, no roll-back, no audit trail beyond the request log. Files in git
  give you that.
- No leases, dynamic credentials or key rotation. After a change of
  `encryption_key`, every encrypted secret has to be sent again with `"secret": true`;
  until then its namespace answers with 500.
- One process can write to a YAML directory. For several servers use MySQL.
- Values are strings of up to 32 KiB.
- After a dead connection a watching client may need up to 35 seconds to notice.

## Tests

```bash
go test -race ./...
```

The same contract tests run against every writable backend. MySQL is included
when you name an empty database (the table is wiped); it was last run against MySQL 9.6:

```bash
VAULT_TEST_MYSQL_DSN='root@tcp(127.0.0.1:3306)/vault_test' go test ./backend
```

## License

MIT, see [LICENSE](LICENSE).
