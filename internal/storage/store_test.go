package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
)

// Spec: PostgreSQL via pgx, timestamptz/jsonb/boolean column types, foreign
// keys ON; migrations are ordered, append-only, and run exactly once (tracked
// in schema_migrations). ADR-016 sizes the connection pool (see
// TestOpen_ConnectionPoolHandlesConcurrency).

func TestOpen_MigrationsApplied(t *testing.T) {
	s, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("query migrations: %v", err)
	}
	if count != len(migrations) {
		t.Errorf("applied migrations: got %d want %d", count, len(migrations))
	}

	// All core tables exist and are queryable.
	for _, table := range []string{
		"config", "providers", "provider_tokens", "models", "routing_rules",
		"client_keys", "webui_admins", "request_logs", "usage_daily",
	} {
		// table comes from the fixed list above, not user input.
		if _, err := s.db.Exec("SELECT 1 FROM " + table + " WHERE 1=0"); err != nil { //nolint:gosec // fixed test list
			t.Errorf("table %s not queryable: %v", table, err)
		}
	}
}

func TestOpen_MigrationsRunExactlyOnce(t *testing.T) {
	cfg := testCfg(t)
	s, err := Open(cfg)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen: migrations must not re-run or duplicate.
	s2, err := Open(cfg)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var count int
	if err := s2.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(migrations) {
		t.Errorf("re-open: applied migrations %d, want %d (no duplicates)", count, len(migrations))
	}
}

// TestOpen_PostgresColumnTypes pins the schema mapping: unix-second fields
// arrive as timestamptz, JSON blobs as jsonb, flags as boolean, and identity
// columns as bigint. A future port that quietly stores strings again would
// lose ordering, range filtering and JSON validation.
func TestOpen_PostgresColumnTypes(t *testing.T) {
	s, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	columns := []struct{ table, column, want string }{
		{"request_logs", "ts", "timestamp with time zone"},
		{"request_logs", "id", "bigint"},
		{"request_logs", "usage", "jsonb"},
		{"request_child_logs", "ts", "timestamp with time zone"},
		{"request_payloads", "ts", "timestamp with time zone"},
		{"webui_sessions", "last_seen_at", "timestamp with time zone"},
		{"providers", "enabled", "boolean"},
		{"providers", "config", "jsonb"},
		{"client_keys", "revoked", "boolean"},
		{"routing_rules", "enabled", "boolean"},
		{"routing_rules", "chain", "jsonb"},
		{"usage_daily", "requests", "bigint"},
	}
	for _, c := range columns {
		var got string
		if err := s.db.QueryRow(`
			SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema()
			  AND table_name = $1 AND column_name = $2`,
			c.table, c.column).Scan(&got); err != nil {
			t.Errorf("%s.%s: %v", c.table, c.column, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s.%s type = %q, want %q", c.table, c.column, got, c.want)
		}
	}
}

// TestOpen_ConnectionPoolHandlesConcurrency (ADR-016): the single
// connection ADR-003 chose was a SQLITE_BUSY mitigation. ADR-016 replaced it with
// a small pool plus the pragmas that make a pool safe, so the property to pin is
// not the number but the behaviour — concurrent readers and writers must all
// succeed, which is exactly what a mis-sized pool or a missing busy timeout would
// break.
func TestOpen_ConnectionPoolHandlesConcurrency(t *testing.T) {
	s, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// The pool size is part of the contract (a future edit that quietly drops it
	// back to one connection would serialize every read).
	if got := s.db.Stats().MaxOpenConnections; got != maxOpenConns {
		t.Errorf("MaxOpenConnections: got %d want %d", got, maxOpenConns)
	}

	ctx := context.Background()
	if err := s.EnsureProvider(ctx, "p1", "custom", "P1"); err != nil {
		t.Fatalf("ensure provider: %v", err)
	}

	const writers, readers, each = 6, 6, 25
	var wg sync.WaitGroup
	errs := make(chan error, (writers+readers)*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, err := s.InsertRequestLog(ctx, RequestLog{
					Timestamp: int64(1760000000 + w*100 + i), ProviderID: "p1", Model: "m", Status: 200,
				}); err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, err := s.ListRequestLogs(ctx, 10); err != nil {
					errs <- fmt.Errorf("reader: %w", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent access failed (a too-small pool would surface here): %v", err)
	}

	rows, err := s.ListRequestLogs(ctx, writers*each+1)
	if err != nil {
		t.Fatalf("ListRequestLogs: %v", err)
	}
	if len(rows) != writers*each {
		t.Errorf("persisted rows = %d, want %d — every concurrent write must land", len(rows), writers*each)
	}
}

func TestCRUD_ProviderAndModel(t *testing.T) {
	s, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	if _, err := s.db.Exec(`INSERT INTO providers (id, type, name) VALUES ('p1', 'ollama', 'Ollama Cloud')`); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	// Foreign key enforced: model with unknown provider must fail.
	if _, err := s.db.Exec(`INSERT INTO models (id, provider_id, name) VALUES ('m1', 'nope', 'x')`); err == nil {
		t.Error("foreign key violation must fail")
	}
	if _, err := s.db.Exec(`INSERT INTO models (id, provider_id, name) VALUES ('m1', 'p1', 'gpt-oss:120b')`); err != nil {
		t.Fatalf("insert model: %v", err)
	}

	var name string
	if err := s.db.QueryRow(`SELECT name FROM models WHERE id='m1'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "gpt-oss:120b" {
		t.Errorf("model name: got %q", name)
	}
}

// jsonEquivalent reports whether got and want carry the same JSON value.
// jsonb normalizes whitespace and key order on the way through the database,
// so byte equality is not the storage contract.
func jsonEquivalent(t *testing.T, got, want []byte) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("stored value is not JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("expected value is not JSON: %v (%s)", err, want)
	}
	return reflect.DeepEqual(g, w)
}

// testCfg returns a StorageConfig over a fresh, isolated PostgreSQL schema
// plus a temp data directory.
func testCfg(t *testing.T) config.StorageConfig {
	t.Helper()
	return config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()}
}
