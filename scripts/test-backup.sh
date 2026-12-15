#!/usr/bin/env bash
# End-to-end test for scripts/backup.sh: a temporary database with a known
# config row is dumped, restored into a fresh empty database and read back;
# the same run checks the default target, the printed path and the refusal
# without DATABASE_URL. Needs a live PostgreSQL and psql, pg_dump and
# pg_restore of its major version; no Docker. Runs in the CI "installer"
# job and via `make test-backup`.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(mktemp -d)
SUFFIX="$$_$(date +%s)"
SRC_DB="proxyllm_backup_src_$SUFFIX"
DST_DB="proxyllm_backup_dst_$SUFFIX"

: "${DATABASE_URL:?set DATABASE_URL to a PostgreSQL server this check may create databases on}"
case "$DATABASE_URL" in
  postgres://* | postgresql://*) ;;
  *) printf 'FAIL: DATABASE_URL must be a postgres:// URL\n' >&2; exit 1 ;;
esac

for tool in psql pg_dump pg_restore; do
  command -v "$tool" >/dev/null 2>&1 \
    || { printf 'FAIL: %s is not in PATH\n' "$tool" >&2; exit 1; }
done

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass() { printf 'ok: %s\n' "$*"; }

# Same server and credentials as DATABASE_URL, different database name. Both
# the local instance and the CI service take the standard URL form.
db_url() {
  local base=${DATABASE_URL%%\?*} query=
  [ "$base" = "$DATABASE_URL" ] || query="?${DATABASE_URL#*\?}"
  printf '%s/%s%s' "${base%/*}" "$1" "$query"
}

cleanup() {
  psql "$DATABASE_URL" -qAtc "DROP DATABASE IF EXISTS \"$SRC_DB\" WITH (FORCE)" >/dev/null 2>&1 || true
  psql "$DATABASE_URL" -qAtc "DROP DATABASE IF EXISTS \"$DST_DB\" WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# --- a source database with one known row ---
psql "$DATABASE_URL" -qAtc "CREATE DATABASE \"$SRC_DB\"" \
  || fail "cannot create the source database (does the role have CREATEDB?)"
psql "$(db_url "$SRC_DB")" -qAt <<'SQL' || fail "cannot seed the source database"
CREATE TABLE config (key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT INTO config (key, value) VALUES ('backup-test', 'survives-a-restore');
SQL
pass "source database seeded"

# --- the default target, created in an empty working directory ---
(cd "$WORK" && DATABASE_URL="$(db_url "$SRC_DB")" bash "$ROOT/scripts/backup.sh") \
  >"$WORK/default.out" 2>"$WORK/default.err" \
  || { cat "$WORK/default.err"; fail "backup.sh failed with its default target"; }
default=$(cat "$WORK/default.out")
case "$default" in
  backups/proxyllm-*.dump) ;;
  *) fail "backup.sh printed '$default', want backups/proxyllm-<stamp>.dump" ;;
esac
[ -d "$WORK/backups" ] || fail "backup.sh did not create the target directory"
[ -s "$WORK/$default" ] || fail "the default dump is empty"
pass "backup.sh writes its default target and prints the path"

# --- an explicit target file ---
DUMP="$WORK/proxyllm.dump"
out=$(DATABASE_URL="$(db_url "$SRC_DB")" bash "$ROOT/scripts/backup.sh" "$DUMP") \
  || fail "backup.sh failed with an explicit target"
[ -s "$DUMP" ] || fail "backup.sh wrote an empty file"
[ "$out" = "$DUMP" ] || fail "backup.sh printed '$out', want '$DUMP'"
pass "backup.sh writes the given file"

# --- restore into an empty database ---
psql "$DATABASE_URL" -qAtc "CREATE DATABASE \"$DST_DB\"" \
  || fail "cannot create the restore database"
[ -z "$(psql "$(db_url "$DST_DB")" -qAtc "SELECT to_regclass('public.config')")" ] \
  || fail "the restore database is not empty"
pg_restore --no-owner --no-privileges --dbname="$(db_url "$DST_DB")" "$DUMP" \
  || fail "pg_restore failed"
got=$(psql "$(db_url "$DST_DB")" -qAtc "SELECT value FROM config WHERE key = 'backup-test'")
[ "$got" = "survives-a-restore" ] || fail "restored row reads '$got'"
pass "pg_restore into an empty database returns the row"

# --- no DATABASE_URL: a message and a non-zero exit, no file ---
if env -u DATABASE_URL bash "$ROOT/scripts/backup.sh" "$WORK/no-env.dump" \
  >"$WORK/no-env.out" 2>"$WORK/no-env.err"; then
  fail "backup.sh succeeded without DATABASE_URL"
fi
grep -q 'DATABASE_URL' "$WORK/no-env.err" || fail "the error message does not name DATABASE_URL"
[ ! -e "$WORK/no-env.dump" ] || fail "backup.sh wrote a file without DATABASE_URL"
pass "backup.sh fails cleanly without DATABASE_URL"

printf 'backup test: OK\n'
