package backend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kasidit-wansudon/go-config-vault/migrations"
)

// MySQL keeps entries in the table config_entries, see migrations/mysql_up.sql.
// Several servers may share it.
type MySQL struct{ db *sql.DB }

// OpenMySQL connects with a DSN of github.com/go-sql-driver/mysql, for example
// user:password@tcp(host:3306)/dbname.
func OpenMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("mysql: cannot parse the DSN") // the cause may quote the password
	}
	cfg.ParseTime, cfg.Loc = true, time.UTC
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	// DATETIME has no zone, so the session has to agree with the driver.
	cfg.Params["time_zone"] = "'+00:00'"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("mysql: %w", err)
	}
	db := sql.OpenDB(connector)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("mysql: %w", err)
	}
	return &MySQL{db: db}, nil
}

func (m *MySQL) Close() error { return m.db.Close() }

// CreateTable creates the table unless it exists.
func (m *MySQL) CreateTable(ctx context.Context) error {
	_, err := m.db.ExecContext(ctx, migrations.MySQL)
	return err
}

const selectEntry = `SELECT namespace, config_key, config_value, is_secret, updated_at, COALESCE(updated_by, '') FROM config_entries `

func scan(row interface{ Scan(...any) error }) (e Entry, err error) {
	err = row.Scan(&e.Namespace, &e.Key, &e.Value, &e.Secret, &e.UpdatedAt, &e.UpdatedBy)
	return e, err
}

func (m *MySQL) Get(ctx context.Context, namespace, key string) (Entry, error) {
	e, err := scan(m.db.QueryRowContext(ctx, selectEntry+`WHERE namespace = ? AND config_key = ?`, namespace, key))
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	return e, err
}

func (m *MySQL) List(ctx context.Context, namespace string) ([]Entry, error) {
	rows, err := m.db.QueryContext(ctx, selectEntry+`WHERE namespace = ? ORDER BY config_key`, namespace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []Entry
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (m *MySQL) Namespaces(ctx context.Context) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT DISTINCT namespace FROM config_entries ORDER BY namespace`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			return nil, err
		}
		names = append(names, ns)
	}
	return names, rows.Err()
}

func (m *MySQL) Set(ctx context.Context, e Entry) error {
	if err := e.Check(); err != nil {
		return err
	}
	_, err := m.db.ExecContext(ctx, `
		INSERT INTO config_entries (namespace, config_key, config_value, is_secret, updated_by)
		VALUES (?, ?, ?, ?, NULLIF(?, ''))
		ON DUPLICATE KEY UPDATE
			config_value = VALUES(config_value), is_secret = VALUES(is_secret), updated_by = VALUES(updated_by)`,
		e.Namespace, e.Key, e.Value, e.Secret, e.UpdatedBy)
	return err
}

func (m *MySQL) Delete(ctx context.Context, namespace, key string) error {
	res, err := m.db.ExecContext(ctx, `DELETE FROM config_entries WHERE namespace = ? AND config_key = ?`, namespace, key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}
