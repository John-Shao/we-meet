package egressservice

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func TestProviderMetricsExposeTTFTWithoutRequestContent(t *testing.T) {
	metrics := NewProviderMetrics()
	metrics.ObserveTTFT("org_metrics", "aliyun", "qwen3.8-flash", 1500*time.Millisecond)
	metrics.ObserveTTFT("", "", "", -time.Second)

	families, err := metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var family *dto.MetricFamily
	for _, candidate := range families {
		if candidate.GetName() == "work_model_ttft_seconds" {
			family = candidate
			break
		}
	}
	if family == nil {
		t.Fatal("metrics missing work_model_ttft_seconds")
	}
	for _, want := range []struct {
		labels map[string]string
		count  uint64
		sum    float64
	}{
		{map[string]string{"org_id": "org_metrics", "provider": "aliyun", "model": "qwen3.8-flash"}, 1, 1.5},
		{map[string]string{"org_id": "unknown", "provider": "unknown", "model": "unknown"}, 1, 0},
	} {
		metric := providerMetricWithLabels(t, family, want.labels)
		if metric.GetHistogram().GetSampleCount() != want.count || metric.GetHistogram().GetSampleSum() != want.sum {
			t.Errorf("%v count=%d sum=%v, want %d/%v", want.labels,
				metric.GetHistogram().GetSampleCount(), metric.GetHistogram().GetSampleSum(), want.count, want.sum)
		}
	}
}

func providerMetricWithLabels(t *testing.T, family *dto.MetricFamily, labels map[string]string) *dto.Metric {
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

func TestProviderMetricsExposeStatusClassesWithoutRequestContent(t *testing.T) {
	metrics := NewProviderMetrics()
	for _, status := range []int{200, 401, 429, 503, 0} {
		metrics.Observe("org_metrics", "aliyun", "qwen3.8-flash", status)
	}
	metrics.Observe("", "", "", 0)

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		`work_provider_requests_total{http_status="200",model="qwen3.8-flash",org_id="org_metrics",provider="aliyun",status_class="2xx"} 1`,
		`work_provider_requests_total{http_status="401",model="qwen3.8-flash",org_id="org_metrics",provider="aliyun",status_class="4xx"} 1`,
		`work_provider_requests_total{http_status="429",model="qwen3.8-flash",org_id="org_metrics",provider="aliyun",status_class="4xx"} 1`,
		`work_provider_requests_total{http_status="503",model="qwen3.8-flash",org_id="org_metrics",provider="aliyun",status_class="5xx"} 1`,
		`work_provider_requests_total{http_status="none",model="qwen3.8-flash",org_id="org_metrics",provider="aliyun",status_class="unknown"} 1`,
		`work_provider_requests_total{http_status="none",model="unknown",org_id="unknown",provider="unknown",status_class="unknown"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %s:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{"private prompt", "fixture-secret", "provider.example"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("metrics leaked %q", forbidden)
		}
	}
}
