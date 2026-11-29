package relay

import (
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type relayMetrics struct {
	registry *prometheus.Registry
	outbox   *prometheus.HistogramVec
}

func newRelayMetrics() *relayMetrics {
	registry := prometheus.NewRegistry()
	metrics := &relayMetrics{
		registry: registry,
		outbox: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "work_outbox_lag_seconds",
			Help:    "Work outbox delivery lag from creation to successful acknowledgement.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 300},
		}, []string{"queue", "org_id"}),
	}
	registry.MustRegister(metrics.outbox)
	return metrics
}

func (m *relayMetrics) observe(orgID, queue string, lag time.Duration) {
	seconds := lag.Seconds()
	if seconds < 0 {
		seconds = 0
	}
	m.outbox.WithLabelValues(metricQueue(queue), metricOrg(orgID)).Observe(seconds)
}

func (m *relayMetrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func metricQueue(queue string) string {
	switch strings.TrimSpace(queue) {
	case "task_event", "start_workflow", "cancel_signal", "content_shred":
		return queue
	default:
		return "unknown"
	}
}

func metricOrg(orgID string) string {
	if orgID = strings.TrimSpace(orgID); orgID != "" {
		return orgID
	}
	return "unknown"
}
