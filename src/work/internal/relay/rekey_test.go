package relay_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/we-meet/work/internal/content"
	"github.com/we-meet/work/internal/testpg"
)

type fakeRekeyStore struct {
	content.Store
	versions map[string]int
}

func (s *fakeRekeyStore) Rekey(_ context.Context, _, contentRef string, targetVersion int) (int, error) {
	s.versions[contentRef] = targetVersion
	return targetVersion, nil
}

func newFakeRekeyStore(t *testing.T) *fakeRekeyStore {
	t.Helper()
	store, err := content.NewLocal(bytes.Repeat([]byte{0x44}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeRekeyStore{Store: store, versions: map[string]int{}}
}

func TestRelayRekeysObjectAndCompletesRegistry(t *testing.T) {
	pool, dbName := newRelayDB(t)
	seedRun(t, dbName)
	ctx := context.Background()
	store := newFakeRekeyStore(t)
	ref, err := store.Put(ctx, relayOrg, []byte("relay rekey body"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4)`,
		relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	claims, err := content.ClaimRekeys(ctx, pool, relayOrg, "test", 10, 30, 2)
	if err != nil || len(claims) != 1 {
		t.Fatalf("rekey claims = %#v, %v", claims, err)
	}
	service := newRelay(t, pool, &fakeDispatcher{}, store)
	if n, err := service.Once(ctx); err != nil || n != 1 {
		t.Fatalf("relay once = %d, %v", n, err)
	}
	if got, err := store.Get(ctx, relayOrg, ref.ContentRef); err != nil || string(got) != "relay rekey body" {
		t.Fatalf("rekeyed content = %q, %v", got, err)
	}
	var state string
	var keyVersion int
	if err := admin.QueryRow(ctx, `SELECT state, key_version FROM work.content_object WHERE org_id=$1 AND id=$2`,
		relayOrg, claims[0].RegistryID).Scan(&state, &keyVersion); err != nil {
		t.Fatal(err)
	}
	if state != "active" || keyVersion != 2 {
		var lastError string
		var delivered bool
		_ = admin.QueryRow(ctx, `SELECT coalesce(last_error_code, ''), delivered_at IS NOT NULL FROM work.outbox WHERE payload->>'kind'='content_rekey' AND payload->>'registry_id'=$1`, claims[0].RegistryID).Scan(&lastError, &delivered)
		t.Fatalf("registry = %s/%d, want active/2 (outbox error=%q delivered=%v)", state, keyVersion, lastError, delivered)
	}
	assertDelivered(t, dbName, queryRekeyEventID(t, dbName, claims[0].RegistryID))
	if n, err := service.Once(ctx); err != nil || n != 0 {
		t.Fatalf("second relay once = %d, %v", n, err)
	}
}

type rekeyThenFailStore struct {
	store content.Rekeyer
}

func (s rekeyThenFailStore) Put(ctx context.Context, orgID string, plaintext []byte) (content.Ref, error) {
	return s.store.Put(ctx, orgID, plaintext)
}

func (s rekeyThenFailStore) Get(ctx context.Context, orgID, contentRef string) ([]byte, error) {
	return s.store.Get(ctx, orgID, contentRef)
}

func (s rekeyThenFailStore) Delete(ctx context.Context, orgID, contentRef string) error {
	return s.store.Delete(ctx, orgID, contentRef)
}

func (s rekeyThenFailStore) Rekey(ctx context.Context, orgID, contentRef string, targetVersion int) (int, error) {
	version, err := s.store.Rekey(ctx, orgID, contentRef, targetVersion)
	if err != nil {
		return 0, err
	}
	return version, errors.New("injected failure after rekey")
}

func TestRelayRekeyCrashWindowsAreIdempotent(t *testing.T) {
	for _, phase := range []string{"after_rekey", "after_complete"} {
		t.Run(phase, func(t *testing.T) {
			pool, dbName := newRelayDB(t)
			seedRun(t, dbName)
			ctx := context.Background()
			store := newFakeRekeyStore(t)
			ref, err := store.Put(ctx, relayOrg, []byte("rekey crash window content"))
			if err != nil {
				t.Fatal(err)
			}
			admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
			if err != nil {
				t.Fatal(err)
			}
			defer admin.Close(ctx)
			if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4)`,
				relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
				t.Fatal(err)
			}
			claims, err := content.ClaimRekeys(ctx, pool, relayOrg, "test", 10, 30, 2)
			if err != nil || len(claims) != 1 {
				t.Fatalf("rekey claims = %#v, %v", claims, err)
			}
			claim := claims[0]
			if phase == "after_rekey" {
				service := newRelay(t, pool, &fakeDispatcher{}, rekeyThenFailStore{store: store})
				if n, err := service.Once(ctx); err != nil || n != 1 {
					t.Fatalf("failing relay once = %d, %v", n, err)
				}
				if _, err := admin.Exec(ctx, `UPDATE work.outbox SET available_at=now() WHERE payload->>'kind'='content_rekey'`); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.Rekey(ctx, relayOrg, ref.ContentRef, 2); err != nil {
					t.Fatal(err)
				}
				if _, err := content.CompleteRekey(ctx, pool, relayOrg, claim.RegistryID, claim.LeaseID, claim.Fence, 2); err != nil {
					t.Fatal(err)
				}
			}
			service := newRelay(t, pool, &fakeDispatcher{}, store)
			if n, err := service.Once(ctx); err != nil || n != 1 {
				t.Fatalf("recovery relay once = %d, %v", n, err)
			}
			var state string
			var keyVersion int
			if err := admin.QueryRow(ctx, `SELECT state, key_version FROM work.content_object WHERE org_id=$1 AND id=$2`,
				relayOrg, claim.RegistryID).Scan(&state, &keyVersion); err != nil {
				t.Fatal(err)
			}
			if state != "active" || keyVersion != 2 {
				t.Fatalf("registry after %s = %s/%d", phase, state, keyVersion)
			}
			eventID := queryRekeyEventID(t, dbName, claim.RegistryID)
			var delivered bool
			var attempts int
			if err := admin.QueryRow(ctx, `SELECT delivered_at IS NOT NULL, attempts FROM work.outbox WHERE event_id=$1`, eventID).
				Scan(&delivered, &attempts); err != nil {
				t.Fatal(err)
			}
			wantAttempts := 1
			if phase == "after_rekey" {
				wantAttempts = 2
			}
			if !delivered || attempts != wantAttempts {
				t.Fatalf("outbox delivered=%v attempts=%d, want true/%d", delivered, attempts, wantAttempts)
			}
		})
	}
}

