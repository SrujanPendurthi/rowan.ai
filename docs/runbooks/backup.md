# Backup and restore

Use Bash, PostgreSQL 17 client tools, and either `sha256sum` or `shasum`. Set `PGHOST`, `PGPORT`, and `PGUSER` explicitly. Supply credentials through a private `PGPASSFILE` or through `PGPASSWORD` injected by your environment. Set `PGDATABASE` to the source database name for backup.

## Back up

Pause application and ingestion writes while copying the database and directories. The database dump is a consistent PostgreSQL snapshot. Pausing writes keeps the filesystem archives aligned with it.

Set `ROWAN_ARTIFACT_DIR` and `ROWAN_SNAPSHOT_DIR` to the actual data directories. Pass an existing private directory outside both of them.

```sh
scripts/backup.sh /secure/rowan/backups
```

The script prints the completed bundle path. The bundle contains a custom PostgreSQL dump, separate compressed artifact and snapshot archives, and a SHA-256 manifest covering all three. Files have mode 0600. Keep the bundle intact and store a copy in a separate protected location.

### Back up Production Compose

Use a PostgreSQL client container on the Compose network. Run this from the repository root with `PGPASSWORD` already exported and `/secure/rowan/backups` already created.

```sh
docker run --rm --network rowan-prod_default \
  -e PGHOST=db -e PGPORT=5432 -e PGUSER=rowan -e PGDATABASE=rowan -e PGPASSWORD \
  -e ROWAN_ARTIFACT_DIR=/artifacts -e ROWAN_SNAPSHOT_DIR=/snapshots \
  -v "$PWD/scripts:/ops:ro" -v /secure/rowan/backups:/backups \
  -v rowan-prod_artifacts:/artifacts:ro -v rowan-prod_snapshots:/snapshots:ro \
  postgres:17-alpine /ops/backup.sh /backups
```

Keep the database service running during backup. Stop the BFF and core and finish any operator load commands before starting the copy. The client container writes the bundle as root on the host.

## Restore

1. Create an empty target database from `template0`, owned by the restore role. Keep the application and other database writers disconnected from the target.
2. Use a trusted bundle from the intended source. Run the restore with the explicit target database name. From a container client, mount the same scripts and bundle directories and use the connection environment above.
3. Extract `artifacts.tar.gz` and `snapshots.tar.gz` into separate, empty data directories with `tar -xzf ARCHIVE -C DIRECTORY`. Make them writable by the core user (UID and GID 10001 in Compose). Use the original runtime paths so saved artifact and snapshot references still resolve.
4. Point core and BFF at the restored database and check both readiness endpoints before reopening traffic.

```sh
scripts/restore.sh --target rowan_recovery /secure/rowan/backups/ROWAN_BUNDLE
```

The script verifies all three checksums before writing to PostgreSQL. It refuses an occupied target and runs the database restore in one transaction. The restore role owns the resulting database objects. The archives require manual extraction.

## Rehearse

On an isolated PostgreSQL server, give the test operator permission to create and drop databases.

```sh
scripts/test-restore.sh
```

The script creates two scratch databases and compares their row counts and migration history. It also checks that a second restore is refused and leaves the data intact. It cleans up the scratch databases on exit.

### Recorded local baseline (2026-12-18)

Exercised locally on Mac with native PostgreSQL 17 against synthetic data (1.66M registry rows — 1.4M Sunbiz, 160k DBPR, 100k SAM — and 139k signals, 3.8 GB database; production hardware and real Florida files will differ):

- `scripts/test-restore.sh` passed.
- Full-size backup took 12 s (241 MB bundle); restore into an empty database took 73 s.
- Row counts and content hashes of every table, all indexes, and all constraints matched.
- Repeat this verification on the deployed server.
