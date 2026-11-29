package egressservice

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type ProviderMetrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
}

func NewProviderMetrics() *ProviderMetrics {
	registry := prometheus.NewRegistry()
	metrics := &ProviderMetrics{
		registry: registry,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "work_provider_requests_total",
			Help: "Work provider HTTP attempts by organization, provider, model, status class and HTTP status.",
		}, []string{"org_id", "provider", "model", "status_class", "http_status"}),
	}
	registry.MustRegister(metrics.requests)
	return metrics
}

func (m *ProviderMetrics) Observe(orgID, provider, model string, statusCode int) {
	m.requests.WithLabelValues(
		metricLabel(orgID),
		metricLabel(provider),
		metricLabel(model),
		statusClass(statusCode),
		httpStatus(statusCode),
	).Inc()
}

func (m *ProviderMetrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func metricLabel(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return "unknown"
}

func statusClass(status int) string {
	if status < 100 || status > 599 {
		return "unknown"
	}
	return strconv.Itoa(status/100) + "xx"
}

func httpStatus(status int) string {
	if status < 100 || status > 599 {
		return "none"
	}
	return strconv.Itoa(status)
}
