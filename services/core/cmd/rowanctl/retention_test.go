package main

import (
	"bytes"
	"io"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestRetentionRejectsAmbiguousOrMissingOptions(t *testing.T) {
	for _, args := range [][]string{
		{"retention"},
		{"retention", "sessions", "--apply"},
		{"retention", "sessions", "--older-than", "0s", "--apply"},
		{"retention", "idempotency", "--older-than", "167h", "--apply"},
		{"retention", "restricted-sam", "--older-than", "48h"},
		{"retention", "restricted-sam", "--apply"},
		{"retention", "sessions", "--older-than", "24h", "unexpected"},
	} {
		if err := run(t.Context(), nil, args, io.Discard, time.Now); err == nil {
			t.Errorf("%q: expected validation error", args)
		}
	}
}

func TestRestrictedSAMCLIReportsCountsAndPolicyNote(t *testing.T) {
	pool := testdb.New(t)
	var out bytes.Buffer
	args := []string{"retention", "restricted-sam"}
	want := `{"result":{"source_records":0,"citations":0,"signals":0,"cache_entries":0,"export_audits":0},"note":"Export audits are potentially affected based on workspace. Removal awaits a policy decision."}` + "\n"
	if err := run(t.Context(), pool, args, &out, time.Now); err != nil || out.String() != want {
		t.Fatalf("%q: out=%q err=%v", args, out.String(), err)
	}
}

func TestRetentionCLIIsDryByDefault(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `WITH ws AS (
		INSERT INTO workspaces(name,tier,base_tier) VALUES ('retention','solo','solo') RETURNING id
	) INSERT INTO idempotency_records(workspace_id,key,request_hash,state,created_at)
		SELECT id,'old','hash','done',now()-interval '8 days' FROM ws`); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		flag, want string
	}{{"", "{\"apply\":false,\"result\":1}\n"}, {"--dry-run", "{\"apply\":false,\"result\":1}\n"},
		{"--apply", "{\"apply\":true,\"result\":1}\n"}, {"", "{\"apply\":false,\"result\":0}\n"}} {
		var out bytes.Buffer
		args := []string{"retention", "idempotency", "--older-than", "168h"}
		if step.flag != "" {
			args = append(args, step.flag)
		}
		if err := run(ctx, pool, args, &out, time.Now); err != nil || out.String() != step.want {
			t.Fatalf("%q: out=%q err=%v", args, out.String(), err)
		}
	}
}
