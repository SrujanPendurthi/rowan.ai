package retention

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/testdb"
)

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func scalar[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var value T
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func workspace(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	return scalar[string](t, pool, "INSERT INTO workspaces(name,tier,base_tier) VALUES ('retention','solo','solo') RETURNING id::text")
}

func TestSessionsMapsLockTimeout(t *testing.T) {
	pool := testdb.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE export_audits IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	n, err := Sessions(ctx, pool, 48*time.Hour, true)
	var pgErr *pgconn.PgError
	if n != 0 || !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("count=%d err=%v, want zero deletions and SQLSTATE 55P03", n, err)
	}
	if !strings.Contains(err.Error(), "session retention lock timed out after 5s; retry off-peak") {
		t.Fatalf("missing session retention timeout guidance: %v", err)
	}
}

func TestSessionsRetainLiveAgentAndReferencedKeysAcrossBatches(t *testing.T) {
	pool := testdb.New(t)
	ws, other := workspace(t, pool), workspace(t, pool)
	user := scalar[string](t, pool, `INSERT INTO users(workspace_id,email,password_hash)
		VALUES ($1,'retention@example.com','hash') RETURNING id::text`, ws)
	otherUser := scalar[string](t, pool, `INSERT INTO users(workspace_id,email,password_hash)
		VALUES ($1,'unrelated@example.com','hash') RETURNING id::text`, other)
	exec(t, pool, `INSERT INTO api_keys(workspace_id,user_id,key_hash,label,monthly_spend_cap,kind,expires_at)
		SELECT $1,$2,decode(md5(i::text),'hex'),'expired',0,'session',now()-interval '3 days'
		FROM generate_series(1, $3::int) i`, ws, user, batchSize+1)

	key := func(label, kind, expiry, revoked, ws, user string) string {
		return scalar[string](t, pool, `INSERT INTO api_keys
			(workspace_id,user_id,key_hash,label,monthly_spend_cap,kind,expires_at,revoked_at)
			VALUES ($1,$2,convert_to($3,'UTF8'),$3,0,$4,now()+$5::text::interval,now()+NULLIF($6,'')::interval)
			RETURNING id::text`, ws, user, label, kind, expiry, revoked)
	}
	revoked := key("revoked", "session", "10 days", "-3 days", ws, user)
	recentlyRevoked := key("recently revoked", "session", "10 days", "-1 hour", ws, user)
	live := key("live", "session", "10 days", "", other, otherUser)
	key("agent", "agent", "-3 days", "-3 days", ws, user)
	ledgerKey := key("ledger", "session", "-3 days", "", ws, user)
	exportKey := key("export", "session", "-3 days", "", ws, user)
	reviewKey := key("review", "session", "-3 days", "", ws, user)
	splitKey := key("split", "session", "-3 days", "", ws, user)
	exec(t, pool, `INSERT INTO credit_reservations(workspace_id,api_key_id,idempotency_key,amount,status)
		VALUES ($1,$2,'key',1,'refunded')`, ws, ledgerKey)
	exec(t, pool, `INSERT INTO export_audits(workspace_id,user_or_key_id,row_count,requested_columns,redacted_fields,artifact_ref)
		VALUES ($1,'api_key:'||$2,0,'{}','{}','ref')`, ws, exportKey)
	company := scalar[string](t, pool, "INSERT INTO canonical_companies(workspace_id,display_name) VALUES ($1,'company') RETURNING id::text", ws)
	first := scalar[string](t, pool, `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam','first','{}','hash',now()) RETURNING id::text`, ws)
	second := scalar[string](t, pool, `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam','second','{}','hash',now()) RETURNING id::text`, ws)
	exec(t, pool, `INSERT INTO possible_match_candidates(workspace_id,canonical_company_id,source_record_id,score,match_reasons,status,resolved_by)
		VALUES ($1,$2,$3,.55,'{}','rejected','api_key:'||$4)`, ws, company, first, reviewKey)
	exec(t, pool, `INSERT INTO do_not_merge_pairs(record_a_id,record_b_id,reason,created_by)
		VALUES (LEAST($1::uuid,$2::uuid),GREATEST($1::uuid,$2::uuid),'split','api_key:'||$3)`, first, second, splitKey)

	for _, step := range []struct {
		apply       bool
		count, left int64
	}{{false, batchSize + 2, batchSize + 9}, {true, batchSize + 2, 7}, {true, 0, 7}} {
		n, err := Sessions(t.Context(), pool, 48*time.Hour, step.apply)
		left := scalar[int64](t, pool, "SELECT count(*) FROM api_keys")
		if err != nil || n != step.count || left != step.left {
			t.Fatalf("apply=%v: count=%d left=%d err=%v", step.apply, n, left, err)
		}
	}
	for _, key := range []struct {
		label, id string
		want      bool
	}{{"revoked", revoked, false}, {"recently revoked", recentlyRevoked, true}, {"live", live, true}} {
		if exists := scalar[bool](t, pool, "SELECT EXISTS (SELECT 1 FROM api_keys WHERE id=$1)", key.id); exists != key.want {
			t.Errorf("%s session exists=%v, want %v", key.label, exists, key.want)
		}
	}
}

func TestIdempotencyRetainsRunAndReservationReplayFences(t *testing.T) {
	pool := testdb.New(t)
	ws, other := workspace(t, pool), workspace(t, pool)
	exec(t, pool, `INSERT INTO idempotency_records(workspace_id,key,request_hash,state,created_at)
		VALUES ($1,'finished','hash','done',now()-interval '8 days'),
			($1,'running','hash','done',now()-interval '8 days'),
			($1,'reserved','hash','done',now()-interval '8 days'),
			($1,'pending','hash','in_progress',now()-interval '8 days'),
			($1,'recent','hash','done',now()-interval '1 hour'),
			($2,'finished','hash','done',now()-interval '8 days')`, ws, other)
	exec(t, pool, `INSERT INTO idempotency_records(workspace_id,key,request_hash,state,created_at)
		SELECT $1,'old-'||i,'hash','done',now()-interval '8 days'
		FROM generate_series(1, $2::int) i`, other, batchSize)
	exec(t, pool, `INSERT INTO enrichment_runs(workspace_id,idempotency_key,status,result)
		VALUES ($1,'finished','completed','{"companies":[]}'),($1,'running','running',NULL)`, ws)
	exec(t, pool, `INSERT INTO credit_reservations(workspace_id,idempotency_key,amount,status)
		VALUES ($1,'reserved',1,'refunded')`, ws)
	if _, err := IdempotencyRecords(t.Context(), pool, 168*time.Hour-time.Second, true); err == nil {
		t.Fatal("age below 168h accepted")
	}
	if n, err := IdempotencyRecords(t.Context(), pool, 168*time.Hour, false); err != nil || n != batchSize+1 {
		t.Fatalf("dry run: %d %v", n, err)
	}
	if n := scalar[int64](t, pool, "SELECT count(*) FROM idempotency_records"); n != batchSize+6 {
		t.Fatalf("dry run left %d records", n)
	}
	if n, err := IdempotencyRecords(t.Context(), pool, 168*time.Hour, true); err != nil || n != batchSize+1 {
		t.Fatalf("apply: %d %v", n, err)
	}
	if n := scalar[int64](t, pool, "SELECT count(*) FROM idempotency_records WHERE workspace_id=$1", ws); n != 5 {
		t.Fatalf("protected workspace left %d records", n)
	}
	if n, err := IdempotencyRecords(t.Context(), pool, 168*time.Hour, true); err != nil || n != 0 {
		t.Fatalf("repeat: %d %v", n, err)
	}
}
