#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf '%s\n' "$1" >&2; exit 1; }

: "${PGHOST:?Set PGHOST to an isolated PostgreSQL server}"
: "${PGPORT:?Set PGPORT explicitly}"
: "${PGUSER:?Set PGUSER explicitly}"
unset PGSERVICE PGHOSTADDR CDPATH
export PGHOST PGPORT PGUSER
# Ignore the caller's database. Only generated scratch databases receive writes.
export PGDATABASE=postgres
scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
working=$(mktemp -d "${TMPDIR:-/tmp}/rowan-restore-test.XXXXXXXX")
source_db="rowan_restore_source_${working##*.}"
target_db="rowan_restore_target_${working##*.}"
source_created=false
target_created=false

sql() {
  psql --no-psqlrc --no-password --quiet --tuples-only --no-align --set=ON_ERROR_STOP=1 "$@" 2>/dev/null
}
drop_db() {
  sql --set="scratch=$1" >/dev/null <<'SQL'
DROP DATABASE :"scratch" WITH (FORCE);
SQL
}
cleanup() {
  local status=$?
  if [[ "$target_created" == true ]]; then
    drop_db "$target_db" || { printf '%s\n' "Could not drop scratch target database" >&2; status=1; }
  fi
  if [[ "$source_created" == true ]]; then
    drop_db "$source_db" || { printf '%s\n' "Could not drop scratch source database" >&2; status=1; }
  fi
  rm -rf -- "$working"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

create_db() {
  sql --set="scratch=$1" >/dev/null <<'SQL'
CREATE DATABASE :"scratch" TEMPLATE template0;
SQL
}
create_db "$source_db" || fail "Could not create scratch source database"
source_created=true
create_db "$target_db" || fail "Could not create scratch target database"
target_created=true
PGDATABASE="$source_db" sql >/dev/null <<'SQL' || fail "Could not seed scratch database"
CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
INSERT INTO schema_migrations (version) VALUES ('0001_test.sql'), ('0002_test.sql');
CREATE TABLE restore_probe (id integer PRIMARY KEY);
INSERT INTO restore_probe VALUES (1), (2), (3);
SQL

mkdir -- "$working"/{backups,artifacts,snapshots}
printf '%s\n' artifact > "$working/artifacts/example.txt"
printf '%s\n' snapshot > "$working/snapshots/example.txt"
bundle=$(PGDATABASE="$source_db" ROWAN_ARTIFACT_DIR="$working/artifacts" \
  ROWAN_SNAPSHOT_DIR="$working/snapshots" "$scripts/backup.sh" "$working/backups")
"$scripts/restore.sh" --target "$target_db" "$bundle"
summary() {
  PGDATABASE="$1" sql <<'SQL'
SELECT count(*) FROM restore_probe;
SELECT count(*) FROM schema_migrations;
SELECT version, applied_at AT TIME ZONE 'UTC' FROM schema_migrations ORDER BY version;
SQL
}
source_summary=$(summary "$source_db") || fail "Could not read scratch source"
target_summary=$(summary "$target_db") || fail "Could not read scratch target"
[[ "$source_summary" == "$target_summary" ]] || fail "Restored row counts or migration history differ"

if "$scripts/restore.sh" --target "$target_db" "$bundle" >"$working/retry.out" 2>&1; then
  fail "Restore unexpectedly accepted a non-empty target"
fi
grep -Fxq 'Restore refused: target database is not empty' "$working/retry.out" ||
  fail "Second restore failed for an unexpected reason"
[[ "$(summary "$target_db")" == "$target_summary" ]] || fail "Refused restore changed the target"
printf '%s\n' "Scratch restore and non-empty target refusal passed."
