// Package pgtest provisions throwaway PostgreSQL schemas for tests.
//
// Each schema is created in the database DATABASE_URL names and addressed by
// a DSN whose search_path selects it, so parallel test binaries never share
// tables. The caller drops the schema by deleting its DSN's lifetime; the
// URL helper registers that cleanup with testing.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver
)

// DefaultURL is the local development instance, used when DATABASE_URL is
// unset so the suite runs on a developer machine without extra configuration.
const DefaultURL = "postgres://proxyllm:proxyllm@127.0.0.1:5432/proxyllm?sslmode=disable" //nolint:gosec // local development database, not a credential

// BaseURL returns DATABASE_URL when set, the local default otherwise.
func BaseURL() string {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	return DefaultURL
}

// NewSchema creates a fresh schema in the database baseURL names and returns
// its name plus a DSN that selects it through search_path. The caller owns
// the schema and drops it with DropSchema.
func NewSchema(baseURL string) (schema, dsn string, err error) {
	// A random suffix keeps parallel test binaries apart; the retry covers
	// the vanishingly unlikely name collision.
	for attempt := 0; attempt < 3; attempt++ {
		suffix := make([]byte, 8)
		if _, err := rand.Read(suffix); err != nil {
			return "", "", fmt.Errorf("pgtest: schema name: %w", err)
		}
		schema = "test_" + hex.EncodeToString(suffix)

		db, err := sql.Open("pgx", baseURL)
		if err != nil {
			return "", "", fmt.Errorf("pgtest: open %s: %w", baseURL, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err = db.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"`)
		cancel()
		_ = db.Close()
		if err == nil {
			dsn, err := withSearchPath(baseURL, schema)
			return schema, dsn, err
		}
		if attempt == 2 {
			return "", "", fmt.Errorf("pgtest: create schema: %w", err)
		}
	}
	return "", "", fmt.Errorf("pgtest: create schema: exhausted retries")
}

// DropSchema removes schema and everything in it.
//
// The DROP retries on a deadlock (SQLSTATE 40P01): parallel test binaries
// drop their own schemas against one database, and CASCADE's catalog walk
// can interlock with another binary's DROP — the loser's statement is
// rolled back whole, so the retry is simply the same DROP again.
func DropSchema(baseURL, schema string) (err error) {
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err = db.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
		cancel()
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgDeadlockCode && attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
			continue
		}
		return fmt.Errorf("pgtest: drop schema %s: %w", schema, err)
	}
	return fmt.Errorf("pgtest: drop schema %s: exhausted retries", schema)
}

// pgDeadlockCode is PostgreSQL's deadlock-detected state (SQLSTATE 40P01).
const pgDeadlockCode = "40P01"

// URL returns a DSN for a fresh schema and registers its removal with t. A
// missing or unreachable database fails the test: the suite must never pass
// without testing the store it is about.
func URL(t testing.TB) string {
	t.Helper()
	base := BaseURL()
	schema, dsn, err := NewSchema(base)
	if err != nil {
		t.Fatalf("pgtest: %v (start PostgreSQL and set DATABASE_URL, or use %s)", err, DefaultURL)
	}
	t.Cleanup(func() {
		if err := DropSchema(base, schema); err != nil {
			t.Errorf("%v", err)
		}
	})
	return dsn
}

// withSearchPath appends the schema to a URL-form connection string; pgx
// passes unknown URL parameters as startup runtime parameters.
func withSearchPath(baseURL, schema string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("pgtest: parse %s: %w", baseURL, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
