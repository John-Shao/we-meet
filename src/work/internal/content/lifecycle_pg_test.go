package content

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/testpg"
)

func newLifecycleDB(t *testing.T) (context.Context, *pgx.Conn, string) {
	t.Helper()
	if os.Getenv("WORK_TEST_PG_URL") == "" {
		t.Skip("WORK_TEST_PG_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, testpg.AdminURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	if err := testpg.EnsureFixtures(ctx, admin); err != nil {
		t.Fatal(err)
	}
	dbName, err := testpg.CreateBaselineDB(ctx, admin, "work_content_lifecycle_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testpg.DropDatabase(context.Background(), admin, dbName) })
	dbAdmin, err := pgx.Connect(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbAdmin.Close(context.Background()) })
	return ctx, dbAdmin, dbName
}

func TestContentLifecycleShredClaimLeaseAndCompletion(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_lifecycle"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x31}, 32), t.TempDir(), 2)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, orgID, []byte("lifecycle content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, status, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4, 'active', now() - interval '1 hour')`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	var keyVersion int
	var hasExpiry bool
	if err := admin.QueryRow(ctx, `SELECT key_version, expires_at IS NOT NULL FROM work.content_object WHERE org_id=$1`, orgID).
		Scan(&keyVersion, &hasExpiry); err != nil {
		t.Fatal(err)
	}
	if keyVersion != 2 || !hasExpiry {
		t.Fatalf("registered object version=%d expiry=%v, want 2/true", keyVersion, hasExpiry)
	}

	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-lifecycle-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	claims, err := ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 0 {
		t.Fatalf("live-holder claims = %#v, %v", claims, err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, orgID, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	claims, err = ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("due claims = %#v, %v", claims, err)
	}
	claim := claims[0]
	if claim.Fence != 1 || claim.KeyVersion != 2 {
		t.Fatalf("claim = %#v", claim)
	}
	if renewed, err := RenewShredLease(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence, 30); err != nil || !renewed {
		t.Fatalf("renew = %v, %v", renewed, err)
	}
	if _, err := CompleteShred(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence+1); err == nil {
		t.Fatal("stale fence completed the shred")
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence); err != nil || outcome != "completed" {
		t.Fatalf("complete = %q, %v", outcome, err)
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence); err != nil || outcome != "idempotent" {
		t.Fatalf("complete replay = %q, %v", outcome, err)
	}
	claims, err = ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 0 {
		t.Fatalf("claims after completion = %#v, %v", claims, err)
	}
	var state string
	var outboxKind string
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1`, orgID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, `SELECT payload->>'kind' FROM work.outbox WHERE org_id=$1`, orgID).Scan(&outboxKind); err != nil {
		t.Fatal(err)
	}
	if state != "shredded" || outboxKind != "content_shred_lifecycle" {
		t.Fatalf("state=%s outbox=%s", state, outboxKind)
	}
	legacyRef, err := store.Put(ctx, orgID, []byte("legacy delivered content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4, now() - interval '1 hour')`,
		orgID, legacyRef.ContentRef, legacyRef.Hash, legacyRef.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, orgID, legacyRef.ContentRef); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.outbox (org_id, aggregate_type, aggregate_id, event_id, payload, delivered_at)
VALUES ($1, 'content', gen_random_uuid(), gen_random_uuid(),
        jsonb_build_object('kind', 'content_shred', 'content_refs', jsonb_build_array($2::text)), now())`,
		orgID, legacyRef.ContentRef); err != nil {
		t.Fatal(err)
	}
	claims, err = ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("delivered legacy event suppressed lifecycle claim: %#v, %v", claims, err)
	}
	if _, err := admin.Exec(ctx, `SELECT set_config('app.org_id', $1, false)`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.content_reference (ref_id, org_id, kind, logical_slot, object_version, content_ref, content_hash, bytes, writer_kind)
VALUES (gen_random_uuid(), $1, 'input', 'resurrect', 'v2', $2, $3, $4, 'control_plane')`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err == nil {
		t.Fatal("shredded object was resurrected")
	}
}

