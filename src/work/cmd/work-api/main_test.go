package main

import (
	"strings"
	"testing"
)

func TestValidateMetricsListenerRequiresLoopbackAndExplicitRoster(t *testing.T) {
	if err := validateMetricsListener("127.0.0.1:19091", true); err != nil {
		t.Fatalf("loopback metrics listener with roster: %v", err)
	}
	if err := validateMetricsListener("0.0.0.0:19091", true); err == nil {
		t.Fatal("non-loopback metrics listener was accepted")
	}
	if err := validateMetricsListener("127.0.0.1:19091", false); err == nil ||
		!strings.Contains(err.Error(), "WORK_METRICS_ORGS") {
		t.Fatalf("missing roster error = %v, want WORK_METRICS_ORGS", err)
	}
}
