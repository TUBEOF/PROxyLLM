# ADR-016: Scalability and concurrency for hundreds of clients

- **Status**: Accepted
- **Related**: ADR-003 (PostgreSQL via pgx), ADR-007 (storage/auth/security),
  ADR-015 (web-tool resilience)

## Context

The proxy is expected to serve several hundred concurrent users. Reading the
request path with that number in mind turned up work that is negligible at one
client and a ceiling at hundreds — none of it a correctness bug, all of it paid
per request:

1. **A KDF on every authenticated request is the cost to remove.** Argon2id
   verification (19 MiB, t=2, plus a per-request `last_used_at` write) costs
   **86.7 ms** p99 on this machine against **15.7 ms** for the same path with
   the key check removed — the difference is the KDF and the extra DB round
   trips, on every request. A 256-bit CSPRNG secret has nothing for a KDF to
   protect, so a keyed MAC removes that work.
2. **Store queries need a concurrency budget.** Six to ten queries run per
   request; on a single connection they would serialize, reads included.
3. **An untuned HTTP transport pools nothing beyond two in-flight requests per
   host** (Go's `MaxIdleConnsPerHost` default is 2): a burst of 8 concurrent
   requests, twice, opened **11** connections instead of 8.
4. **Locks must not serialize unrelated work.** The live-log hub took one global
   mutex once per subscriber per event; the provider registry took a write lock
   for reads; the router took its rule mutex to increment a round-robin counter;
   the health tracker had one mutex for every operation.
5. **Two unbounded waits in the emulation path** (a tool call and the round-trip
   loop), addressed in ADR-015.

## Criteria

- Remove per-request work that scales with clients, not with requests.
- Keep the security properties: a stolen database must still not yield client
  keys, and revocation must stay immediate.
- Prefer measured claims over asserted ones, and keep the measurements
  machine-independent where the host is unreliable.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Keep Argon2id, add a short-lived verify cache | No format change | A revoked key keeps working until the TTL; new state to reason about |
| Keyed MAC (HMAC-SHA256) under a master-key-derived secret | Removes the KDF from the request path entirely; standard for API keys | Ties client-key hashes to the master key (rotation must reissue keys) |
| Raise the connection limit only | Trivial | More connections, same per-request work; reads still wait on the shared budget |
| Split readers and a single writer onto two handles | Deterministic writes | More state; unnecessary while PostgreSQL serves concurrent readers and writers |
| Move request logging to an async writer | Removes the log write from the handler | The live SSE row and `reqlog.finish` depend on the synchronous id — a real refactor for a cost not yet measured |

## Decision

**Take the per-request costs out: client keys verify with a keyed MAC, the store
gets a small connection pool, the transport is tuned, and the locks that
serialize unrelated work are split. Defer the invasive changes until a
measurement asks for them.**

- **Client keys**: `$hmacsha256$v=1$<salt>$<mac>`, MAC key
  `HMAC-SHA256(masterKey, "proxyllm.client-key-hash/v1")` derived once at
  startup. Verification is a constant-time compare. Argon2id rows already in
  the table keep verifying and are rewritten on their first successful use, so
  no issued key stops working. Admin passwords stay on Argon2id: they are
  human-chosen, low-entropy secrets.
- **Store**: `MaxOpenConns` 4. PostgreSQL serves concurrent readers and writers;
  the pool exists so that a request's queries stop queueing behind each other.
- **Transport**: `MaxIdleConnsPerHost` 32, `MaxIdleConns` 200, an explicit dial
  timeout, `ResponseHeaderTimeout` 30 s, `IdleConnTimeout` 90 s. Accounts of one
  emulator pool share a single client (ADR-015). The chat transports'
  `ResponseHeaderTimeout` is five minutes: 30 s equals the firecrawl/ollamaweb
  *total* budget and cannot bound a model generation; on the complete emulation
  path it would kill healthy reasoning answers (ADR-018).
- **Locks**: the log hub uses two locks and a per-subscriber lock with a closed
  flag, so the fan-out never holds a global lock; the provider registry's reads
  take a reader lock; the round-robin counter is atomic per rule; the health
  tracker's reads take a reader lock.

## Consequences

Easier: authentication does not dominate a request (measured: the auth-on
path's p99 is 16.6 ms here, against 15.7 ms with the key check removed — the gap
is within noise, which is what `internal/e2e/scalability_test.go` asserts);
bursts reuse connections; a request's registration does not queue behind the
log broadcast.

Harder / accepted:

- **Master-key rotation also invalidates client keys.** They are
  display-once, so the secrets cannot be recovered to be re-hashed. Rotation
  already requires re-entering provider credentials, so this widens an existing
  operation rather than adding a new one; the versioned hash prefix leaves room
  for a multi-key ring if that becomes worth building. A store with no master
  key uses the Argon2id scheme (tests, and any embedding that never configured
  one) — verification is by the hash's own prefix, so a mixed table is valid.
- **A read/write split is deferred** until database contention is actually
  observed; the concurrency test asserts correctness (every request served and
  logged) rather than a timing this host cannot measure honestly.
- **The async log writer is deferred**: it would decouple the live SSE row from
  the synchronous id, and the current measurement does not justify that.
- **Health sharding** (one mutex per provider shard) is deferred for the same
  reason.
- **The absolute latency budget (10 ms p99) needs a quiet-runner
  calibration**: this container measures 16.6 ms. The scalability test measures
  the PRODUCTION path (key check included), so the number covers what a client
  actually waits for.
