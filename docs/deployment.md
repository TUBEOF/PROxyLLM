# Deployment

Three deployment shapes are supported: the compose stack (recommended), the
published container image, and static binary archives. All three run the
same single binary with the console embedded. The proxy's durable state is a
PostgreSQL database plus a small data directory holding the envelope master
key (and uploaded provider logos); the compose stack persists both in
bind-mounted host directories, and Redis runs beside them as a cache whose
snapshot is not part of a backup.

## Docker Compose (recommended)

[`docker/compose.yaml`](../docker/compose.yaml) runs the published
multi-arch proxy image together with PostgreSQL 18 and Redis 8. All three
services pull their image on every start (`pull_policy: always`), so a
restart also picks up a re-pushed tag, and all three keep their writable
state in bind mounts beside the compose file.

A new installation is two steps:

```bash
cp docker/.env.example docker/.env   # edit the credentials and the image tag
docker compose -f docker/compose.yaml up -d
```

Compose reads `.env` from the compose file's directory (`docker/`), not
from the shell's working directory, and
[`docker/.env.example`](../docker/.env.example) documents every variable it
consumes: `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `DATABASE_URL`,
`REDIS_URL`, `REDIS_MAXMEMORY` and `PROXYLLM_TAG`. The `postgres` service
creates its superuser and database from the `POSTGRES_*` values on the
first start; `DATABASE_URL` must name the same user, password and database,
or the proxy cannot connect. The shipped values are placeholders — set a
real password before exposing the stack anywhere.

The proxy waits for PostgreSQL and Redis to report healthy (`pg_isready`,
`redis-cli ping`), and all three services restart `unless-stopped`. First
login is the console's bootstrap form on `http://localhost:8080`, which is
open only while no admin exists
([getting started](getting-started.md#first-run)).

The `redis` service is the proxy's dedicated [tool-result
cache](configuration.md#tool-result-cache). It runs Redis 8 with
`--maxmemory ${REDIS_MAXMEMORY:-64mb}` and
`--maxmemory-policy allkeys-lru`: the cache is bounded by the operator's
`REDIS_MAXMEMORY` setting (default `64mb`), and when full the least recently
used entries are evicted first. The proxy separately refuses to store any
single entry above 256 KiB, whatever limit Redis is configured with.

`PROXYLLM_TAG` selects the image tag: the default is a pinned release for
reproducible deployments (the release step re-points it, see
[release](development.md#release)), and `latest` follows the newest
release. `IMAGE` overrides the whole reference instead; that is what
`make docker` uses to run a local build (`--pull missing` keeps Compose
from fetching the local tag).

The stack writes three bind-mounted directories beside the compose file:

| Directory | Holds |
|---|---|
| `data/` | the envelope master key (`master.key`) and uploaded logos — the proxy's only persistent writable path |
| `pgdata/` | the PostgreSQL cluster, mounted at `/var/lib/postgresql` (PostgreSQL 18's declared volume) |
| `redisdata/` | Redis's dataset and RDB snapshot, mounted at `/data`; a cache, not part of a backup |

The master key stays a file in `data/`; no variable in `.env` carries it.
Back up the database and that file together — dump the database with
[`scripts/backup.sh`](../scripts/backup.sh) instead of copying `pgdata/` —
because the database without the key cannot read its own encrypted rows
([Day 2](operating.md#day-2)). The Redis cache is not backed up.

The `test` profile in the same file stays independent of the stack: it is a
disposable PostgreSQL and Redis on host ports 55432 and 56379 with tmpfs
data and its own credentials, needs no `.env`, and backs
`make test-e2e-container` ([development](development.md#tests)).

## Container hardening

The image is distroless static: no shell, no package manager, nothing to
exec into. It declares `USER nonroot:nonroot` and pre-creates `/data` owned
by that UID, so a volume mounted there works unmodified.

The compose profile adds, with the reason each one is there:

- **`user: "0:0"`** — this looks like the opposite of hardening and is the
  deliberate choice. The bind-mounted `./data` belongs to the invoking user
  (or is created by Docker as root), and a fixed non-root UID inside the
  container cannot be made to match every host — including Docker Desktop
  file sharing, where the UID has no host meaning at all. Running as root
  sidesteps the ownership question entirely and works on any host. Nothing
  else in the profile is relaxed for it: the root filesystem is still
  read-only, with `/data` as the only persistent writable path and `/tmp` as
  a size-capped tmpfs scratch mount. If the host
  directory's ownership is under your control, `user: "65532:65532"` — the
  image's own non-root user — is a supported tightening.
- **`read_only: true`** — the image's own filesystem is not writable. A
  process that could rewrite its binary or drop a file in `/` cannot.
- **`tmpfs: /tmp:size=16m,noexec,nosuid`** — runtime scratch is a
  size-capped, non-executable, non-setuid tmpfs, so scratch cannot grow
  without bound and nothing left there survives a restart.

**The healthcheck is the binary itself**: `["CMD", "/proxyllm",
"-healthcheck"]`, 30 s interval, 5 s timeout, 3 retries, 5 s start period.
It is in-binary because the distroless image has no shell and no `curl` to
probe with. It resolves its target in this order:

1. `PROXYLLM_HEALTHCHECK_ADDR`
2. `PROXYLLM_SERVER_ADDR`
3. `localhost:8080`

A leading colon is rewritten, so the container's own `:8080` bind is probed
as `localhost:8080`. It then issues one `GET /healthz`, gives up after 3 s,
and exits 0 or 1. See
[configuration](configuration.md#environment-variables).

## Prebuilt images

Every release publishes a multi-arch manifest list (amd64 and arm64) to
GHCR:

Start PostgreSQL 18 first (or use an existing reachable database), then run
the image with its connection string:

```bash
docker run -d -p 8080:8080 --user "0:0" -v ./data:/data \
  -e DATABASE_URL='postgres://user:pass@host:5432/proxyllm?sslmode=disable' \
  ghcr.io/tubeof/proxyllm:v3.0.0
```

`DATABASE_URL` is required; `REDIS_URL` is optional and enables the
tool-result cache. `:latest` tracks the newest release; a version tag is the
reproducible choice. The image is distroless, so there is no shell to
configure it from — configuration comes from environment variables or a
mounted `config.json` ([configuration](configuration.md)). A host bind mount keeps the host's
ownership, which the image's own `nonroot` user (UID 65532) cannot write, so
the example passes `--user "0:0"` — the same deliberate root choice as the
compose profile ([container hardening](#container-hardening)). If the data
directory is under your control, `chown 65532:65532 ./data` and
`--user "65532:65532"` is a supported tightening; on a Linux host, a
directory you created also works with `--user "$(id -u):$(id -g)"`.

## Binary archives

GitHub Releases also ship per-OS/arch archives
(`proxyllm_<version>_<os>_<arch>.tar.gz`, zip on Windows, with
`checksums.txt` beside them). The console is embedded in the binary, so
there is nothing else to install:

The binary needs a reachable PostgreSQL 18 database and its connection
string; `REDIS_URL` is optional:

```bash
tar -xzf proxyllm_3.0.0_linux_amd64.tar.gz
export DATABASE_URL='postgres://user:pass@host:5432/proxyllm?sslmode=disable'
./proxyllm
```

## TLS

The server speaks plain HTTP on its listen address: it serves no TLS and
issues no HSTS header. For anything beyond a trusted network, terminate TLS
in front of it (nginx, Caddy, Traefik) and set HSTS at the terminator. The
console's own security headers — CSP, `nosniff`, `Referrer-Policy` — are set
by the server on every response ([Security](security.md#network-and-http-hardening)).

The login cookie is marked `Secure` and prefixed `__Host-` when the request
arrives over TLS — directly, or through a REVERSE PROXY the trust list
covers (`PROXYLLM_SERVER_TRUSTED_PROXIES`): the terminator's
`X-Forwarded-Proto: https` then marks the cookie too. Without a trusted
proxy configured, a terminated connection still issues a plain host cookie,
and the terminator is the only thing standing between that cookie and the
network — it must not be reachable over plain HTTP itself.

The shipped `docker/compose.yaml` runs the container as root (commented:
the host UID cannot be matched on every host, and Docker Desktop file
sharing gives the UID no meaning). To run it unprivileged instead: set
`user: "65532:65532"` and `chown -R 65532:65532` the volume directory. The
image itself declares a non-root default user when run WITHOUT the
override.

## Reverse proxy

The console's CSRF layer compares a mutating request's `Origin` header
against the origin the server reconstructs from the connection — and
behind a proxy that connection is the proxy's, not the browser's. Two
things must therefore hold, or every console interaction fails with
`403 origin mismatch`:

1. **The proxy must preserve the public Host** (`proxy_set_header Host
   $host;` in nginx; Caddy and Traefik do it by default). Otherwise the
   server reconstructs `http://127.0.0.1:8080`-style origins that no
   browser ever sends.
2. **For HTTPS specifically**, the proxy must forward the scheme it
   terminated (`proxy_set_header X-Forwarded-Proto $scheme;` in nginx —
   Caddy and Traefik set `X-Forwarded-Proto` automatically), and PROxyLLM
   must be told to trust it: forwarded headers are only honored when the
   immediate peer is a configured trusted proxy (ADR-019). Nothing is
   trusted by default — a client that reaches the server directly must
   not spoof its way past the check.

```nginx
# nginx, HTTPS in front, plain HTTP to PROxyLLM on 127.0.0.1:8080
server {
    listen 443 ssl;
    server_name proxyllm.example.com;
    # … certificate setup …
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

```bash
# tell PROxyLLM which peers may set the forwarded headers —
# the narrowest CIDR that covers your proxy
PROXYLLM_SERVER_TRUSTED_PROXIES=127.0.0.1  # same host: the proxy itself
PROXYLLM_SERVER_TRUSTED_PROXIES=10.0.0.0/24  # the proxy's subnet
```

The same list can be set from the config file as
`server.trusted_proxies` (an array). An invalid entry fails startup
loudly. Keep the list as narrow as the real topology: every address in it
can redefine what the console considers its own origin.

A console served over plain HTTP (no terminator, or an HTTP-only proxy
in front) needs only point 1 — with the Host preserved, the reconstructed
origin already matches the browser's `http` Origin and no trust is
required. That is still a cookie without `Secure` on the wire; see the
TLS section above for what that means.

## Resource sizing

The budgets the benchmarks measure against:

| Budget | Ceiling |
|---|---|
| Proxy-added latency, p99 | 10 ms |
| Streaming first-byte overhead | 15 ms |
| Memory at 100 concurrent streams | 128 MB |

They are measured over the fully assembled stack — authentication, API,
router, executor, and an upstream over real HTTP — with a raw HTTP client,
so the number is the proxy's own overhead and not an SDK's or a network's.
The release gate hard-asserts the two timing ceilings; the memory figure is
reported by the concurrency benchmark as the process's `MemStats.Sys`, the
same metric the release job compares against. These are benchmark contracts.

**One honest caveat on the 10 ms ceiling.** It is the one number a shared,
loaded container cannot calibrate. Re-measured on such a machine, the same
code that measures 2.6-5.9 ms on the release runner reads
**16.98 ms** best-of-five batches (individual batches 17.0, 19.6, 26.3, 17.4
and 25.9 ms), while the first-byte budget stays far under its ceiling at
6.3 µs. That is the host's scheduling noise, not a property of the proxy —
the p99 is hostage to a handful of stalls, and the measurement takes the
best of several batches to isolate the proxy's own cost. Recalibrating the
ceiling needs a pass on a quiet runner; until then the release gate is where
it bites, and the main-branch benchmark job runs in report mode
([performance](development.md#performance)).

### The request log at scale

The log grows with traffic, and the Logs page polls it while open, so its
cost is worth knowing rather than assuming. Measured against 200,000 rows
with the indexes the schema ships:

| Read | Plan | Time |
|---|---|---|
| The unfiltered first page (what the poll runs) | index walk, stops at the limit | 0.02 ms |
| The live-tail cursor feed | primary-key seek | — |
| Filtered by model | index seek, then a sort of every match | 7 ms |
| Filtered by provider and status | index seek, then a sort of every match | 16 ms |

The plan column is the part that carries: the same measurement on a shared
container lands several times higher in absolute terms while the plans are
identical, because the cost is dominated by the host rather than by the
shape.

The single-column filter indexes do not provide the requested order, so a
filtered page sorts its whole match set before taking one page. That is not
worth another index today: the query the page actually repeats is the
unfiltered one, and every index added is write amplification on the hot
insert path of every proxied request. The trigger to revisit is a filtered
page becoming a repeated read rather than an interactive one, or a log well
past this size — the fix is a composite `(filter column, ts)` index, and
the measurement above is what should justify it.

### Starting values by request volume

These are rough starting points for choosing a host, not measurements;
exact measurements follow later. Scale from the load you
expect, keep an eye on free RAM and PostgreSQL growth, and measure before a
capacity decision.

| Load | vCPU | RAM | PostgreSQL disk | Notes |
|---|---|---|---|---|
| Single user, up to a few hundred requests/day | 1 | 1 GB | 5 GB | Proxy, PostgreSQL and the optional Redis cache fit on one small host |
| Small team, up to a few thousand requests/day | 2 | 2–4 GB | 10–20 GB | Raise `REDIS_MAXMEMORY` only if web-tool traffic fills the cache |
| Busy team, many concurrent streams or frequent web-tool use | 4+ | 8 GB+ | 50 GB+ | Size the database for the retention window; measure concurrency and log growth |

The proxy's own measured budget is 128 MB at 100 concurrent streams; the
PostgreSQL and Redis rows are operating choices, not calibrated numbers. The
database is the part that grows — request logs, payloads and usage live there
— so size `pgdata/` for the retention window ([Logs](operating.md#logs)).
Redis holds cached web-tool results only; `REDIS_MAXMEMORY` (default `64mb`)
bounds that cache and an operator can raise it in `docker/.env`.

## Backup and restore

The durable state is the PostgreSQL database and the data directory's
envelope master key (`data/master.key`, plus any uploaded logos under
`data/logos/`). A restore needs both: the database without the key cannot
read its own encrypted rows, and the key alone opens nothing. Redis holds
cached data only and is not backed up.

[`scripts/backup.sh`](../scripts/backup.sh) dumps the database with
`pg_dump --format=custom`. It reads `DATABASE_URL`; its optional argument is
the output file, or an existing directory to write a timestamped
`proxyllm-<UTC timestamp>.dump` into. With no argument it writes
`./backups/proxyllm-<UTC timestamp>.dump`. The script creates the target
directory, refuses an empty snapshot, and prints its path:

```bash
DATABASE_URL=postgres://proxyllm:…@127.0.0.1:5432/proxyllm \
  bash scripts/backup.sh /var/backups/proxyllm
# /var/backups/proxyllm/proxyllm-20261215T120000Z.dump
```

Copy `data/master.key` beside the dump. The key is immutable in this
release, so the order does not matter, but a dump without it is unreadable.
Restore into an empty database and start the proxy against it with the same
key file:

```bash
createdb --maintenance-db="$DATABASE_URL" proxyllm_restore
pg_restore --no-owner --no-privileges \
  --dbname=postgres://…/proxyllm_restore snapshot.dump
DATABASE_URL=postgres://…/proxyllm_restore ./proxyllm
```

`pg_dump`, `pg_restore` and `psql` must be the server's major version
(PostgreSQL 18) — an older `pg_dump` refuses a newer server. `make
test-backup` runs the whole round trip against `DATABASE_URL`: a temporary
database with a known row, the dump, a fresh empty database, the restore and
a read-back. The CI `installer` job installs the PostgreSQL 18 client and
runs it.

## Operations

- **Logs** are structured JSON to stdout, at the level and in the format
  [configuration](configuration.md#environment-variables) sets.
- **Retention.** Request logs, payloads and usage live in PostgreSQL; size
  the database for the retention window you configure
  ([Logs](operating.md#logs)).
- **Backup** is the PostgreSQL database *and* the data directory with the
  master key; dump the database with `scripts/backup.sh` and copy
  `data/master.key` beside it ([Backup and restore](#backup-and-restore)).
  The database without the key cannot read its own encrypted rows. Redis is
  a cache and is not backed up.
- **Upgrades** are a tag change: set `PROXYLLM_TAG` (or unpack the new
  archive), restart, and migrations run on open. The stack's
  `pull_policy: always` fetches the new tag on the next start. The master
  key must still be the same file — without it the encrypted rows cannot be
  opened.