func TestRelayDefersShredWhileRekeyInProgress(t *testing.T) {
	pool, dbName := newRelayDB(t)
	seedRun(t, dbName)
	ctx := context.Background()
	store := newFakeRekeyStore(t)
	ref, err := store.Put(ctx, relayOrg, []byte("shred during rekey content"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `
INSERT INTO work.input_object (id, org_id, subject_id, content_ref, content_hash, bytes)
VALUES (gen_random_uuid(), $1, 'sub_relay', $2, $3, $4)`,
		relayOrg, ref.ContentRef, ref.Hash, ref.Bytes); err != nil {
		t.Fatal(err)
	}
	claims, err := content.ClaimRekeys(ctx, pool, relayOrg, "test", 10, 30, 2)
	if err != nil || len(claims) != 1 {
		t.Fatalf("rekey claims = %#v, %v", claims, err)
	}
	insertOutbox(t, dbName, "aaaaaaaa-1111-4111-8111-999999999999", relayOrg, "content",
		"bbbbbbbb-1111-4111-8111-999999999999",
		`{"kind":"content_shred","content_refs":["`+ref.ContentRef+`"]}`)
	if _, err := admin.Exec(ctx, `UPDATE work.outbox SET available_at=now()+interval '1 hour' WHERE payload->>'kind'='content_rekey'`); err != nil {
		t.Fatal(err)
	}
	service := newRelay(t, pool, &fakeDispatcher{}, store)
	if n, err := service.Once(ctx); err != nil || n != 1 {
		t.Fatalf("shred-first relay once = %d, %v", n, err)
	}
	if _, err := store.Get(ctx, relayOrg, ref.ContentRef); err != nil {
		t.Fatalf("shred deleted content during rekey: %v", err)
	}
	var lastError string
	if err := admin.QueryRow(ctx, `SELECT last_error_code FROM work.outbox WHERE event_id='aaaaaaaa-1111-4111-8111-999999999999'`).Scan(&lastError); err != nil {
		t.Fatal(err)
	}
	if lastError != "content_rekey_in_progress" {
		t.Fatalf("shred error = %q, want content_rekey_in_progress", lastError)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.outbox SET available_at=now() WHERE aggregate_type='content'`); err != nil {
		t.Fatal(err)
	}
	if n, err := service.Once(ctx); err != nil || n != 2 {
		t.Fatalf("rekey-and-shred relay once = %d, %v", n, err)
	}
	if _, err := admin.Exec(ctx, `UPDATE work.outbox SET available_at=now() WHERE payload->>'kind'='content_shred'`); err != nil {
		t.Fatal(err)
	}
	if n, err := service.Once(ctx); err != nil || n > 1 {
		t.Fatalf("shred-retry relay once = %d, %v", n, err)
	}
	if _, err := store.Get(ctx, relayOrg, ref.ContentRef); err == nil {
		t.Fatal("shred did not delete content after rekey completed")
	}
}

func queryRekeyEventID(t *testing.T, dbName, registryID string) string {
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
	if err := admin.QueryRow(ctx, `SELECT event_id::text FROM work.outbox WHERE payload->>'kind'='content_rekey' AND payload->>'registry_id'=$1`, registryID).
		Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	return eventID
}
