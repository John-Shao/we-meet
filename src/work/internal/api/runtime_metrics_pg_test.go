package api_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/we-meet/work/internal/api"
	"github.com/we-meet/work/internal/testpg"
)

func TestRuntimeMetricsReadPerOrgAndFailClosedOnMissingUnknownEvent(t *testing.T) {
	pool, dbName := newBootstrapDB(t, true, true)
	seedTaskGraph(t, dbName)
	ctx := context.Background()
	admin, err := testpg.Open(ctx, testpg.AdminURLFor(dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	seed := `
SELECT set_config('app.org_id', 'org_a', false);
INSERT INTO work.operation (id, org_id, run_id, logical_key, kind, request_hash, state) VALUES
  ('51111111-1111-4111-8111-000000000001', 'org_a', '21111111-1111-4111-8111-111111111111', 'metrics-unknown-1', 'model', 'sha256:metrics-1', 'unknown'),
  ('51111111-1111-4111-8111-000000000002', 'org_a', '21111111-1111-4111-8111-111111111111', 'metrics-unknown-2', 'model', 'sha256:metrics-2', 'unknown'),
  ('51111111-1111-4111-8111-000000000003', 'org_a', '21111111-1111-4111-8111-111111111111', 'metrics-reservation', 'model', 'sha256:metrics-3', 'succeeded');
INSERT INTO work.task_event (org_id, task_id, seq, type, payload, created_at) VALUES
  ('org_a', '11111111-1111-4111-8111-111111111111', 1, 'operation.unknown', '{"operation_id":"51111111-1111-4111-8111-000000000001"}', now() - interval '5 minutes'),
  ('org_a', '11111111-1111-4111-8111-111111111111', 2, 'operation.unknown', '{"operation_id":"51111111-1111-4111-8111-000000000002"}', now() - interval '20 minutes');
INSERT INTO work.quota_reservation (id, org_id, account_id, operation_id, amount_tokens, state, created_at)
SELECT '61111111-1111-4111-8111-000000000001', 'org_a', id, '51111111-1111-4111-8111-000000000001', 100, 'held', now() - interval '45 minutes'
FROM work.quota_account WHERE org_id = 'org_a' ORDER BY id LIMIT 1;
INSERT INTO work.quota_reservation (id, org_id, account_id, operation_id, amount_tokens, state, created_at)
SELECT '61111111-1111-4111-8111-000000000002', 'org_a', id, '51111111-1111-4111-8111-000000000002', 100, 'held', now() - interval '5 minutes'
FROM work.quota_account WHERE org_id = 'org_a' ORDER BY id LIMIT 1;
INSERT INTO work.quota_reservation (id, org_id, account_id, operation_id, amount_tokens, state, created_at)
SELECT '61111111-1111-4111-8111-000000000003', 'org_a', id, '51111111-1111-4111-8111-000000000003', 100, 'unknown', now() - interval '60 minutes'
FROM work.quota_account WHERE org_id = 'org_a' ORDER BY id LIMIT 1;
SELECT set_config('app.org_id', 'org_other', false);
INSERT INTO work.operation (id, org_id, run_id, logical_key, kind, request_hash, state) VALUES
  ('51111111-1111-4111-8111-000000000004', 'org_other', '21111111-1111-4111-8111-444444444444', 'metrics-unknown-other', 'model', 'sha256:metrics-4', 'unknown');
INSERT INTO work.task_event (org_id, task_id, seq, type, payload, created_at) VALUES
  ('org_other', '11111111-1111-4111-8111-444444444444', 1, 'operation.unknown', '{"operation_id":"51111111-1111-4111-8111-000000000004"}', now() - interval '2 minutes');
`
	if err := testpg.ExecRaw(ctx, admin, seed); err != nil {
		t.Fatal(err)
	}
	server, err := api.NewServer(pool, &stubVerifier{claims: testClaims()}, testCSRF(t), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	server.SetMetricsOrgIDs([]string{"org_a", "org_other"})
	scrape := func() *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		server.MetricsHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return response
	}

	response := scrape()
	if response.Code != http.StatusOK {
		t.Fatalf("scrape status = %d body=%s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, required := range []string{
		`work_unknown_operations{org_id="org_a"} 2`,
		`work_unknown_operations{org_id="org_other"} 1`,
		`work_unknown_operation_age_minutes_count{org_id="org_a"} 2`,
		`work_unknown_operation_age_minutes_count{org_id="org_other"} 1`,
		`work_quota_unsettled_reservations{org_id="org_a"} 2`,
		`work_quota_unsettled_reservations{org_id="org_other"} 0`,
	} {
		if !strings.Contains(body, required) {
			t.Errorf("metrics missing %q:\n%s", required, body)
		}
	}
	maxAge := regexp.MustCompile(`work_unknown_operation_age_minutes_max\{org_id="org_a"\} ([0-9.]+)`).FindStringSubmatch(body)
	if len(maxAge) != 2 {
		t.Fatalf("org_a max age sample missing:\n%s", body)
	}
	value, err := strconv.ParseFloat(maxAge[1], 64)
	if err != nil || value < 19 || value > 21 {
		t.Fatalf("org_a max age = %v, want about 20", maxAge[1])
	}
	for _, forbidden := range []string{"51111111-1111-4111-8111-000000000001", "metrics-unknown-1", "sha256:metrics-1"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("metrics exposed high-cardinality or content value %q", forbidden)
		}
	}

	if _, err := admin.Exec(ctx, `
SELECT set_config('app.org_id', 'org_a', false);
INSERT INTO work.operation (id, org_id, run_id, logical_key, kind, request_hash, state)
VALUES ('51111111-1111-4111-8111-000000000005', 'org_a', '21111111-1111-4111-8111-111111111111', 'metrics-unknown-missing-event', 'model', 'sha256:metrics-5', 'unknown')`); err != nil {
		t.Fatal(err)
	}
	response = scrape()
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing-event scrape status = %d, want 503", response.Code)
	}
	if strings.Contains(response.Body.String(), "work_unknown_operations") {
		t.Fatal("missing-event failure exposed stale runtime metrics")
	}
}
