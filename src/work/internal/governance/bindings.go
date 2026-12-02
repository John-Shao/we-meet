package governance

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/we-meet/work/internal/host"
)

// hostBindingResolver is immutable for a Pass. Only hostBoundary consumes it.
type hostBindingResolver struct {
	bindings map[string]HostBinding
}

func resolveHostBindings(configuredOrgs []string, snapshot []HostBinding) (*hostBindingResolver, error) {
	configured := make(map[string]struct{}, len(configuredOrgs))
	for _, orgID := range configuredOrgs {
		configured[orgID] = struct{}{}
	}
	resolver := &hostBindingResolver{bindings: make(map[string]HostBinding, len(snapshot))}
	seen := make(map[string]struct{}, len(snapshot))
	hostOrgs := make(map[uuid.UUID]string)
	for i, binding := range snapshot {
		workOrgID := binding.WorkOrgID
		if strings.TrimSpace(workOrgID) == "" || len(workOrgID) > 128 || strings.ContainsRune(workOrgID, '\x00') {
			return nil, fmt.Errorf("binding %d has invalid work_org_id %q", i, workOrgID)
		}
		if _, ok := configured[workOrgID]; !ok && binding.Scope == "mapped" {
			return nil, fmt.Errorf("mapped binding for %q is absent from configured Work org inventory", workOrgID)
		}
		if _, exists := seen[workOrgID]; exists {
			return nil, fmt.Errorf("duplicate binding for Work org %q", workOrgID)
		}
		seen[workOrgID] = struct{}{}
		if strings.TrimSpace(binding.Provenance) == "" || len(binding.Provenance) > 512 || binding.Revision == nil || *binding.Revision < 1 {
			return nil, fmt.Errorf("binding for %q has invalid provenance or revision", workOrgID)
		}
		switch binding.Scope {
		case "mapped":
			if binding.HostOrgID == nil || *binding.HostOrgID == uuid.Nil {
				return nil, fmt.Errorf("mapped binding for %q has no Host UUID", workOrgID)
			}
			if other, exists := hostOrgs[*binding.HostOrgID]; exists {
				return nil, fmt.Errorf("Work orgs %q and %q share Host UUID %s", other, workOrgID, binding.HostOrgID)
			}
			hostOrgs[*binding.HostOrgID] = workOrgID
		case "unmapped":
			if binding.HostOrgID != nil {
				return nil, fmt.Errorf("unmapped binding for %q has a non-null Host UUID", workOrgID)
			}
		default:
			return nil, fmt.Errorf("binding for %q has invalid governance_scope %q", workOrgID, binding.Scope)
		}
		if _, configuredOrg := configured[workOrgID]; configuredOrg {
			resolver.bindings[workOrgID] = binding
		}
	}
	for _, orgID := range configuredOrgs {
		if _, exists := resolver.bindings[orgID]; !exists {
			return nil, fmt.Errorf("missing binding for configured Work org %q", orgID)
		}
	}
	return resolver, nil
}

// HostBoundary is the only path that translates a Work org to a Host UUID.
// Cursor, deduplication, gap and audit identity continue to use workOrgID.
type HostBoundary interface {
	ListGovernanceEvents(ctx context.Context, workOrgID string, afterEventSeq int64, limit int, correlationID string) (host.GovernancePage, error)
}

type hostBoundary struct {
	source   Source
	resolver *hostBindingResolver
}

func (b *hostBoundary) ListGovernanceEvents(
	ctx context.Context, workOrgID string, afterEventSeq int64, limit int, correlationID string,
) (host.GovernancePage, error) {
	if b == nil || b.resolver == nil || b.source == nil {
		return host.GovernancePage{}, &StoreError{Code: "governance_binding_snapshot_invalid", Message: "Host boundary is unconfigured"}
	}
	binding, exists := b.resolver.bindings[workOrgID]
	if !exists {
		return host.GovernancePage{}, &StoreError{Code: "governance_binding_missing", Message: fmt.Sprintf("no binding for Work org %q", workOrgID)}
	}
	if binding.Scope != "mapped" || binding.HostOrgID == nil || *binding.HostOrgID == uuid.Nil {
		return host.GovernancePage{}, &StoreError{Code: "governance_host_org_unmapped", Message: fmt.Sprintf("Work org %q is unmapped", workOrgID)}
	}
	return b.source.ListGovernanceEvents(ctx, binding.HostOrgID.String(), afterEventSeq, limit, correlationID)
}
