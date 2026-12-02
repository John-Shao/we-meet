package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/we-meet/work/internal/testpg"
)

func insertBindingTestOrg(t *testing.T, admin *pgx.Conn, org string) {
	t.Helper()
	if _, err := admin.Exec(testContext(t),
		`INSERT INTO work.org (id, status, home_region) VALUES ($1, 'active', 'cn-north')`, org); err != nil {
		t.Fatal(err)
	}
}

func bindingJSON(t *testing.T, conn *pgx.Conn, query string, args ...any) map[string]any {
	t.Helper()
	var body []byte
	if err := conn.QueryRow(testContext(t), query, args...).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func requireBindingError(t *testing.T, err error, state, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("error = %v, want PostgreSQL %s %q", err, state, message)
	}
	if pgErr.SQLState() != state || !strings.Contains(pgErr.Message, message) {
		t.Fatalf("error = %s %q, want %s %q", pgErr.SQLState(), pgErr.Message, state, message)
	}
}

func TestHostOrgBindingBackfillIsExplicitlyUnclassified(t *testing.T) {
	if testAdmin == nil {
		t.Skip("WORK_TEST_PG_URL is not set")
	}
	ctx := testContext(t)
	if err := testpg.EnsureFixtures(ctx, testAdmin); err != nil {
		t.Fatal(err)
	}
	dbName := fmt.Sprintf("work_binding_backfill_%d", time.Now().UnixNano())
	if _, err := testAdmin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()+" OWNER work_owner"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testpg.DropDatabase(context.Background(), testAdmin, dbName) })
	admin := connect(t, adminURL(dbName))
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	// Build the real pre-0103 shape, not a hand-written approximation.
	if err := testpg.ApplyChainThrough(ctx, admin, "0102_content_object_rekey"); err != nil {
		t.Fatal(err)
	}
	insertBindingTestOrg(t, admin, "org_existing")
	if err := testpg.ApplyIncrement(ctx, admin, "0103_host_org_binding"); err != nil {
		t.Fatal(err)
	}
	var scope, provenance string
	var hostID *string
	if err := admin.QueryRow(ctx, `SELECT governance_scope, provenance, host_org_id::text
		FROM work.host_org_binding WHERE work_org_id = 'org_existing'`).
		Scan(&scope, &provenance, &hostID); err != nil {
		t.Fatal(err)
	}
	if scope != "unmapped" || provenance != "migration_0103_unclassified" || hostID != nil {
		t.Fatalf("backfill = scope %q provenance %q host %v, want unmapped/migration_0103_unclassified/NULL",
			scope, provenance, hostID)
	}
}

