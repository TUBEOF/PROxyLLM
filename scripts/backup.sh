#!/usr/bin/env bash
# Dumps the PostgreSQL database DATABASE_URL names with pg_dump in custom
# format. The optional argument is the output file, or an existing directory
# to write proxyllm-<UTC timestamp>.dump into; the default is
# ./backups/proxyllm-<UTC timestamp>.dump. Prints the snapshot's path.
set -euo pipefail

: "${DATABASE_URL:?DATABASE_URL must name the PostgreSQL database to back up}"

command -v pg_dump >/dev/null 2>&1 || {
  printf 'backup: pg_dump is not in PATH\n' >&2
  exit 1
}

stamp=$(date -u +%Y%m%dT%H%M%SZ)
target=${1:-backups/proxyllm-$stamp.dump}
if [ -d "$target" ]; then
  target="$target/proxyllm-$stamp.dump"
fi

mkdir -p "$(dirname -- "$target")"
if ! pg_dump --format=custom --file="$target" "$DATABASE_URL"; then
  rm -f -- "$target"
  printf 'backup: pg_dump failed, no snapshot written\n' >&2
  exit 1
fi
if [ ! -s "$target" ]; then
  printf 'backup: %s is empty\n' "$target" >&2
  exit 1
fi
printf '%s\n' "$target"
