package relay_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/we-meet/work/internal/content"
	"github.com/we-meet/work/internal/testpg"
)

func TestRelayShredsLifecycleObjectAndCompletesRegistry(t *testing.T) {
	pool, dbName := newRelayDB(t)
	seedRun(t, dbName)
	ctx := context.Background()
	store, err := content.NewLocal(bytes.Repeat([]byte{0x41}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, relayOrg, []byte("lifecycle relay body"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4, now() - interval '1 hour')`,
		relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, relayOrg, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	claims, err := content.ClaimShreds(ctx, pool, relayOrg, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claims = %#v, %v", claims, err)
	}
	service := newRelay(t, pool, &fakeDispatcher{}, store)
	if n, err := service.Once(ctx); err != nil || n != 1 {
		t.Fatalf("relay once = %d, %v", n, err)
	}
	if _, err := store.Get(ctx, relayOrg, ref.ContentRef); err == nil {
		t.Fatal("lifecycle object remains readable after relay")
	}
	var state string
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND object_id=$2`,
		relayOrg, claims[0].ObjectID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "shredded" {
		t.Fatalf("registry state = %s, want shredded", state)
	}
	assertDelivered(t, dbName, queryLifecycleEventID(t, dbName, claims[0].RegistryID))
	if n, err := service.Once(ctx); err != nil || n != 0 {
		t.Fatalf("second relay once = %d, %v", n, err)
	}
}

type deleteThenFailStore struct {
	store content.Store
}

func (s deleteThenFailStore) Put(ctx context.Context, orgID string, plaintext []byte) (content.Ref, error) {
	return s.store.Put(ctx, orgID, plaintext)
}

func (s deleteThenFailStore) Get(ctx context.Context, orgID, contentRef string) ([]byte, error) {
	return s.store.Get(ctx, orgID, contentRef)
}

func (s deleteThenFailStore) Delete(ctx context.Context, orgID, contentRef string) error {
	_ = s.store.Delete(ctx, orgID, contentRef)
	return errors.New("injected failure after delete")
}

func TestRelayLifecycleCrashWindowsAreIdempotent(t *testing.T) {
	for _, phase := range []string{"after_delete", "after_complete"} {
		t.Run(phase, func(t *testing.T) {
			pool, dbName := newRelayDB(t)
			seedRun(t, dbName)
			ctx := context.Background()
			store, err := content.NewLocal(bytes.Repeat([]byte{0x42}, 32), t.TempDir(), 1)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := store.Put(ctx, relayOrg, []byte("crash window content"))
			if err != nil {
				t.Fatal(err)
			}
			admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
			if err != nil {
				t.Fatal(err)
			}
			defer admin.Close(ctx)
			if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4, now() - interval '1 hour')`,
				relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, relayOrg, ref.ContentRef); err != nil {
				t.Fatal(err)
			}
			var state string
			var delivered bool
			var attempts int
			claims, err := content.ClaimShreds(ctx, pool, relayOrg, "test", 10, 30)
			if err != nil || len(claims) != 1 {
				t.Fatalf("claims = %#v, %v", claims, err)
			}
			if phase == "after_delete" {
				service := newRelay(t, pool, &fakeDispatcher{}, deleteThenFailStore{store: store})
				if n, err := service.Once(ctx); err != nil || n != 1 {
					t.Fatalf("failing relay once = %d, %v", n, err)
				}
				if _, err := store.Get(ctx, relayOrg, ref.ContentRef); err == nil {
					t.Fatal("delete did not happen before the injected failure")
				}
				eventID := queryLifecycleEventID(t, dbName, claims[0].RegistryID)
				if err := admin.QueryRow(ctx, `SELECT delivered_at IS NOT NULL, attempts FROM work.outbox WHERE event_id=$1`, eventID).
					Scan(&delivered, &attempts); err != nil {
					t.Fatal(err)
				}
				if delivered || attempts != 1 {
					t.Fatalf("failed delete falsely acknowledged: delivered=%v attempts=%d", delivered, attempts)
				}
				if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND id=$2`,
					relayOrg, claims[0].RegistryID).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state != "shredding" {
					t.Fatalf("registry after failed delete = %s, want shredding", state)
				}
				if _, err := admin.Exec(ctx, `UPDATE work.outbox SET available_at=now() WHERE payload->>'kind'='content_shred_lifecycle'`); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := store.Delete(ctx, relayOrg, ref.ContentRef); err != nil {
					t.Fatal(err)
				}
				if _, err := content.CompleteShred(ctx, pool, relayOrg, claims[0].RegistryID, claims[0].LeaseID, claims[0].Fence); err != nil {
					t.Fatal(err)
				}
			}
			service := newRelay(t, pool, &fakeDispatcher{}, store)
			if n, err := service.Once(ctx); err != nil || n != 1 {
				t.Fatalf("recovery relay once = %d, %v", n, err)
			}
			if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND object_id=$2`,
				relayOrg, claims[0].ObjectID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != "shredded" {
				t.Fatalf("registry state after %s = %s", phase, state)
			}
			eventID := queryLifecycleEventID(t, dbName, claims[0].RegistryID)
			if err := admin.QueryRow(ctx, `SELECT delivered_at IS NOT NULL, attempts FROM work.outbox WHERE event_id=$1`, eventID).
				Scan(&delivered, &attempts); err != nil {
				t.Fatal(err)
			}
			wantAttempts := 1
			if phase == "after_delete" {
				wantAttempts = 2
			}
			if !delivered || attempts != wantAttempts {
				t.Fatalf("outbox delivered=%v attempts=%d, want true/%d", delivered, attempts, wantAttempts)
			}
		})
	}
}

func TestRelayDeliversReclaimedDeadLetteredLifecycle(t *testing.T) {
	pool, dbName := newRelayDB(t)
	seedRun(t, dbName)
	ctx := context.Background()
	store, err := content.NewLocal(bytes.Repeat([]byte{0x43}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, relayOrg, []byte("reclaimed lifecycle content"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes, expires_at)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4, now() - interval '1 hour')`,
		relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.input_object SET deleted_at=now() WHERE org_id=$1 AND content_ref=$2`, relayOrg, ref.ContentRef); err != nil {
		t.Fatal(err)
	}
	claims, err := content.ClaimShreds(ctx, pool, relayOrg, "test", 10, 30)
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
	claims, err = content.ClaimShreds(ctx, pool, relayOrg, "test", 10, 30)
	if err != nil || len(claims) != 1 {
		t.Fatalf("reclaim claims = %#v, %v", claims, err)
	}
	second := claims[0]
	if second.Fence != first.Fence+1 || second.LeaseID == first.LeaseID {
		t.Fatalf("reclaim claim = %#v, first %#v", second, first)
	}
	service := newRelay(t, pool, &fakeDispatcher{}, store)
	if n, err := service.Once(ctx); err != nil || n != 1 {
		t.Fatalf("reclaimed relay once = %d, %v", n, err)
	}
	if _, err := store.Get(ctx, relayOrg, ref.ContentRef); err == nil {
		t.Fatal("reclaimed lifecycle object remains readable")
	}
	var state string
	if err := admin.QueryRow(ctx, `SELECT state FROM work.content_object WHERE org_id=$1 AND object_id=$2`,
		relayOrg, second.ObjectID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "shredded" {
		t.Fatalf("reclaimed registry state = %s, want shredded", state)
	}
	var oldDead, replacementDelivered, independentAggregate bool
	if err := admin.QueryRow(ctx, `
SELECT
  (SELECT dead_lettered_at IS NOT NULL AND delivered_at IS NULL FROM work.outbox
   WHERE payload->>'kind'='content_shred_lifecycle' AND (payload->>'fence')::bigint=$1),
  (SELECT delivered_at IS NOT NULL FROM work.outbox
   WHERE payload->>'kind'='content_shred_lifecycle' AND (payload->>'fence')::bigint=$2),
  EXISTS (SELECT 1 FROM work.outbox
   WHERE payload->>'kind'='content_shred_lifecycle' AND (payload->>'fence')::bigint=$2
     AND aggregate_id=event_id AND aggregate_id<>$3::uuid)`,
		first.Fence, second.Fence, first.RegistryID).Scan(&oldDead, &replacementDelivered, &independentAggregate); err != nil {
		t.Fatal(err)
	}
	if !oldDead || !replacementDelivered || !independentAggregate {
		t.Fatalf("dead=%v replacement_delivered=%v independent_aggregate=%v", oldDead, replacementDelivered, independentAggregate)
	}
	if n, err := service.Once(ctx); err != nil || n != 0 {
		t.Fatalf("second reclaimed relay once = %d, %v", n, err)
	}
}

func queryLifecycleEventID(t *testing.T, dbName, registryID string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `SELECT set_config('app.outbox_relay', 'on', false)`); err != nil {
		t.Fatal(err)
	}
	var eventID string
	if err := admin.QueryRow(ctx, `SELECT event_id::text FROM work.outbox WHERE payload->>'kind'='content_shred_lifecycle' AND payload->>'registry_id'=$1`, registryID).
		Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	return eventID
}
