# ADR-003: Persistence — PostgreSQL via pgx

- **Status**: Accepted

## Context

PROxyLLM must persist: layered config, provider credentials (OAuth tokens,
API keys), client API keys (hashed), request logs, usage stats, WebUI admin
accounts, routing rules, sessions. Write pattern: modest OLTP plus bursty
stream-completion log inserts. Volume: MB to low GB. Deployment: one binary
plus one PostgreSQL database, reached through `DATABASE_URL`.

## Criteria

Transactions for concurrent WebUI writes; query/filter/aggregate for logs
and stats; concurrent readers and writers; backup and restore; at-rest
encryption at the application layer; retention management; a CGO-free
static binary.

## Options considered

| Criterion | PostgreSQL via pgx | Config files (YAML) | Hybrid files + JSONL |
|---|---|---|---|
| Transactions / concurrent writes | 5 | 1 | 2 |
| Query/filter/aggregate | 5 | 1 | 2 |
| Concurrent readers and writers | 5 | 1 | 2 |
| Backup and restore | 4 | 5 | 3 |
| At-rest encryption (app envelope) | 5 | 2 | 2 |
| Retention management | 5 | 1 | 2 |
| Static binary (CGO-free driver) | 5 | 5 | 5 |
| **Total** | **34** | **16** | **18** |

## Decision

**PostgreSQL via `github.com/jackc/pgx/v5`** (pure Go, CGO-free — preserves
the static binary), reached through `DATABASE_URL`. The schema is owned by
an ordered, append-only migration list tracked in `schema_migrations`; a
fresh installation starts from an empty database.

## Consequences

- Backup and restore use the database's own tooling (`pg_dump`/`pg_restore`,
  or the provider's snapshot); the writable data directory holds only the
  master key and uploaded logos.
- Concurrent readers and writers go through a small connection pool
  (ADR-016), so one slow query does not serialize every other request.
- Log ingestion aggregates into `usage_daily`, and retention prunes request
  logs, sub-operations and payloads on their windows.
- The pure-Go pgx driver keeps CGO out of the build.
- Application-layer AES-256-GCM envelope encryption for secrets — the
  database alone never decrypts provider credentials.