func TestHostOrgBindingNewOrgDefaultsAndCatalogShape(t *testing.T) {
	_, admin := newGateDB(t)
	insertBindingTestOrg(t, admin, "org_a")
	insertBindingTestOrg(t, admin, "org_b")

	for _, org := range []string{"org_a", "org_b"} {
		if got := scalarCount(t, admin, `SELECT count(*) FROM work.host_org_binding
			WHERE work_org_id = $1 AND host_org_id IS NULL AND governance_scope = 'unmapped'
			  AND provenance = 'provisioned_unmapped' AND revision = 1`, org); got != 1 {
			t.Fatalf("%s default binding rows = %d, want 1", org, got)
		}
	}
	// 0006's audit evidence remains byte-for-byte the same JSON shape.
	var metadata []byte
	if err := admin.QueryRow(testContext(t), `SELECT metadata FROM work.audit_event
		WHERE org_id = 'org_a' AND action = 'org.provisioned'`).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	var audit map[string]any
	if err := json.Unmarshal(metadata, &audit); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"policy_created", "quota_account_id", "period_id", "limit_tokens", "enforcement"} {
		if _, ok := audit[key]; !ok {
			t.Fatalf("org.provisioned audit metadata lost %q: %s", key, metadata)
		}
	}
	if audit["policy_created"] != true || audit["limit_tokens"] != float64(1000000) || audit["enforcement"] != "soft" {
		t.Fatalf("org.provisioned audit metadata changed: %s", metadata)
	}

	if got := scalarString(t, admin, `SELECT relrowsecurity::text || '/' || relforcerowsecurity::text
		FROM pg_class WHERE oid = 'work.host_org_binding'::regclass`); got != "true/true" {
		t.Fatalf("host_org_binding RLS/FORCE = %s, want true/true", got)
	}
	if got := scalarCount(t, admin, `SELECT count(*) FROM pg_policy
		WHERE polrelid = 'work.host_org_binding'::regclass
		  AND polname IN ('tenant_isolation', 'host_org_binding_owner_read')`); got != 2 {
		t.Fatalf("host_org_binding policies = %d, want 2", got)
	}
	if got := scalarCount(t, admin, `SELECT count(*) FROM pg_policy
		WHERE polrelid = 'work.org'::regclass AND polname = 'org_owner_read'`); got != 0 {
		t.Fatalf("work.org owner-read policies = %d, want 0", got)
	}
	for _, role := range []string{"work_api", "work_worker", "work_directory", "work_governance_events", "work_operator", "work_ops"} {
		if got := scalarString(t, admin, `SELECT has_table_privilege($1, 'work.host_org_binding', 'SELECT')::text`, role); got != "false" {
			t.Fatalf("%s has direct host_org_binding SELECT", role)
		}
	}
	for _, fn := range []string{
		"work.governance_host_bindings()",
		"work.lock_governance_host_binding(text,bigint)",
		"work.bind_host_org(text,uuid,text,bigint)",
		"work.mark_host_org_unmapped(text,text,bigint)",
		"work.verify_host_org_bindings(text[])",
	} {
		if got := scalarString(t, admin, `SELECT has_function_privilege('public', $1::regprocedure, 'EXECUTE')::text`, fn); got != "false" {
			t.Fatalf("PUBLIC can execute %s", fn)
		}
	}
	for _, role := range []string{"work_governance_events", "work_ops"} {
		if got := scalarString(t, admin, `SELECT has_function_privilege($1, 'work.governance_host_bindings()', 'EXECUTE')::text`, role); got != "true" {
			t.Fatalf("%s cannot read the binding snapshot", role)
		}
	}

	verify := bindingJSON(t, admin, `SELECT work.verify_host_org_bindings(ARRAY['org_a', 'org_b'])`)
	if verify["complete"] != true || verify["org_count"] != float64(2) || verify["binding_count"] != float64(2) ||
		verify["mapped_count"] != float64(0) || verify["unmapped_count"] != float64(2) ||
		verify["duplicate_host_count"] != float64(0) || verify["missing_binding_count"] != float64(0) ||
		verify["invalid_shape_count"] != float64(0) {
		t.Fatalf("verify = %v, want a complete two-org unmapped inventory", verify)
	}
	for _, tc := range []struct {
		name  string
		orgs  string
		key   string
		value float64
	}{
		{name: "duplicate expected org", orgs: "ARRAY['org_a', 'org_a']", key: "duplicate_expected_org_count", value: 1},
		{name: "missing expected org", orgs: "ARRAY['org_a', 'org_missing']", key: "missing_binding_count", value: 1},
		{name: "extra binding", orgs: "ARRAY['org_a']", key: "extra_binding_count", value: 1},
	} {
		verify = bindingJSON(t, admin, `SELECT work.verify_host_org_bindings(`+tc.orgs+`)`)
		if verify["complete"] != false || verify[tc.key] != tc.value {
			t.Fatalf("%s verify = %v, want complete=false/%s=%v", tc.name, verify, tc.key, tc.value)
		}
	}

	// The verifier is fail-closed when the exactly-one invariant is broken.
	if _, err := admin.Exec(testContext(t), `DELETE FROM work.host_org_binding WHERE work_org_id = 'org_b'`); err != nil {
		t.Fatal(err)
	}
	verify = bindingJSON(t, admin, `SELECT work.verify_host_org_bindings(ARRAY['org_a', 'org_b'])`)
	if verify["complete"] != false || verify["missing_binding_count"] != float64(1) {
		t.Fatalf("verify after deleting a binding = %v, want complete=false/missing=1", verify)
	}
}

