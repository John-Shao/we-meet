package main

import (
	"context"
	"strings"
	"testing"
)

func TestParseArgsAcceptsCommands(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want options
	}{
		{"list", []string{"list"}, options{command: "list"}},
		{"plan", []string{"plan"}, options{command: "plan"}},
		{"verify", []string{"verify"}, options{command: "verify"}},
		{"bind", []string{"bind", "--org", "org_1", "--host-org", "11111111-1111-1111-1111-111111111111", "--provenance", "ticket:42", "--expected-revision", "1"}, options{
			command: "bind", org: "org_1", hostOrg: "11111111-1111-1111-1111-111111111111", provenance: "ticket:42", expectedRevision: 1,
		}},
		{"mark unmapped", []string{"mark-unmapped", "--org=org_1", "--provenance=ticket:43", "--expected-revision=7"}, options{
			command: "mark-unmapped", org: "org_1", provenance: "ticket:43", expectedRevision: 7,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseArgs(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("options = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestParseArgsRejectsMissingInvalidAndSecretFlagsBeforeDatabaseAccess(t *testing.T) {
	validBind := []string{"bind", "--org", "org_1", "--host-org", "11111111-1111-1111-1111-111111111111", "--provenance", "ticket:42", "--expected-revision", "0"}
	cases := [][]string{
		{}, {"unknown"}, {"list", "extra"}, {"list", "--password", "secret"},
		{"bind"},
		{"bind", "--org", "org_1", "--host-org", "bad", "--provenance", "p", "--expected-revision", "1"},
		{"bind", "--org", "org_1", "--host-org", "00000000-0000-0000-0000-000000000000", "--provenance", "p", "--expected-revision", "1"},
		{"bind", "--host-org", "11111111-1111-1111-1111-111111111111", "--provenance", "p", "--expected-revision", "1"},
		{"bind", "--org", "org_1", "--host-org", "11111111-1111-1111-1111-111111111111", "--provenance", " ", "--expected-revision", "0"},
		{"bind", "--org", "org_1", "--host-org", "11111111-1111-1111-1111-111111111111", "--provenance", "p"},
		append(append([]string{}, validBind...), "--expected-revision", "1"),
		append(append([]string{}, validBind...), "--token", "secret"),
		{"mark-unmapped", "--org", "org_1", "--provenance", "p", "--expected-revision", "0", "--host-org", "11111111-1111-1111-1111-111111111111"},
		{"mark-unmapped", "--org", "org_1", "--provenance", "p", "--expected-revision", "-1"},
		{"mark-unmapped", "--org", "org_1", "--provenance", "p", "--expected-revision", "nope"},
		{"plan", "--org", "org_1"}, {"verify", "--expected-revision", "0"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if _, err := parseArgs(args); err == nil {
				t.Fatalf("parseArgs(%#v) succeeded", args)
			}
		})
	}
}

func TestParseOrgInventoryRejectsEmptyDuplicateAndInvalidValues(t *testing.T) {
	for _, raw := range []string{"", "org_1 org_1", "org_1\x00"} {
		if _, err := parseOrgInventory(raw); err == nil {
			t.Fatalf("parseOrgInventory(%q) succeeded", raw)
		}
	}
	got, err := parseOrgInventory(" org_1\torg_2\n")
	if err != nil || len(got) != 2 || got[0] != "org_1" || got[1] != "org_2" {
		t.Fatalf("inventory = %#v, error = %v", got, err)
	}
}

func TestPlanAndVerifyRequireWorkOrgInventoryBeforeDatabaseAccess(t *testing.T) {
	for _, command := range []string{"plan", "verify"} {
		err := run(context.Background(), []string{command}, "postgres://secret", "", &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "WORK_GOVERNANCE_ORGS") || strings.Contains(err.Error(), "postgres://secret") {
			t.Fatalf("%s error = %v", command, err)
		}
	}
}

func TestRunRequiresDatabaseURLAfterLocalValidation(t *testing.T) {
	err := run(context.Background(), []string{"list"}, "", "", &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "WORK_DATABASE_URL") {
		t.Fatalf("error = %v", err)
	}
	err = run(context.Background(), []string{"bind"}, "postgres://secret", "", &strings.Builder{})
	if err == nil || strings.Contains(err.Error(), "postgres://secret") {
		t.Fatalf("invalid flags did not fail before DB URL use: %v", err)
	}
}
