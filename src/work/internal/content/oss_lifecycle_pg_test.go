package content

import (
	"bytes"
	"errors"
	"testing"

	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/testpg"
)

func TestOSSLifecycleShredLeaseAckAndRecovery(t *testing.T) {
	ctx, admin, dbName := newLifecycleDB(t)
	const orgID = "org_oss_lifecycle"
	if _, err := admin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	backend, client := newOSSTestServer(t)
	store, err := NewOSS(bytes.Repeat([]byte{0x41}, 32), OSSConfig{
		Bucket: "bucket", Prefix: "work/content", Region: "cn-hangzhou", Client: client,
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	putExpiredDeleted := func(body string) Ref {
		t.Helper()
		ref, err := store.Put(ctx, orgID, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, status, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4, 'active', now() - interval '1 hour')`,
			orgID, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, orgID, ref.ContentRef); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	pool, err := workdb.OpenPool(ctx, testpg.WorkerURL(dbName), "content-oss-lifecycle-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ref := putExpiredDeleted("oss lifecycle content")
	claims, err := ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claims = %#v, %v", claims, err)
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
	backend.failDelete = true
	if err := store.Delete(ctx, orgID, ref.ContentRef); err == nil {
		t.Fatal("OSS delete failure was ignored")
	}
	var state string
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND id=$2`, orgID, claim.RegistryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "shredding" {
		t.Fatalf("state after failed delete = %s, want shredding", state)
	}
	backend.failDelete = false
	if err := store.Delete(ctx, orgID, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, orgID, ref.ContentRef); err == nil {
		t.Fatal("shredded OSS object remained readable")
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence); err != nil || outcome != "completed" {
		t.Fatalf("complete = %q, %v", outcome, err)
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, claim.RegistryID, claim.LeaseID, claim.Fence); err != nil || outcome != "idempotent" {
		t.Fatalf("complete replay = %q, %v", outcome, err)
	}

	recoveryRef := putExpiredDeleted("oss dead letter content")
	claims, err = ClaimShreds(ctx, pool, orgID, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("recovery claims = %#v, %v", claims, err)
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
		t.Fatalf("reclaimed claims = %#v, %v", claims, err)
	}
	second := claims[0]
	if second.Fence != first.Fence+1 || second.LeaseID == first.LeaseID {
		t.Fatalf("reclaim = %#v, first %#v", second, first)
	}
	if _, err := CompleteShred(ctx, pool, orgID, first.RegistryID, first.LeaseID, first.Fence); err == nil {
		t.Fatal("stale lease completed the reclaimed shred")
	}
	if err := store.Delete(ctx, orgID, recoveryRef.ContentRef); err != nil {
		t.Fatal(err)
	}
	if outcome, err := CompleteShred(ctx, pool, orgID, second.RegistryID, second.LeaseID, second.Fence); err != nil || outcome != "completed" {
		t.Fatalf("reclaimed complete = %q, %v", outcome, err)
	}

	rekeyRef, err := store.Put(ctx, orgID, []byte("oss rekey must fail closed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_a', $2, $3, $4)`, orgID, rekeyRef.ContentRef, rekeyRef.Hash, rekeyRef.Bytes); err != nil {
		t.Fatal(err)
	}
	rekeys, err := ClaimRekeys(ctx, pool, orgID, "test", 10, 30, 3)
	if err != nil || len(rekeys) != 1 {
		t.Fatalf("rekey claims = %#v, %v", rekeys, err)
	}
	if _, err := store.Rekey(ctx, orgID, rekeyRef.ContentRef, 3); !errors.Is(err, ErrOSSRekeyUnsupported) {
		t.Fatalf("rekey error = %v", err)
	}
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND id=$2`, orgID, rekeys[0].RegistryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "rekeying" {
		t.Fatalf("state after unsupported rekey = %s, want rekeying", state)
	}
	if backend.deleteCalls != 3 {
		t.Fatalf("OSS delete calls = %d, want 2 successes and 1 injected failure", backend.deleteCalls)
	}
}
