package content

import (
	"bytes"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/testpg"
)

func TestContentRekeyClaimLeaseCompletionAndRepairRetry(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_rekey"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x34}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, orgID, []byte("rekey content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4)`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-rekey-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	claims, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 2)
	if err != nil || len(claims) != 1 {
		t.Fatalf("first rekey claims = %#v, %v", claims, err)
	}
	first := claims[0]
	if first.KeyVersion != 1 || first.TargetKeyVersion != 2 || first.Fence != 1 {
		t.Fatalf("first claim = %#v", first)
	}
	var state string
	var keyVersion int
	if err := admin.QueryRow(ctx, `SELECT state, key_version FROM work.content_object WHERE org_id=$1 AND id=$2`,
		orgID, first.RegistryID).Scan(&state, &keyVersion); err != nil {
		t.Fatal(err)
	}
	if state != "rekeying" || keyVersion != 1 {
		t.Fatalf("registry after claim = %s/%d, want rekeying/1", state, keyVersion)
	}
	if renewed, err := RenewRekeyLease(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence, 600); err != nil || !renewed {
		t.Fatalf("renew = %v, %v", renewed, err)
	}
	if _, err := CompleteRekey(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence+1, 2); err == nil {
		t.Fatal("stale fence completed rekey")
	}
	if outcome, err := CompleteRekey(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence, 2); err != nil || outcome != "completed" {
		t.Fatalf("complete = %q, %v", outcome, err)
	}
	if outcome, err := CompleteRekey(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence, 2); err != nil || outcome != "idempotent" {
		t.Fatalf("complete replay = %q, %v", outcome, err)
	}
	if claims, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 3); err != nil || len(claims) != 0 {
		t.Fatalf("claims while prior rekey event is unacknowledged = %#v, %v", claims, err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.outbox SET delivered_at=now() WHERE payload->>'kind'='content_rekey' AND payload->>'registry_id'=$1`, first.RegistryID); err != nil {
		t.Fatal(err)
	}
	claims, err = ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 1)
	if err != nil || len(claims) != 0 {
		t.Fatalf("downgrade claims = %#v, %v", claims, err)
	}

	claims, err = ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 3)
	if err != nil || len(claims) != 1 {
		t.Fatalf("repair candidate claims = %#v, %v", claims, err)
	}
	second := claims[0]
	if _, err := admin.Exec(ctx, `
UPDATE work.outbox SET dead_lettered_at=now()
WHERE payload->>'kind'='content_rekey' AND payload->>'registry_id'=$1`, second.RegistryID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.content_object SET lease_until=now()-interval '1 second' WHERE id=$1`, second.RegistryID); err != nil {
		t.Fatal(err)
	}
	claims, err = ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 3)
	if err != nil || len(claims) != 0 {
		t.Fatalf("dead-letter reclaim claims = %#v, %v", claims, err)
	}
	if err := admin.QueryRow(ctx, `SELECT state, key_version FROM work.content_object WHERE org_id=$1 AND id=$2`,
		orgID, second.RegistryID).Scan(&state, &keyVersion); err != nil {
		t.Fatal(err)
	}
	if state != "repair_required" || keyVersion != 2 {
		t.Fatalf("registry after dead letter = %s/%d, want repair_required/2", state, keyVersion)
	}
	if retried, err := RetryRekeys(ctx, pool, orgID, "test", 10); err != nil || retried != 1 {
		t.Fatalf("retry repairs = %d, %v", retried, err)
	}
	claims, err = ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 3)
	if err != nil || len(claims) != 1 {
		t.Fatalf("post-repair claims = %#v, %v", claims, err)
	}
	third := claims[0]
	if third.Fence != second.Fence+1 || third.LeaseID == second.LeaseID {
		t.Fatalf("post-repair claim = %#v, previous %#v", third, second)
	}
}

func TestContentRekeyWaitsForPendingShred(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_rekey_shred"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x35}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, orgID, []byte("pending shred content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4)`,
		orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.outbox (org_id, aggregate_type, aggregate_id, event_id, payload)
VALUES ($1, 'content', gen_random_uuid(), gen_random_uuid(),
        jsonb_build_object('kind', 'content_shred', 'content_refs', jsonb_build_array($2::text)))`,
		orgID, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-rekey-shred-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if claims, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 2); err != nil || len(claims) != 0 {
		t.Fatalf("claims with pending shred = %#v, %v", claims, err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.outbox SET delivered_at=now() WHERE payload->>'kind'='content_shred'`); err != nil {
		t.Fatal(err)
	}
	if claims, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 2); err != nil || len(claims) != 1 {
		t.Fatalf("claims after shred delivery = %#v, %v", claims, err)
	}
}

func TestContentRekeyLimitBoundsRepairTransitions(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_rekey_repair_limit"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x36}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"repair limit one", "repair limit two"} {
		ref, err := store.Put(ctx, orgID, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4)`,
			orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-rekey-repair-limit-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	claims, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 2)
	if err != nil || len(claims) != 2 {
		t.Fatalf("initial claims = %#v, %v", claims, err)
	}
	for _, claim := range claims {
		if _, err := admin.Exec(ctx, `
UPDATE work.outbox SET dead_lettered_at=now()
WHERE payload->>'kind'='content_rekey' AND payload->>'registry_id'=$1`, claim.RegistryID); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `UPDATE work.content_object SET lease_until=now()-interval '1 second' WHERE id=$1`, claim.RegistryID); err != nil {
			t.Fatal(err)
		}
	}
	if claims, err := ClaimRekeys(ctx, pool, orgID, "test", 1, 30, 2); err != nil || len(claims) != 0 {
		t.Fatalf("limited repair claims = %#v, %v", claims, err)
	}
	var repair, rekeying int
	if err := admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state='repair_required'), count(*) FILTER (WHERE state='rekeying') FROM work.content_object WHERE org_id=$1`, orgID).
		Scan(&repair, &rekeying); err != nil {
		t.Fatal(err)
	}
	if repair != 1 || rekeying != 1 {
		t.Fatalf("after limited pass repair=%d rekeying=%d, want 1/1", repair, rekeying)
	}
	if _, err := ClaimRekeys(ctx, pool, orgID, "test", 1, 30, 2); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state='repair_required'), count(*) FILTER (WHERE state='rekeying') FROM work.content_object WHERE org_id=$1`, orgID).
		Scan(&repair, &rekeying); err != nil {
		t.Fatal(err)
	}
	if repair != 2 || rekeying != 0 {
		t.Fatalf("after second pass repair=%d rekeying=%d, want 2/0", repair, rekeying)
	}
}

func TestContentRekeyRejectsMissingAndForeignOrgContext(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	for _, orgID := range []string{"org_rekey_a", "org_rekey_b"} {
		if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
			t.Fatal(err)
		}
	}
	worker, err := testpg.Open(ctx, testpg.WorkerURL(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close(ctx)
	if _, err := worker.Exec(ctx, `SELECT work.claim_content_rekey('org_rekey_a', 'test', 1, 30, 2)`); err == nil {
		t.Fatal("unset org context was accepted")
	}
	if _, err := worker.Exec(ctx, `SELECT set_config('app.org_id', 'org_rekey_a', false)`); err != nil {
		t.Fatal(err)
	}
	_, err = worker.Exec(ctx, `SELECT work.claim_content_rekey('org_rekey_b', 'test', 1, 30, 2)`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("foreign org error = %v", err)
	}
}
