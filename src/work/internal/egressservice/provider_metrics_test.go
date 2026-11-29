package egressservice

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
