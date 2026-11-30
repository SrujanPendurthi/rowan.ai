#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf '%s\n' "$1" >&2; exit 1; }

[[ $# -eq 1 ]] || fail "Usage: backup.sh BACKUP_DIRECTORY"
: "${PGHOST:?Set PGHOST explicitly}"
: "${PGPORT:?Set PGPORT explicitly}"
: "${PGUSER:?Set PGUSER explicitly}"
: "${PGDATABASE:?Set PGDATABASE explicitly}"
: "${ROWAN_ARTIFACT_DIR:?Set ROWAN_ARTIFACT_DIR}"
: "${ROWAN_SNAPSHOT_DIR:?Set ROWAN_SNAPSHOT_DIR}"
unset PGSERVICE PGHOSTADDR CDPATH
export PGHOST PGPORT PGUSER PGDATABASE
# A libpq connection string can override the explicit connection settings.
[[ "$PGDATABASE" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]] || fail "PGDATABASE must be a database name"

[[ -d "$1" && -d "$ROWAN_ARTIFACT_DIR" && -d "$ROWAN_SNAPSHOT_DIR" ]] ||
  fail "Backup, artifact and snapshot directories must exist"
output=$(cd -- "$1" && pwd -P)
artifacts=$(cd -- "$ROWAN_ARTIFACT_DIR" && pwd -P)
snapshots=$(cd -- "$ROWAN_SNAPSHOT_DIR" && pwd -P)
if [[ "$output/" == "${artifacts%/}/"* || "$output/" == "${snapshots%/}/"* ]]; then
  fail "Backup directory must be outside the artifact and snapshot directories"
fi

working=$(mktemp -d "$output/.rowan-backup.XXXXXXXX")
trap 'rm -rf -- "$working"' EXIT
trap 'exit 1' HUP INT TERM
bundle="$output/rowan-$(date -u +%Y%m%dT%H%M%SZ)-${working##*.}"
[[ ! -e "$bundle" && ! -L "$bundle" ]] || fail "Backup bundle already exists"

pg_dump --no-password --format=custom --file="$working/database.dump.tmp" 2>/dev/null ||
  fail "Database dump failed. Check the connection, credentials and PostgreSQL client version."
mv -- "$working/database.dump.tmp" "$working/database.dump"
tar -czf "$working/artifacts.tar.gz" -C "$artifacts" . 2>/dev/null || fail "Artifact archive failed"
tar -czf "$working/snapshots.tar.gz" -C "$snapshots" . 2>/dev/null || fail "Snapshot archive failed"
(
  cd -- "$working"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum database.dump artifacts.tar.gz snapshots.tar.gz
  else
    shasum -a 256 database.dump artifacts.tar.gz snapshots.tar.gz
  fi
) > "$working/SHA256SUMS"
chmod 0600 "$working"/{database.dump,artifacts.tar.gz,snapshots.tar.gz,SHA256SUMS}
mv -- "$working" "$bundle"
trap - EXIT
printf '%s\n' "$bundle"
