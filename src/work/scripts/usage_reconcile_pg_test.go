package scripts

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/we-meet/work/internal/testpg"
)

func TestUsageReconcileSQLCountsTenantDebt(t *testing.T) {
	adminURL := testpg.AdminURL()
	if adminURL == "" {
		t.Skip("WORK_TEST_PG_URL is not set")
	}
	ctx := context.Background()
	admin, err := testpg.Open(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := "work_usage_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop audit database: %v", err)
		}
	}()
	conn, err := testpg.Open(ctx, testpg.AdminURLFor(name))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `
		CREATE SCHEMA work;
		CREATE TABLE work.operation (
			id uuid PRIMARY KEY, org_id text NOT NULL, run_id uuid NOT NULL,
			kind text NOT NULL, state text NOT NULL, created_at timestamptz NOT NULL
		);
		CREATE TABLE work.operation_usage_fact (
			operation_id uuid NOT NULL, org_id text NOT NULL, counted_in_usage_daily boolean NOT NULL
		);
		CREATE TABLE work.dispatch_delivery (
			operation_id uuid NOT NULL, org_id text NOT NULL, gate_state text NOT NULL,
			created_at timestamptz NOT NULL
		);
		CREATE TABLE work.quota_reservation (
			operation_id uuid NOT NULL, org_id text NOT NULL, state text NOT NULL
		);
		INSERT INTO work.operation VALUES
		  ('00000000-0000-4000-8000-000000000001','org_audit','10000000-0000-4000-8000-000000000001','model','succeeded',now()-interval '10 days'),
		  ('00000000-0000-4000-8000-000000000002','org_audit','10000000-0000-4000-8000-000000000002','model','unknown',now()-interval '10 days'),
		  ('00000000-0000-4000-8000-000000000003','org_audit','10000000-0000-4000-8000-000000000003','model','succeeded',now()),
		  ('00000000-0000-4000-8000-000000000004','org_other','10000000-0000-4000-8000-000000000004','model','succeeded',now()-interval '10 days');
		INSERT INTO work.operation_usage_fact VALUES
		  ('00000000-0000-4000-8000-000000000003','org_audit',true);
		INSERT INTO work.dispatch_delivery VALUES
		  ('00000000-0000-4000-8000-000000000002','org_audit','consumed',now()-interval '10 days'),
		  ('00000000-0000-4000-8000-000000000003','org_audit','receipt_recorded',now()),
		  ('00000000-0000-4000-8000-000000000004','org_other','consumed',now()-interval '10 days');
		INSERT INTO work.quota_reservation VALUES
		  ('00000000-0000-4000-8000-000000000003','org_audit','held');
	`); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile("usage-reconcile.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := strings.ReplaceAll(string(body), ":'org'", "$1")
	sql = strings.ReplaceAll(sql, ":stale_hours", "$2")
	sql = regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(sql, "")
	gauges := make(map[string]string)
	details := make([]string, 0)
	for _, statement := range strings.Split(sql, ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" {
			continue
		}
		var args []any
		if strings.Contains(statement, "$1") {
			args = append(args, "org_audit")
			if strings.Contains(statement, "$2") {
				args = append(args, 168)
			}
		}
		rows, err := conn.Query(ctx, statement, args...)
		if err != nil {
			t.Fatalf("execute audit statement: %v", err)
		}
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if strings.HasPrefix(value, "gauge=") {
				name, count, _ := strings.Cut(strings.TrimPrefix(value, "gauge="), " value=")
				gauges[name] = count
			} else if strings.HasPrefix(value, "missing_fact=") ||
				strings.HasPrefix(value, "unknown_op=") || strings.HasPrefix(value, "consumed_no_receipt=") {
				details = append(details, value)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
	want := map[string]string{
		"succeeded_model_without_usage_fact": "1",
		"unknown_model_ops":                  "1",
		"consumed_without_receipt":           "1",
		"stale_unknown_model_ops":            "1",
		"stale_consumed_without_receipt":     "1",
		"terminal_held_reservations":         "1",
		"usage_facts":                        "1",
		"counted_usage_facts":                "1",
	}
	for name, count := range want {
		if gauges[name] != count {
			t.Errorf("%s=%q, want %q", name, gauges[name], count)
		}
	}
	if len(details) != 3 {
		t.Fatalf("details=%v, want three tenant-scoped debt rows", details)
	}
	for _, detail := range details {
		if strings.Contains(detail, "org_other") || strings.Contains(detail, "000000000004") {
			t.Fatalf("foreign tenant debt leaked into audit: %s", detail)
		}
	}
}
