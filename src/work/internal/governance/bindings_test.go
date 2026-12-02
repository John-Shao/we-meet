package governance

import (
	"context"
	"errors"
	"io"
	"log"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/we-meet/work/internal/host"
)

func TestPassRejectsInvalidBindingSnapshotsBeforeAnyWork(t *testing.T) {
	hostA := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	hostB := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	revision := int64(1)
	mapped := mappedBinding("org_1", hostA)
	unmapped := HostBinding{WorkOrgID: "org_2", Scope: "unmapped", Provenance: "operator:test", Revision: &revision}
	cases := []struct {
		name     string
		bindings []HostBinding
		err      error
	}{
		{name: "snapshot read error", err: errors.New("database unavailable")},
		{name: "empty snapshot"},
		{name: "missing configured org", bindings: []HostBinding{mapped}},
		{name: "duplicate work org", bindings: []HostBinding{mapped, mapped, unmapped}},
		{name: "extra binding", bindings: []HostBinding{mapped, mappedBinding("org_other", hostB)}},
		{name: "invalid scope", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "MAPPED", Provenance: "p", Revision: &revision}}},
		{name: "mapped null UUID", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "mapped", Provenance: "p", Revision: &revision}}},
		{name: "mapped nil UUID", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "mapped", HostOrgID: &uuid.Nil, Provenance: "p", Revision: &revision}}},
		{name: "unmapped nonnull UUID", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "unmapped", HostOrgID: &hostA, Provenance: "p", Revision: &revision}}},
		{name: "duplicate host UUID", bindings: []HostBinding{mapped, mappedBinding("org_2", hostA)}},
		{name: "missing provenance", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "mapped", HostOrgID: &hostA, Revision: &revision}}},
		{name: "missing revision", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "mapped", HostOrgID: &hostA, Provenance: "p"}}},
		{name: "negative revision", bindings: []HostBinding{{WorkOrgID: "org_1", Scope: "mapped", HostOrgID: &hostA, Provenance: "p", Revision: int64Ptr(-1)}}},
		{name: "empty work org", bindings: []HostBinding{{WorkOrgID: " ", Scope: "unmapped", Provenance: "p", Revision: &revision}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := &fakeSource{}
			store := &fakeStore{bindings: tc.bindings, bindingErr: tc.err}
			puller, err := New(source, store, Config{Orgs: []string{"org_1", "org_2"}}, log.New(io.Discard, "", 0))
			if err != nil {
				t.Fatal(err)
			}
			report, err := puller.Pass(context.Background())
			if err == nil || !strings.Contains(err.Error(), "governance_binding_snapshot_invalid") {
				t.Fatalf("error = %v, want binding snapshot failure", err)
			}
			if !report.Failed() || report.OrgsFailed != 2 || len(report.Errors) != 2 || report.OrgsApplied != 0 {
				t.Fatalf("report = %#v", report)
			}
			if len(source.calls) != 0 || store.cursorReads != 0 || len(store.calls) != 0 || store.gapCalls != 0 {
				t.Fatalf("invalid snapshot caused side effects: source=%#v store=%#v", source.calls, store)
			}
			if store.bindingLoads != 1 {
				t.Fatalf("snapshot loads = %d, want 1", store.bindingLoads)
			}
		})
	}
}

