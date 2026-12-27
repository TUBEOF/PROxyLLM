// Package storage implements PostgreSQL persistence via
// github.com/jackc/pgx/v5: connection management, migrations, and the
// AES-256-GCM secret envelope. The redaction layer
// (internal/observability/redact) is built first and gates all logging in
// this package.
package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"github.com/tubeof/proxyllm/internal/config"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver
)

// maxOpenConns is the connection-pool size (ADR-016): enough that reads stop
// queueing behind each other, small enough to stay within the database's
// connection budget on a small deployment. The concurrency test asserts the
// behaviour this promises, not just the number.
const maxOpenConns = 4

// Store wraps the PostgreSQL handle and provides typed accessors.
type Store struct {
	db *sql.DB
	// dataDir is the server's writable state directory, where operator
	// uploads (provider logos) live. It also holds the master key file by
	// default, but it is independent of the database.
	dataDir  string
	envelope atomic.Pointer[Envelope]

	// keyHasher hashes client keys (see keyhash.go). Nil until main derives it
	// from the master key — verification fails closed and key creation is
	// refused, because a hash without its MAC key can never be verified.
	keyHasher atomic.Pointer[KeyHasher]
}

// Open connects to the PostgreSQL database named by cfg.URL and applies the
// pending migrations. The data directory is created before anything else so
// the master key file and provider logos have a home even when the database
// is remote. The master key is resolved separately (see LoadMasterKey).
func Open(cfg config.StorageConfig) (*Store, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("storage: no database URL (set DATABASE_URL)")
	}
	if cfg.DataDir != "" {
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return nil, fmt.Errorf("storage: create data dir: %w", err)
		}
	}

	db, err := sql.Open("pgx", cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("storage: open database: %w", err)
	}

	// A small pool, not a single connection (ADR-016). One connection
	// serializes EVERY query in the process — reads included — which is fine at
	// low traffic and a throughput ceiling at high traffic: the request path runs
	// six to ten of them per request, none of which needs to wait for another
	// request's read. PostgreSQL serves concurrent writers, so the pool only has
	// to cover the queries in flight.
	db.SetMaxOpenConns(maxOpenConns)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: ping database: %w", err)
	}

	s := &Store{db: db, dataDir: cfg.DataDir}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// DataDir is the server's writable state directory, shared with operator
// uploads.
func (s *Store) DataDir() string {
	if s.dataDir == "" {
		return "."
	}
	return s.dataDir
}

// Envelope returns the secret envelope, or nil if none was set. Safe for
// concurrent use with SetEnvelope (e.g. future hot key rotation).
func (s *Store) Envelope() *Envelope {
	return s.envelope.Load()
}

// SetEnvelope attaches the secret envelope. Called by main after master
// key resolution; secret-column accessors require it.
func (s *Store) SetEnvelope(e *Envelope) {
	s.envelope.Store(e)
}

// SetKeyHasher attaches the client-key hasher, derived from the SAME master key
// as the envelope. main sets both at startup, adjacent — see keyhash.go for why
// client keys use a keyed MAC rather than Argon2id, and for what that means for
// master-key rotation.
func (s *Store) SetKeyHasher(h *KeyHasher) {
	s.keyHasher.Store(h)
}

// HashClientKey hashes a client key for storage: the keyed MAC under the
// master-key-derived hasher. A store with no hasher (never configured —
// main sets one at startup) REFUSES the write: a hash without its MAC
// key cannot be verified, so storing anything is pointless.
func (s *Store) HashClientKey(secret string) (string, error) {
	h := s.keyHasher.Load()
	if h == nil {
		return "", fmt.Errorf("storage: no client-key hasher configured (master key missing): %w", ErrInvalid)
	}
	return h.Hash(secret)
}

// VerifyClientKeyHash reports whether secret produced stored. Only the
// keyed-MAC scheme verifies: a hash in the earlier Argon2id procedure is
// REFUSED (fail-closed on any stored value the scheme prefix does not
// match — nothing the server writes today can be re-verified that way).
func (s *Store) VerifyClientKeyHash(stored, secret string) bool {
	h := s.keyHasher.Load()
	if h == nil {
		// A keyed-MAC row with no MAC key cannot be verified. Fail closed.
		return false
	}
	return h.Verify(stored, secret)
}

// Close releases the database handle.
func (s *Store) Close() error {
	return s.db.Close()
}