func TestHostOrgBindingCommandsValidateRevisionAndHostUniqueness(t *testing.T) {
	dbName, admin := newGateDB(t)
	insertBindingTestOrg(t, admin, "org_a")
	insertBindingTestOrg(t, admin, "org_b")
	ops := connect(t, testpg.OpsURL(dbName))
	t.Cleanup(func() { _ = ops.Close(context.Background()) })
	hostA := newUUID(t)
	hostB := newUUID(t)

	bound := bindingJSON(t, ops, `SELECT work.bind_host_org($1, $2::uuid, $3, $4)`,
		"org_a", hostA, "operator-import", 1)
	if bound["work_org_id"] != "org_a" || bound["host_org_id"] != hostA ||
		bound["governance_scope"] != "mapped" || bound["provenance"] != "operator-import" ||
		bound["revision"] != float64(2) {
		t.Fatalf("bind result = %v", bound)
	}
	_, err := ops.Exec(testContext(t), `SELECT work.bind_host_org($1, $2::uuid, $3, $4)`,
		"org_a", hostB, "stale", 1)
	requireBindingError(t, err, "P0001", "governance_revision_conflict")
	_, err = ops.Exec(testContext(t), `SELECT work.bind_host_org($1, $2::uuid, $3, $4)`,
		"org_b", hostA, "duplicate", 1)
	requireBindingError(t, err, "23505", "host_org_already_bound")
	_, err = ops.Exec(testContext(t), `SELECT work.bind_host_org($1, NULL::uuid, $2, $3)`,
		"org_a", "null-host", 2)
	requireBindingError(t, err, "22023", "invalid_request:host_org_id")
	_, err = ops.Exec(testContext(t), `SELECT work.bind_host_org($1, '00000000-0000-0000-0000-000000000000'::uuid, 'nil-host', 2)`, "org_a")
	requireBindingError(t, err, "22023", "invalid_request:host_org_id")
	_, err = ops.Exec(testContext(t), `SELECT work.bind_host_org($1, $2::uuid, $3, $4)`,
		"org_a", hostB, strings.Repeat("x", 513), 2)
	requireBindingError(t, err, "22023", "invalid_request:provenance")
	_, err = ops.Exec(testContext(t), `SELECT work.bind_host_org('org_missing', $1::uuid, 'missing', 1)`, hostB)
	requireBindingError(t, err, "P0002", "org_not_found")

	remapped := bindingJSON(t, ops, `SELECT work.bind_host_org($1, $2::uuid, $3, $4)`,
		"org_a", hostB, "operator-remap", 2)
	if remapped["revision"] != float64(3) || remapped["host_org_id"] != hostB {
		t.Fatalf("remap result = %v", remapped)
	}
	unmapped := bindingJSON(t, ops, `SELECT work.mark_host_org_unmapped($1, $2, $3)`,
		"org_a", "operator-unmap", 3)
	if unmapped["revision"] != float64(4) || unmapped["governance_scope"] != "unmapped" || unmapped["host_org_id"] != nil {
		t.Fatalf("unmap result = %v", unmapped)
	}
	_, err = ops.Exec(testContext(t), `SELECT work.mark_host_org_unmapped($1, $2, $3)`,
		"org_a", "stale", 3)
	requireBindingError(t, err, "P0001", "governance_revision_conflict")
}

func TestHostOrgBindingCommandsRejectExistingGovernanceCursor(t *testing.T) {
	for _, seq := range []int64{0, 1} {
		t.Run(fmt.Sprintf("seq_%d", seq), func(t *testing.T) {
			dbName, admin := newGateDB(t)
			insertBindingTestOrg(t, admin, "org_a")
			if _, err := admin.Exec(testContext(t),
				`INSERT INTO work.governance_event_cursor (org_id, last_event_seq) VALUES ('org_a', $1)`, seq); err != nil {
				t.Fatal(err)
			}
			ops := connect(t, testpg.OpsURL(dbName))
			t.Cleanup(func() { _ = ops.Close(context.Background()) })
			hostID := newUUID(t)
			_, err := ops.Exec(testContext(t), `SELECT work.bind_host_org('org_a', $1::uuid, 'too-late', 1)`, hostID)
			requireBindingError(t, err, "P0001", "host_org_binding_locked_by_governance_cursor")
			_, err = ops.Exec(testContext(t), `SELECT work.mark_host_org_unmapped('org_a', 'too-late', 1)`)
			requireBindingError(t, err, "P0001", "host_org_binding_locked_by_governance_cursor")
			if got := scalarCount(t, admin, `SELECT count(*) FROM work.host_org_binding
				WHERE work_org_id = 'org_a' AND governance_scope = 'unmapped' AND revision = 1`); got != 1 {
				t.Fatalf("cursor rejection changed the binding: rows=%d", got)
			}
		})
	}
}