func TestPassUnmappedOrgsSkipHostAndCursorWithoutInventingEvents(t *testing.T) {
	revision := int64(7)
	store := &fakeStore{bindings: []HostBinding{
		{WorkOrgID: "org_1", Scope: "unmapped", Provenance: "operator:pending", Revision: &revision},
		{WorkOrgID: "org_2", Scope: "unmapped", Provenance: "operator:pending", Revision: &revision},
	}}
	source := &fakeSource{}
	puller, err := New(source, store, Config{Orgs: []string{"org_1", "org_2"}}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	report, err := puller.Pass(context.Background())
	if err != nil || report.Failed() || report.OrgsTotal != 2 || report.OrgsUnmapped != 2 || report.OrgsApplied != 0 {
		t.Fatalf("report = %#v, error = %v", report, err)
	}
	if len(report.Unmapped) != 2 || report.Unmapped[0].WorkOrgID != "org_1" || report.Unmapped[0].Status != "unmapped" || report.Unmapped[0].Reason == "" {
		t.Fatalf("unmapped status = %#v", report.Unmapped)
	}
	if report.EventsConsumed != 0 || report.DenysReleased != 0 || store.cursorReads != 0 || len(source.calls) != 0 || len(store.calls) != 0 {
		t.Fatalf("unmapped pass invented work: %#v", report)
	}
}

func TestResolverAllowsUnmappedBindingsOutsideConfiguredSubset(t *testing.T) {
	resolver, err := resolveHostBindings([]string{"org_1"}, []HostBinding{
		{WorkOrgID: "org_1", Scope: "unmapped", Provenance: "p", Revision: int64Ptr(1)},
		{WorkOrgID: "org_other", Scope: "unmapped", Provenance: "p", Revision: int64Ptr(1)},
	})
	if err != nil || len(resolver.bindings) != 1 {
		t.Fatalf("resolver = %#v, error = %v", resolver, err)
	}
}

func TestPassLoadsOneSnapshotAndTranslatesOnlyHostBoundary(t *testing.T) {
	hostOrgID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	source := &fakeSource{pages: map[int64]host.GovernancePage{0: {LatestEventSeq: 0}}}
	store := &fakeStore{
		bindings: []HostBinding{mappedBinding("org_1", hostOrgID)}, hasCursor: true,
	}
	puller := newTestPuller(t, source, store)
	for pass := 0; pass < 2; pass++ {
		report, err := puller.Pass(context.Background())
		if err != nil || report.Failed() {
			t.Fatalf("pass %d: report=%#v error=%v", pass, report, err)
		}
	}
	if store.bindingLoads != 2 {
		t.Fatalf("snapshot loads = %d, want one per Pass", store.bindingLoads)
	}
	if !reflect.DeepEqual(source.orgCalls, []string{hostOrgID.String(), hostOrgID.String()}) {
		t.Fatalf("Host org calls = %#v", source.orgCalls)
	}
	if !reflect.DeepEqual(store.orgCalls, []string{"org_1", "org_1"}) {
		t.Fatalf("cursor identity = %#v, want Work org", store.orgCalls)
	}
}

func TestPassPreservesWorkOrgCursorAndGapIdentity(t *testing.T) {
	hostOrgID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	gap := &host.GovernanceGap{FromSeq: 3, ToSeqExclusive: 4, Coverage: "enumerated", SeatEvents: []byte(`[]`)}
	source := &fakeSource{pages: map[int64]host.GovernancePage{
		3: {LatestEventSeq: 4, Gap: gap},
	}}
	reportID := "report_1"
	store := &fakeStore{
		bindings: []HostBinding{mappedBinding("org_1", hostOrgID)}, hasCursor: true, cursor: 3,
		gapResult: Result{GapReportID: &reportID},
	}
	report, err := newTestPuller(t, source, store).Pass(context.Background())
	if err != nil || !report.Failed() || report.OrgsGapped != 1 {
		t.Fatalf("report=%#v error=%v", report, err)
	}
	if !reflect.DeepEqual(store.gapOrgCalls, []string{"org_1"}) || !reflect.DeepEqual(store.orgCalls, []string{"org_1"}) {
		t.Fatalf("Work org identity lost: gap=%#v cursor=%#v", store.gapOrgCalls, store.orgCalls)
	}
	if !reflect.DeepEqual(source.calls, []int64{3}) {
		t.Fatalf("Host cursor = %#v", source.calls)
	}
}

func TestHostBoundaryRejectsUnknownAndUnmappedWorkOrgs(t *testing.T) {
	hostOrgID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	resolver, err := resolveHostBindings([]string{"org_1", "org_2"}, []HostBinding{
		mappedBinding("org_1", hostOrgID),
		{WorkOrgID: "org_2", Scope: "unmapped", Provenance: "p", Revision: int64Ptr(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{}
	boundary := &hostBoundary{source: source, resolver: resolver}
	for _, orgID := range []string{"org_2", "org_unknown"} {
		if _, err := boundary.ListGovernanceEvents(context.Background(), orgID, 0, 100, ""); err == nil {
			t.Fatalf("Host call for %q succeeded", orgID)
		}
	}
	if len(source.calls) != 0 {
		t.Fatalf("Host calls = %#v", source.calls)
	}
}

func int64Ptr(value int64) *int64 { return &value }
