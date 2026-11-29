package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRelayMetricsExposeBoundedOutboxLag(t *testing.T) {
	metrics := newRelayMetrics()
	metrics.observe("org_relay", "start_workflow", 1500*time.Millisecond)
	metrics.observe("org_relay", "unexpected_queue", -time.Second)
	metrics.observe("", "task_event", 0)

	response := httptest.NewRecorder()
	metrics.handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		`work_outbox_lag_seconds_count{org_id="org_relay",queue="start_workflow"} 1`,
		`work_outbox_lag_seconds_sum{org_id="org_relay",queue="start_workflow"} 1.5`,
		`work_outbox_lag_seconds_count{org_id="org_relay",queue="unknown"} 1`,
		`work_outbox_lag_seconds_sum{org_id="org_relay",queue="unknown"} 0`,
		`work_outbox_lag_seconds_count{org_id="unknown",queue="task_event"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %s:\n%s", want, body)
		}
	}
}
