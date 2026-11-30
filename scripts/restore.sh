#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf '%s\n' "$1" >&2; exit 1; }

[[ $# -eq 3 && "$1" == "--target" ]] || fail "Usage: restore.sh --target DATABASE BACKUP_BUNDLE"
[[ "$2" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]] || fail "Target must be a database name"
: "${PGHOST:?Set PGHOST explicitly}"
: "${PGPORT:?Set PGPORT explicitly}"
: "${PGUSER:?Set PGUSER explicitly}"
unset PGSERVICE PGHOSTADDR CDPATH
export PGHOST PGPORT PGUSER PGDATABASE="$2"

cd -- "$3"
working=$(mktemp -d "${TMPDIR:-/tmp}/rowan-restore.XXXXXXXX")
trap 'rm -rf -- "$working"' EXIT
trap 'exit 1' HUP INT TERM
(
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum database.dump artifacts.tar.gz snapshots.tar.gz
  else
    shasum -a 256 database.dump artifacts.tar.gz snapshots.tar.gz
  fi
) > "$working/SHA256SUMS" 2>/dev/null || fail "Could not read all backup files"
cmp -s "$working/SHA256SUMS" SHA256SUMS || fail "Backup checksum mismatch"

# Finish decoding before starting the transaction. A partial pg_restore stream
# must never reach psql and commit as if it were a complete restore.
pg_restore --no-owner --no-privileges --file="$working/restore.sql" ./database.dump 2>/dev/null ||
  fail "Could not decode the database archive"
if ! psql --no-psqlrc --no-password --quiet --set=ON_ERROR_STOP=1 --single-transaction \
  --file=- --file="$working/restore.sql" >"$working/psql.out" 2>/dev/null <<'SQL'
SET TRANSACTION ISOLATION LEVEL READ COMMITTED;
SET LOCAL search_path = pg_catalog;
-- Serialize with other restores and Rowan migrations.
SELECT pg_advisory_xact_lock(726692413001) \g /dev/null
SELECT (
  EXISTS (SELECT FROM pg_namespace
          WHERE nspname NOT IN ('public', 'information_schema') AND nspname !~ '^pg_')
  OR EXISTS (SELECT FROM pg_depend
             WHERE refclassid = 'pg_namespace'::regclass AND refobjid = to_regnamespace('public'))
  OR EXISTS (SELECT FROM pg_extension WHERE extname <> 'plpgsql')
  OR EXISTS (SELECT FROM pg_largeobject_metadata)
  OR EXISTS (SELECT FROM pg_event_trigger)
  OR EXISTS (SELECT FROM pg_publication)
  OR EXISTS (SELECT FROM pg_foreign_data_wrapper)
  OR EXISTS (SELECT FROM pg_foreign_server)
  OR EXISTS (SELECT FROM pg_default_acl)
) AS occupied \gset
\if :occupied
  \echo ROWAN_RESTORE_TARGET_OCCUPIED
  SELECT 1 / 0;
\endif
SQL
then
  if grep -Fxq ROWAN_RESTORE_TARGET_OCCUPIED "$working/psql.out"; then
    fail "Restore refused: target database is not empty"
  fi
  fail "Database restore failed. Check target access and PostgreSQL client version."
fi
printf '%s\n' "Database restored."