func TestContentLifecycleRejectsMissingAndForeignOrgContext(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	for _, orgID := range []string{"org_a", "org_b"} {
		if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
			t.Fatal(err)
		}
	}
	worker, err := pgx.Connect(ctx, testpg.WorkerURL(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close(context.Background())
	if _, err := worker.Exec(ctx, `SELECT work.claim_content_shred('org_a', 'test', 1, 30)`); err == nil {
		t.Fatal("unset org context was accepted")
	}
	if _, err := worker.Exec(ctx, `SELECT set_config('app.org_id', 'org_a', false)`); err != nil {
		t.Fatal(err)
	}
	_, err = worker.Exec(ctx, `SELECT work.claim_content_shred('org_b', 'test', 1, 30)`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("foreign org error = %v", err)
	}
	crossOrgRef := "content://work/org_b/cccccccccccccccccccccccccccccccc?v=1"
	_, err = admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), 'org_a', 'sub_a', $1, $2, 1)`,
		crossOrgRef, "sha256:"+strings.Repeat("c", 64))
	if !errors.As(err, &pgErr) || pgErr.Message != "content_ref_org_mismatch" {
		t.Fatalf("cross-org ref error = %v", err)
	}
}

func TestContentLifecycleReclaimsDeadLetteredShred(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_dead_letter"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x32}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, orgID, []byte("dead letter content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4, now() - interval '1 hour')`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, orgID, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-lifecycle-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	claims, err := ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("first claims = %#v, %v", claims, err)
	}
	first := claims[0]
	if _, err := admin.Exec(ctx, `
UPDATE work.outbox SET dead_lettered_at=now()
WHERE payload->>'kind'='content_shred_lifecycle' AND payload->>'registry_id'=$1`, first.RegistryID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.content_object SET lease_until=now()-interval '1 second' WHERE id=$1`, first.RegistryID); err != nil {
		t.Fatal(err)
	}
	claims, err = ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("reclaim claims = %#v, %v", claims, err)
	}
	second := claims[0]
	if second.Fence != first.Fence+1 || second.LeaseID == first.LeaseID {
		t.Fatalf("reclaim claim = %#v, first %#v", second, first)
	}
	if _, err := CompleteShred(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence); err == nil {
		t.Fatal("stale lease completed the reclaimed shred")
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, second.RegistryID, second.LeaseID, second.Fence); err != nil || outcome != "completed" {
		t.Fatalf("reclaimed complete = %q, %v", outcome, err)
	}
}

func TestContentLifecycleClaimRechecksHoldersAfterRegistryLock(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_claim_race"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x33}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, orgID, []byte("claim race content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4, now() - interval '1 hour')`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, orgID, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-lifecycle-race")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	observer, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close(ctx)
	locker, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close(ctx)
	if _, err := admin.Exec(ctx, `
ALTER FUNCTION work.content_object_has_live_holder(text, text)
  RENAME TO content_object_has_live_holder_unpaused;
CREATE FUNCTION work.content_object_has_live_holder(p_org_id text, p_object_id text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  held boolean;
BEGIN
  held := work.content_object_has_live_holder_unpaused(p_org_id, p_object_id);
  PERFORM pg_advisory_xact_lock(824631);
  RETURN held;
END;
$$;
REVOKE ALL ON FUNCTION work.content_object_has_live_holder(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION work.content_object_has_live_holder(text, text) TO work_owner;`); err != nil {
		t.Fatal(err)
	}
	pauseLock, err := locker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pauseLock.Rollback(context.Background()) }()
	if _, err := pauseLock.Exec(ctx, `SELECT pg_advisory_xact_lock(824631)`); err != nil {
		t.Fatal(err)
	}

	holder, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = holder.Rollback(context.Background())
		}
	}()
	if _, err := holder.Exec(ctx, `SELECT set_config('app.org_id', $1, false)`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `
INSERT INTO work.content_reference (ref_id, org_id, kind, logical_slot, object_version, content_ref, content_hash, bytes, writer_kind)
VALUES (gen_random_uuid(), $1, 'input', 'claim-race', 'v1', $2, $3, $4, 'control_plane')`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}

	type claimResult struct {
		claims []ShredClaim
		err    error
	}
	resultCh := make(chan claimResult, 1)
	go func() {
		claims, err := ClaimShreds(ctx, pool, orgID, "race", 10, 30)
		resultCh <- claimResult{claims: claims, err: err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case result := <-resultCh:
			t.Fatalf("claim finished before the holder committed: %#v, %v", result.claims, result.err)
		default:
		}
		var blocked bool
		if err := observer.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM pg_stat_activity
  WHERE datname = current_database()
    AND pid <> pg_backend_pid()
    AND query LIKE '%claim_content_shred%'
    AND wait_event_type = 'Lock'
)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("claim did not pause inside the holder check")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committed = true
	if err := pauseLock.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}

	select {
	case result := <-resultCh:
		if result.err != nil || len(result.claims) != 0 {
			t.Fatalf("claim after holder commit = %#v, %v", result.claims, result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("claim did not finish after the holder committed")
	}
	var state string
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND object_id=work.content_ref_object_id($2)`,
		orgID, ref.ContentRef).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "active" {
		t.Fatalf("registry state = %s, want active with the new holder retained", state)
	}
}

func TestContentLifecycleRejectsMalformedQuerySuffixes(t *testing.T) {
	ctx, admin, _ := newLifecycleDB(t)
	const orgID = "org_query_suffix"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"?junk?v=1", "?v=1?x=2", "?v=1&x=2", "?v=0"} {
		ref := "content://work/" + orgID + "/" + strings.Repeat("a", 32) + suffix
		_, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, 1)`,
			orgID, ref, "sha256:"+strings.Repeat("a", 64))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "22023" || pgErr.Message != "invalid_content_key_version" {
			t.Fatalf("suffix %q error = %v, want invalid_content_key_version", suffix, err)
		}
	}
}

func TestContentLifecycleNullExpiryIsNeverClaimed(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org/no expiry"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	ref := "content://work/org%2Fno%20expiry/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb?v=1"
	if _, err := admin.Exec(ctx, `SELECT set_config('app.org_id', $1, false)`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.content_reference (ref_id, org_id, kind, logical_slot, object_version, content_ref, content_hash, bytes, writer_kind)
VALUES (gen_random_uuid(), $1, 'input', 'no-expiry', 'v1', $2, $3, 1, 'control_plane')`,
		orgID, ref, "sha256:"+strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.content_reference SET tombstoned_at=now() WHERE org_id=$1`, orgID); err != nil {
		t.Fatal(err)
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-lifecycle-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	claims, err := ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 0 {
		t.Fatalf("null-expiry claims = %#v, %v", claims, err)
	}
}
