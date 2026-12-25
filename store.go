package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

// hourLayout is the bucket key stored in traffic.hour; it sorts lexically.
const hourLayout = "2006-01-02 15"

const readOnlyDriverName = "sqlite-ro"

var registerRODriverOnce sync.Once

func ensureReadOnlyDriver() {
	registerRODriverOnce.Do(func() {
		drv := &sqlite.Driver{}
		drv.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
			reg, ok := conn.(sqlite.AuthorizerRegisterer)
			if !ok {
				return fmt.Errorf("sqlite driver does not support authorizer")
			}
			return reg.RegisterAuthorizer(readOnlyAuthorizer)
		})
		sql.Register(readOnlyDriverName, drv)
	})
}

// readOnlyAuthorizer restricts SQLite read-only connections at statement
// prepare time so callers cannot bypass mode=ro via PRAGMA, ATTACH, or VACUUM.
func readOnlyAuthorizer(action sqlite.AuthorizerActionCode, _, _, _, _ string) sqlite.AuthorizerReturnCode {
	switch action {
	case sqlite.AuthSelect, sqlite.AuthRead, sqlite.AuthFunction, sqlite.AuthRecursive:
		return sqlite.AuthorizerOK
	default:
		return sqlite.AuthorizerDeny
	}
}

const schema = `
CREATE TABLE IF NOT EXISTS traffic (
	hour     TEXT NOT NULL,
	policy   TEXT NOT NULL,
	host     TEXT NOT NULL,
	process  TEXT NOT NULL,
	up       INTEGER NOT NULL,
	down     INTEGER NOT NULL,
	requests INTEGER NOT NULL,
	PRIMARY KEY (hour, policy, host, process)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);`

func sqliteDSN(path, query string) string {
	return "file:" + filepath.ToSlash(path) + "?" + query
}

func openDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := sqliteDSN(path, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return db, nil
}

func openReadOnlyDB(path string) (*sql.DB, error) {
	ensureReadOnlyDriver()
	dsn := sqliteDSN(path, "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	db, err := sql.Open(readOnlyDriverName, dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// runSQL executes a read-only SQL query and returns all rows as JSON-friendly maps.
func runSQL(ctx context.Context, db *sql.DB, query string) ([]map[string]any, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("empty SQL query")
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
			row[col] = vals[i]
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
