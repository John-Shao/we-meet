package egressservice

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type ProviderMetrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	ttft     *prometheus.HistogramVec
}

func NewProviderMetrics() *ProviderMetrics {
	registry := prometheus.NewRegistry()
	metrics := &ProviderMetrics{
		registry: registry,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "work_provider_requests_total",
			Help: "Work provider HTTP attempts by organization, provider, model, status class and HTTP status.",
		}, []string{"org_id", "provider", "model", "status_class", "http_status"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "work_model_ttft_seconds",
			Help:    "Work model time to first accepted public-answer token delta from an OpenAI-compatible SSE response.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
		}, []string{"org_id", "provider", "model"}),
	}
	registry.MustRegister(metrics.requests, metrics.ttft)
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

func (m *ProviderMetrics) ObserveTTFT(orgID, provider, model string, ttft time.Duration) {
	seconds := ttft.Seconds()
	if seconds < 0 {
		seconds = 0
	}
	m.ttft.WithLabelValues(metricLabel(orgID), metricLabel(provider), metricLabel(model)).Observe(seconds)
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
