package content

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/we-meet/work/internal/testpg"
)

func TestContentReconcileSQLRunsReadOnlyAsWorker(t *testing.T) {
	if os.Getenv("WORK_TEST_PG_URL") == "" {
		t.Skip("WORK_TEST_PG_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, testpg.AdminURL())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if err := testpg.EnsureFixtures(ctx, admin); err != nil {
		t.Fatal(err)
	}
	dbName, err := testpg.CreateBaselineDB(ctx, admin, "work_content_reconcile_test")
	if err != nil {
		t.Fatal(err)
	}
	defer testpg.DropDatabase(context.Background(), admin, dbName)
	dbAdmin, err := pgx.Connect(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer dbAdmin.Close(context.Background())

	const orgID = "org_content_reconcile"
	if _, err := dbAdmin.Exec(ctx, `
		INSERT INTO work.org (id, status, home_region)
		VALUES ($1, 'active', 'cn-north')`, orgID); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocal(bytes.Repeat([]byte{0x5b}, 32), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	liveRef, err := store.Put(ctx, orgID, []byte("live object"))
	if err != nil {
		t.Fatal(err)
	}
	orphanRef, err := store.Put(ctx, orgID, []byte("orphan object"))
	if err != nil {
		t.Fatal(err)
	}
	orphanID, _, err := parseRef(orgID, orphanRef.ContentRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.directory, orgHash(orgID), orphanID+".enc.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"input:one", "artifact:two"} {
		if _, err := dbAdmin.Exec(ctx, `
			INSERT INTO work.content_reference
			  (ref_id, org_id, kind, logical_slot, object_version, content_ref,
			   content_hash, bytes, writer_kind)
			VALUES (gen_random_uuid(), $1, 'input', $2, 'v1', $3, $4, $5, 'control_plane')`,
			orgID, slot, liveRef.ContentRef, liveRef.Hash, liveRef.Bytes); err != nil {
			t.Fatal(err)
		}
	}

	worker, err := pgx.Connect(ctx, testpg.WorkerURL(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close(context.Background())
	body, err := os.ReadFile(filepath.Join("..", "..", "scripts", "content-reconcile.sql"))
	if err != nil {
		t.Fatal(err)
	}
	quotedOrg := "'" + strings.ReplaceAll(orgID, "'", "''") + "'"
	script := strings.ReplaceAll(string(body), ":'org'", quotedOrg)
	script = strings.ReplaceAll(script, ":'grace_minutes'", "15")
	script = strings.ReplaceAll(script, ":grace_minutes", "15")
	var statements []string
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		statements = append(statements, line)
	}
	var beforeRefs, beforeOutbox int
	if err := dbAdmin.QueryRow(ctx, `SELECT count(*) FROM work.content_reference WHERE org_id=$1`, orgID).Scan(&beforeRefs); err != nil {
		t.Fatal(err)
	}
	if err := dbAdmin.QueryRow(ctx, `SELECT count(*) FROM work.outbox`).Scan(&beforeOutbox); err != nil {
		t.Fatal(err)
	}
	for _, statement := range strings.Split(strings.Join(statements, "\n"), ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := worker.Exec(ctx, statement); err != nil {
			t.Fatalf("execute reconciliation statement: %v\n%s", err, statement)
		}
	}
	var refs, refIDs, shared int
	if err := worker.QueryRow(ctx, `SELECT count(*), count(DISTINCT x) FROM (SELECT work.list_content_refs($1) AS x) refs`, orgID).Scan(&refs, &refIDs); err != nil {
		t.Fatal(err)
	}
	if err := worker.QueryRow(ctx, `SELECT count(*) FROM (SELECT x FROM (SELECT work.list_content_refs($1) AS x) refs GROUP BY x HAVING count(*) > 1) s`, orgID).Scan(&shared); err != nil {
		t.Fatal(err)
	}
	if refs != 2 || refIDs != 1 || shared != 1 {
		t.Fatalf("reference readings = %d/%d/%d, want 2/1/1", refs, refIDs, shared)
	}
	var afterRefs, afterOutbox int
	if err := dbAdmin.QueryRow(ctx, `SELECT count(*) FROM work.content_reference WHERE org_id=$1`, orgID).Scan(&afterRefs); err != nil {
		t.Fatal(err)
	}
	if err := dbAdmin.QueryRow(ctx, `SELECT count(*) FROM work.outbox`).Scan(&afterOutbox); err != nil {
		t.Fatal(err)
	}
	if beforeRefs != afterRefs || beforeOutbox != afterOutbox {
		t.Fatalf("reconciliation mutated rows: refs %d→%d outbox %d→%d", beforeRefs, afterRefs, beforeOutbox, afterOutbox)
	}
	if _, err := store.Get(ctx, orgID, liveRef.ContentRef); err != nil {
		t.Fatalf("live object after reconciliation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.directory, orgHash(orgID), orphanID+".enc.tmp")); err != nil {
		t.Fatalf("temporary object was changed: %v", err)
	}
}
