package enrich

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestConcurrentRunsShareLookupsChargeOnce(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs := cands(1)
	p := hitProvider(cs, nil, nil)
	s := newService(pool, p)
	entered, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblock) }) }
	p.OnLookup = func(context.Context, Candidate) {
		if p.Calls.Load() == 1 {
			close(entered)
			<-unblock
		}
	}
	var first RunResult
	var firstErr error
	go func() {
		defer close(done)
		first, firstErr = s.Run(t.Context(), ws, "", "first", "", cs)
	}()
	t.Cleanup(func() {
		release()
		<-done
	})
	select {
	case <-entered:
	case <-done:
		t.Fatalf("first run exited before provider lookup: %+v, %v", first, firstErr)
	case <-time.After(10 * time.Second):
		t.Fatal("first run did not reach provider")
	}
	before := snapshot(t, pool)
	if _, err := s.Run(t.Context(), ws, "", "second", "", cs); !errors.Is(err, ErrWorkspaceBusy) {
		t.Fatalf("second run: %v, want ErrWorkspaceBusy", err)
	}
	if after := snapshot(t, pool); after != before {
		t.Fatal("busy run changed credit buckets, reservations, or ledger entries")
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM enrichment_runs WHERE idempotency_key='second'`); n != 0 {
		t.Fatalf("busy run left %d run rows", n)
	}
	release()
	<-done
	if firstErr != nil || first.Hits != 1 || first.CreditsCommitted != 1 {
		t.Fatalf("first run: %+v, %v", first, firstErr)
	}
	before = snapshot(t, pool)
	retry := mustRun(t, s, ws, "second", "", cs)
	if retry.Cached != 1 || retry.CreditsCommitted != 0 || retry.ReservationID != "" || p.Calls.Load() != 1 {
		t.Fatalf("retry: %+v, provider calls: %d", retry, p.Calls.Load())
	}
	if after := snapshot(t, pool); after != before {
		t.Fatal("cached retry changed credit buckets, reservations, or ledger entries")
	}
	assertInvariants(t, pool, ws)
}

func TestLeaseExpires(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs := cands(1)
	p := hitProvider(cs, nil, nil)
	s := newService(pool, p)
	ctx := t.Context()
	oldID, _, err := s.claimRun(ctx, ws, "abandoned", "", cs)
	if err != nil || oldID == "" {
		t.Fatalf("claim abandoned run: id=%q, err=%v", oldID, err)
	}
	if exactTTL := scalar[bool](t, pool, `SELECT l.expires_at = r.created_at + make_interval(secs => $2)
		FROM enrichment_leases l JOIN enrichment_runs r ON r.id=l.run_id WHERE l.workspace_id=$1`, ws, abandonedAfter.Seconds()); !exactTTL {
		t.Fatal("lease TTL does not match the run abandonment window")
	}
	// The injected Service clock differs from the database clock. Test expiry on the latter.
	if _, err := pool.Exec(ctx, `UPDATE enrichment_leases SET expires_at=now()-interval '1 second' WHERE workspace_id=$1`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE enrichment_runs SET created_at=now()-interval '20 minutes' WHERE id=$1`, oldID); err != nil {
		t.Fatal(err)
	}
	var newID string
	p.OnLookup = func(ctx context.Context, _ Candidate) {
		if p.Calls.Load() != 1 {
			return
		}
		newID = scalar[string](t, pool, `SELECT run_id::text FROM enrichment_leases WHERE workspace_id=$1`, ws)
		if newID == oldID {
			t.Error("new run kept the old lease owner")
		}
		recovered, err := s.Run(ctx, ws, "", "abandoned", "", cs)
		if err != nil || recovered.RunID != oldID || recovered.Status != "failed" {
			t.Errorf("recover abandoned run: %+v, %v", recovered, err)
		}
		// Simulate a late defer from the expired owner as well as recovery of its row.
		lateCtx, cancel := context.WithCancel(ctx)
		cancel()
		s.releaseLease(lateCtx, ws, oldID)
		if _, err := s.Run(ctx, ws, "", "third", "", cs); !errors.Is(err, ErrWorkspaceBusy) {
			t.Errorf("third run while new owner is active: %v, want ErrWorkspaceBusy", err)
		}
	}
	res := mustRun(t, s, ws, "new", "", cs)
	if res.RunID != newID || res.CreditsCommitted != 1 {
		t.Fatalf("takeover: %+v, lease owner=%q", res, newID)
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM enrichment_leases`); n != 0 {
		t.Fatalf("takeover left %d leases", n)
	}
	assertInvariants(t, pool, ws)
}

func TestLeaseReleasedOnFailure(t *testing.T) {
	for _, name := range []string{"provider failure", "insufficient credits", "panic", "canceled client"} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.New(t)
			ws := seedWorkspace(t, pool, ledger.Solo)
			if name != "insufficient credits" {
				fund(t, pool, ws, 10)
			}
			cs := cands(1)
			p := hitProvider(cs, nil, nil)
			s := newService(pool, p)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "provider failure":
				p.Errs = map[string]error{cs[0].Ref: errors.New("lookup failed")}
			case "panic":
				p.OnLookup = func(context.Context, Candidate) { panic("provider panic") }
			case "canceled client":
				p.OnLookup = func(context.Context, Candidate) { cancel() }
			}
			func() {
				defer func() {
					if got := recover(); (name == "panic" && got != "provider panic") || (name != "panic" && got != nil) {
						t.Errorf("unexpected panic value: %v", got)
					}
				}()
				res, err := s.Run(ctx, ws, "", "first", "", cs)
				if name == "insufficient credits" {
					if !errors.Is(err, ledger.ErrInsufficientCredits) {
						t.Fatalf("run error = %v, want insufficient credits", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if name == "provider failure" && (res.Status != "failed" || res.CreditsRefunded != 1) {
					t.Fatalf("failed run: %+v", res)
				}
				if name == "canceled client" && (ctx.Err() == nil || res.CreditsCommitted != 1) {
					t.Fatalf("canceled client's run: %+v, context error=%v", res, ctx.Err())
				}
			}()
			if n := scalar[int](t, pool, `SELECT count(*) FROM enrichment_leases`); n != 0 {
				t.Fatalf("run left %d leases", n)
			}
			assertInvariants(t, pool, ws)
		})
	}
}

func TestReplayIgnoresLease(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs := cands(1)
	p := hitProvider(cs, nil, nil)
	s := newService(pool, p)
	first := mustRun(t, s, ws, "finished", "", cs)
	holder, _, err := s.claimRun(t.Context(), ws, "holder", "", cs)
	if err != nil || holder == "" {
		t.Fatalf("claim holder: id=%q, err=%v", holder, err)
	}
	defer s.releaseLease(t.Context(), ws, holder)
	if replay := mustRun(t, s, ws, "finished", "", cs); !reflect.DeepEqual(first, replay) || p.Calls.Load() != 1 {
		t.Fatalf("replay: %+v, first: %+v, provider calls: %d", replay, first, p.Calls.Load())
	}
	if got := scalar[string](t, pool, `SELECT run_id::text FROM enrichment_leases WHERE workspace_id=$1`, ws); got != holder {
		t.Fatalf("replay changed lease owner to %q", got)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	s.releaseLease(canceled, ws, holder)
	if n := scalar[int](t, pool, `SELECT count(*) FROM enrichment_leases`); n != 0 {
		t.Fatalf("release with canceled context left %d leases", n)
	}
}

func TestOtherWorkspaceUnaffected(t *testing.T) {
	pool := testdb.New(t)
	a, b := seedWorkspace(t, pool, ledger.Solo), seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, a, 10)
	fund(t, pool, b, 10)
	cs := cands(1)
	p := hitProvider(cs, nil, nil)
	s := newService(pool, p)
	holder, _, err := s.claimRun(t.Context(), a, "same", "", cs)
	if err != nil || holder == "" {
		t.Fatalf("claim workspace A: id=%q, err=%v", holder, err)
	}
	defer s.releaseLease(t.Context(), a, holder)
	if res := mustRun(t, s, b, "same", "", cs); res.Hits != 1 || res.CreditsCommitted != 1 {
		t.Fatalf("workspace B run: %+v", res)
	}
	if got := scalar[string](t, pool, `SELECT run_id::text FROM enrichment_leases WHERE workspace_id=$1`, a); got != holder {
		t.Fatalf("workspace B changed workspace A lease owner to %q", got)
	}
	assertInvariants(t, pool, b)
}