func TestHostOrgBindingTenantIsolationAndGovernanceSnapshot(t *testing.T) {
	dbName, admin := newGateDB(t)
	insertBindingTestOrg(t, admin, "org_a")
	insertBindingTestOrg(t, admin, "org_b")
	// Production grants no table access. Temporarily grant SELECT so the policy
	// itself, rather than a privilege refusal, is what this test measures.
	if _, err := admin.Exec(testContext(t), `GRANT SELECT ON work.host_org_binding TO work_api`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `REVOKE SELECT ON work.host_org_binding FROM work_api`)
	})
	app := connect(t, testpg.AppURL(dbName))
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	for org, want := range map[string]int{"org_a": 1, "org_b": 1} {
		if _, err := app.Exec(testContext(t), `SELECT set_config('app.org_id', $1, false)`, org); err != nil {
			t.Fatal(err)
		}
		var got int
		if err := app.QueryRow(testContext(t), `SELECT count(*) FROM work.host_org_binding`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s sees %d binding rows, want %d", org, got, want)
		}
	}
	if _, err := app.Exec(testContext(t), `SELECT set_config('app.org_id', NULL, false)`); err != nil {
		t.Fatal(err)
	}
	var got int
	if err := app.QueryRow(testContext(t), `SELECT count(*) FROM work.host_org_binding`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Fatalf("unset tenant sees %d binding rows, want 0", got)
	}

	governance := connect(t, testpg.GovernanceURL(dbName))
	t.Cleanup(func() { _ = governance.Close(context.Background()) })
	rows, err := governance.Query(testContext(t), `SELECT work_org_id FROM work.governance_host_bindings()`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			t.Fatal(err)
		}
		seen[org] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || !seen["org_a"] || !seen["org_b"] {
		t.Fatalf("governance snapshot = %v, want both tenants without app.org_id", seen)
	}
	if verify := bindingJSON(t, governance, `SELECT work.verify_host_org_bindings(ARRAY['org_a', 'org_b'])`); verify["complete"] != true {
		t.Fatalf("governance verifier = %v, want complete=true", verify)
	}
	if _, err := governance.Exec(testContext(t), `SELECT set_config('app.org_id', 'org_a', false)`); err != nil {
		t.Fatal(err)
	}
	var lockedRevision int64
	if err := governance.QueryRow(testContext(t),
		`SELECT work.lock_governance_host_binding('org_a', 1)`).Scan(&lockedRevision); err != nil {
		t.Fatal(err)
	}
	if lockedRevision != 1 {
		t.Fatalf("locked revision = %d, want 1", lockedRevision)
	}
	_, err = governance.Exec(testContext(t), `SELECT work.lock_governance_host_binding('org_a', 2)`)
	requireBindingError(t, err, "P0001", "governance_revision_conflict")
	_, err = governance.Exec(testContext(t), `SELECT work.lock_governance_host_binding('org_b', 1)`)
	requireBindingError(t, err, "42501", "insufficient_privilege")
}

func TestHostOrgBindingConcurrentWritesHaveOneWinner(t *testing.T) {
	dbName, admin := newGateDB(t)
	insertBindingTestOrg(t, admin, "org_concurrent")
	first := connect(t, testpg.OpsURL(dbName))
	second := connect(t, testpg.OpsURL(dbName))
	t.Cleanup(func() { _ = first.Close(context.Background()) })
	t.Cleanup(func() { _ = second.Close(context.Background()) })
	start := make(chan struct{})
	results := make(chan error, 2)
	hostIDs := []string{newUUID(t), newUUID(t)}
	for i, conn := range []*pgx.Conn{first, second} {
		go func(conn *pgx.Conn, hostID string) {
			<-start
			_, err := conn.Exec(context.Background(),
				`SELECT work.bind_host_org('org_concurrent', $1::uuid, 'concurrent', 1)`, hostID)
			results <- err
		}(conn, hostIDs[i])
	}
	close(start)
	wins := 0
	for range 2 {
		err := <-results
		if err == nil {
			wins++
			continue
		}
		requireBindingError(t, err, "P0001", "governance_revision_conflict")
	}
	if wins != 1 {
		t.Fatalf("concurrent binding winners = %d, want 1", wins)
	}
	if got := scalarCount(t, admin, `SELECT revision FROM work.host_org_binding
		WHERE work_org_id = 'org_concurrent'`); got != 2 {
		t.Fatalf("revision after concurrent writes = %d, want 2", got)
	}
}
