package relay

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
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
	families, err := metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var family *dto.MetricFamily
	for _, candidate := range families {
		if candidate.GetName() == "work_outbox_lag_seconds" {
			family = candidate
			break
		}
	}
	if family == nil {
		t.Fatal("metrics missing work_outbox_lag_seconds")
	}
	for _, want := range []struct {
		org, queue string
		count      uint64
		sum        float64
	}{
		{"org_relay", "start_workflow", 1, 1.5},
		{"org_relay", "unknown", 1, 0},
		{"unknown", "task_event", 1, 0},
	} {
		metric := metricWithLabels(t, family, map[string]string{"org_id": want.org, "queue": want.queue})
		histogram := metric.GetHistogram()
		if histogram.GetSampleCount() != want.count || histogram.GetSampleSum() != want.sum {
			t.Errorf("%s/%s count=%d sum=%v, want count=%d sum=%v", want.org, want.queue,
				histogram.GetSampleCount(), histogram.GetSampleSum(), want.count, want.sum)
		}
	}
}

func metricWithLabels(t *testing.T, family *dto.MetricFamily, labels map[string]string) *dto.Metric {
	t.Helper()
	for _, metric := range family.GetMetric() {
		got := map[string]string{}
		for _, label := range metric.GetLabel() {
			got[label.GetName()] = label.GetValue()
		}
		if len(got) != len(labels) {
			continue
		}
		match := true
		for name, value := range labels {
			if got[name] != value {
				match = false
				break
			}
		}
		if match {
			return metric
		}
	}
	t.Fatalf("metrics missing labels %v", labels)
	return nil
}
