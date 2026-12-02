package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/we-meet/work/internal/governance"
	"github.com/we-meet/work/internal/testpg"
)

func TestOperatorCLIAgainstWorkOps(t *testing.T) {
	if testpg.AdminURL() == "" {
		t.Skip("WORK_TEST_PG_URL is required")
	}
	ctx := context.Background()
	admin, err := testpg.Open(ctx, testpg.AdminURL())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	dbName, err := testpg.CreateBaselineDB(ctx, admin, "org_host_map_cli")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testpg.DropDatabase(ctx, admin, dbName) }()
	dbAdmin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer dbAdmin.Close(ctx)
	if _, err := dbAdmin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ('org_cli', 'active', 'cn-north')`); err != nil {
		t.Fatal(err)
	}
	databaseURL := testpg.OpsURL(dbName)

	var stdout strings.Builder
	if err := run(ctx, []string{"list"}, databaseURL, "", &stdout); err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Bindings []governance.HostBinding `json:"bindings"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Bindings) != 1 || listed.Bindings[0].Scope != "unmapped" || listed.Bindings[0].HostOrgID != nil {
		t.Fatalf("list = %#v", listed)
	}

	for _, command := range []string{"plan", "verify"} {
		stdout.Reset()
		if err := run(ctx, []string{command}, databaseURL, "org_cli", &stdout); err != nil {
			t.Fatal(err)
		}
		var planned struct {
			Verification struct {
				Complete bool `json:"complete"`
			} `json:"verification"`
			Bindings []governance.HostBinding `json:"bindings"`
		}
		if err := json.Unmarshal([]byte(stdout.String()), &planned); err != nil {
			t.Fatal(err)
		}
		if !planned.Verification.Complete || len(planned.Bindings) != 1 {
			t.Fatalf("%s = %#v", command, planned)
		}
	}

	stdout.Reset()
	if err := run(ctx, []string{"verify"}, databaseURL, "org_cli", &stdout); err != nil {
		t.Fatal(err)
	}
	var verified struct {
		Verification struct {
			Complete bool `json:"complete"`
		} `json:"verification"`
		Bindings []governance.HostBinding `json:"bindings"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &verified); err != nil {
		t.Fatal(err)
	}
	if !verified.Verification.Complete || len(verified.Bindings) != 1 {
		t.Fatalf("verify = %#v", verified)
	}

	hostOrgID := "11111111-1111-1111-1111-111111111111"
	for _, args := range [][]string{
		{"bind", "--org", "org_cli", "--host-org", hostOrgID, "--provenance", "test:bind", "--expected-revision", "1"},
		{"mark-unmapped", "--org", "org_cli", "--provenance", "test:unmap", "--expected-revision", "2"},
	} {
		stdout.Reset()
		if err := run(ctx, args, databaseURL, "org_cli", &stdout); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !json.Valid([]byte(stdout.String())) {
			t.Fatalf("%s returned invalid JSON: %s", args[0], stdout.String())
		}
	}

	if _, err := dbAdmin.Exec(ctx, `INSERT INTO work.org (id, status, home_region) VALUES ('org_cli_missing', 'active', 'cn-north')`); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAdmin.Exec(ctx, `DELETE FROM work.host_org_binding WHERE work_org_id = 'org_cli_missing'`); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := run(ctx, []string{"plan"}, databaseURL, "org_cli org_cli_missing", &stdout); err != nil {
		t.Fatal(err)
	}
	var incomplete struct {
		Verification struct {
			Complete bool `json:"complete"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &incomplete); err != nil {
		t.Fatal(err)
	}
	if incomplete.Verification.Complete {
		t.Fatalf("plan reported complete with a missing binding: %s", stdout.String())
	}
	stdout.Reset()
	if err := run(ctx, []string{"verify"}, databaseURL, "org_cli org_cli_missing", &stdout); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("verify error = %v, want incomplete", err)
	}
}
