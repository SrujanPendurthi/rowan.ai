package retention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

// CSVs lack source lineage for display_name and keep company IDs that can be
// retired by a merge. Revoke historical nonempty exports in affected workspaces.
const exportWorkspaces = `WITH affected AS MATERIALIZED (
	SELECT t.workspace_id FROM source_records t WHERE ` + dirtySource + `
	UNION
	SELECT c.workspace_id FROM field_citations t JOIN canonical_companies c ON c.id=t.canonical_company_id
	WHERE ` + restrictedCitation + `
	UNION
	SELECT w.id FROM source_fetch_cache t JOIN workspaces w ON w.id::text=split_part(t.cache_key, ':', 1)
	WHERE ` + restrictedCache + `
) `

const exportAuditFrom = ` FROM export_audits a JOIN affected w ON w.workspace_id=a.workspace_id
	WHERE a.artifact_revoked_at IS NULL AND a.row_count > 0`

const exportReplayFrom = ` FROM idempotency_records i JOIN affected w ON w.workspace_id=i.workspace_id
	WHERE i.state='done' AND i.response_revoked_at IS NULL AND i.response_headers->>'Content-Type'='text/csv; charset=utf-8'`

var artifactName = regexp.MustCompile(`^[0-9a-f]{64}\.csv$`)
var temporaryArtifactName = regexp.MustCompile(`^\.export-[0-9]+\.tmp$`)

func scrubExports(ctx context.Context, conn *pgx.Conn, dir string, apply bool, now time.Time, result *RestrictedResult) error {
	var err error
	result.ExportAudits, err = count(ctx, conn, exportWorkspaces+"SELECT count(*)"+exportAuditFrom)
	if err != nil {
		return err
	}
	var inspectOrphans bool
	if err := conn.QueryRow(ctx, exportWorkspaces+`SELECT EXISTS (SELECT 1 FROM affected)
		OR EXISTS (SELECT 1 FROM registry_suppressions WHERE purged_at IS NULL)`).Scan(&inspectOrphans); err != nil {
		return err
	}
	var root *os.Root
	if inspectOrphans || result.ExportAudits > 0 {
		root, err = os.OpenRoot(dir)
		if err != nil && !(errors.Is(err, fs.ErrNotExist) && (!apply || result.ExportAudits == 0)) {
			return fmt.Errorf("open Core artifact directory: %w", err)
		}
		if root != nil {
			defer root.Close()
		}
	}
	if apply {
		result.ExportAudits = 0
		if root != nil {
			result.ExportAudits, err = revokeAudits(ctx, conn, root, now)
			if err != nil {
				return err
			}
		}
		result.ExportReplays, err = batches(func() (int64, error) {
			return count(ctx, conn, exportWorkspaces+`, target AS MATERIALIZED (
				SELECT i.workspace_id, i.key`+exportReplayFrom+` ORDER BY i.workspace_id, i.key LIMIT $2
			), revoked AS (
				UPDATE idempotency_records i SET response_revoked_at=$1, status_code=410,
					response_headers='{"Content-Type":"application/json"}',
					response_body=convert_to('{"error":{"code":"export_revoked","message":"This export was revoked"}}','UTF8')
				FROM target t WHERE (i.workspace_id,i.key)=(t.workspace_id,t.key) RETURNING 1
			) SELECT count(*) FROM revoked`, now, batchSize)
		})
	} else {
		result.ExportReplays, err = count(ctx, conn, exportWorkspaces+"SELECT count(*)"+exportReplayFrom)
	}
	if err != nil {
		return err
	}
	if root != nil && inspectOrphans {
		result.OrphanExports, err = scrubOrphanExports(ctx, conn, root, apply)
	}
	return err
}

func revokeAudits(ctx context.Context, conn *pgx.Conn, root *os.Root, now time.Time) (int64, error) {
	type audit struct {
		id, ref string
		shared  bool
	}
	return batches(func() (int64, error) {
		rows, err := conn.Query(ctx, exportWorkspaces+`SELECT a.id::text, a.artifact_ref, EXISTS (
			SELECT 1 FROM export_audits other WHERE other.artifact_ref=a.artifact_ref
				AND other.artifact_revoked_at IS NULL AND (other.row_count=0 OR NOT EXISTS (
					SELECT 1 FROM affected WHERE workspace_id=other.workspace_id))
		)`+exportAuditFrom+` ORDER BY a.id LIMIT $1`, batchSize)
		if err != nil {
			return 0, err
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (audit, error) {
			var a audit
			err := row.Scan(&a.id, &a.ref, &a.shared)
			return a, err
		})
		if err != nil {
			return 0, err
		}
		ids := make([]string, 0, len(list))
		for _, a := range list {
			if !artifactName.MatchString(a.ref) || a.shared {
				return 0, errors.New("invalid or shared artifact reference in affected export audit")
			}
			ids = append(ids, a.id)
		}
		for _, a := range list {
			if _, err := removeArtifact(root, a.ref, true, true); err != nil {
				return 0, err
			}
		}
		if len(ids) == 0 {
			return 0, nil
		}
		// Keep the audit. Missing files are safe to retry after an interrupted batch.
		tag, err := conn.Exec(ctx, `UPDATE export_audits SET artifact_revoked_at=$1 WHERE id=ANY($2::uuid[])
			AND artifact_revoked_at IS NULL`, now, ids)
		return tag.RowsAffected(), err
	})
}

// Failed audit commits can leave a CSV without any workspace provenance.
// Limit cleanup to Rowan's artifact and temporary-file names in the artifact root.
func scrubOrphanExports(ctx context.Context, conn *pgx.Conn, root *os.Root, apply bool) (int64, error) {
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		entries, err := dir.ReadDir(batchSize)
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
		var candidates []string
		for _, entry := range entries {
			name := entry.Name()
			if entry.Type().IsRegular() && (artifactName.MatchString(name) || temporaryArtifactName.MatchString(name)) {
				candidates = append(candidates, name)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		rows, err := conn.Query(ctx, `SELECT name FROM unnest($1::text[]) AS files(name)
			WHERE NOT EXISTS (SELECT 1 FROM export_audits a WHERE a.artifact_ref=name)`, candidates)
		if err != nil {
			return total, err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return total, err
		}
		for _, name := range names {
			found, err := removeArtifact(root, name, apply, false)
			if err != nil {
				return total, err
			}
			if found {
				total++
			}
		}
	}
}

func removeArtifact(root *os.Root, name string, apply, audited bool) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("export artifact is not a regular file")
	}
	if artifactName.MatchString(name) {
		valid, err := validateCSV(root, name)
		if err != nil {
			return false, err
		}
		if !valid {
			if audited {
				return false, errors.New("audited export does not match its CSV reference")
			}
			return false, nil
		}
	}
	if apply {
		if err := root.Remove(name); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Content-addressed files must have both the exporter header and their expected
// digest. A similarly named file from another tool is outside the cleanup.
func validateCSV(root *os.Root, name string) (bool, error) {
	file, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer file.Close()
	const header = "canonical_company_id,display_name,fit,overall_score"
	var first [len(header) + 1]byte
	_, err = io.ReadFull(file, first[:])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(first[:], []byte(header)) || (first[len(header)] != '\n' && first[len(header)] != ',') {
		return false, nil
	}
	hash := sha256.New()
	_, _ = hash.Write(first[:])
	if _, err := io.Copy(hash, file); err != nil {
		return false, err
	}
	return fmt.Sprintf("%x.csv", hash.Sum(nil)) == name, nil
}
