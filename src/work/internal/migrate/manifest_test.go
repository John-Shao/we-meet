package migrate

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	embedded "github.com/we-meet/work/migrations"
)

// publishedIncrements is the chain as published. The list is the assertion: a
// new increment adds exactly one line here, instead of leaving a count and a
// per-index name list that drift apart the moment either side is forgotten.
var publishedIncrements = []string{
	"0003_directory_absence",
	"0004_outbox_task_event_kind",
	"0005_run_workflow_id",
	"0006_org_policy_quota_provision",
	"0007_org_provision_backfill",
	"0008_quota_directory_usage_hardening",
	"0009_runtime_execution_dispatch_gate",
	"0010_runtime_capability",
	"0011_content_reference",
	"0012_content_slot",
	"0013_model_request_dispatch_consume",
	"0014_advance_binding_reads",
	"0015_snapshot_revision",
	"0016_reconcile_rejected_receipt",
	"0017_r0b_transition_authority",
	"0018_r0b_governance_authority",
	"0019_r0b_deny_lifecycle",
	"0020_r0b_local_execution_policy",
	"0021_r0b_operation_resolution",
	"0022_org_execution_reason_split",
	"0023_operator_entitlement_and_intents",
	"0024_provider_probe_grant",
	"0025_provider_config_conflict_detail",
	"0026_audit_export_org_gate",
	"0027_governance_receipt_payload_binding",
	"0028_runtime_execution_lease_takeover",
	"0029_terminal_reservation_release",
	"0030_durable_receipt_head_commit",
	"0031_audit_export_stale_lease_discovery",
	"0032_content_ref_reads_for_orphan_report",
	"0033_list_content_refs_full_ref_coverage",
	"0034_restore_function_security_definer",
	"0035_release_restriction_single_writer",
	"0036_audit_export_content_prefetch",
	"0037_fix_epoch_deduplication",
	"0038_revert_epoch_deduplication_overloads",
	"0039_mass_absence_epoch_dedup",
	"0040_device_identity_and_workspace_grants",
	"0041_local_run_orchestration",
	"0042_local_actions_receipts_finish",
	"0043_local_artifact_replica_finalize",
	"0044_local_approval_reads",
	"0045_local_acceptance",
	"0046_device_pairing_signature_verify",
	"0047_device_signing_key",
	"0048_device_receipt_signature_verify",
	"0049_pending_device_resolutions",
	"0050_device_checkpoint_binding_watermark",
	"0051_device_lease_renewal_ownership",
	"0052_pending_device_offers",
	"0053_local_run_finish_ownership",
	"0054_local_action_prepare_signature",
	"0055_device_permit_mint_command_claim",
	"0056_device_cancel_face",
	"0057_cancellation_intent_consumer",
	"0058_device_certificate_issuance",
	"0059_device_execution_review",
	"0060_egress_output_recovery",
	"0061_local_finish_cross_session_reconcile",
	"0062_run_history_handback",
	"0063_device_model_execution_usage",
	"0064_resolution_audit_basis",
	"0065_late_success_receipt_reconciles",
	"0066_reconcile_lease_cannot_mint_permit",
	"0067_gap_report_rejects_consumed_interval",
	"0068_governance_cursor_getter",
	"0069_atomic_run_binding_activation",
	"0070_independent_model_result_reconciliation",
	"0071_supersede_limit_waiting_input",
	"0072_run_supersede_budgets",
	"0073_governance_cursor_seat_write_permission",
	"0074_grant_succession_proof_verification",
	"0075_approval_decision_proof_verification",
	"0076_user_version_signing_key",
	"0077_local_approval_readonly_scope",
	"0078_possession_proof_signing_key",
	"0079_permit_destination_refusal_cancels",
	"0080_local_preview_facts",
	"0081_local_task_submission",
	"0082_local_approval_ttl",
	"0083_local_destination_facts",
	"0084_device_resume_offers",
	"0085_execution_profile_binding",
	"0086_configuration_probe_submission",
	"0087_configuration_probe_offer",
	"0088_configuration_probe_grant",
	"0089_device_model_probe_preview_refresh",
	"0090_device_model_probe_status",
	"0091_signed_offer_resource_limits",
	"0092_execution_profile_resource_bounds",
	"0093_execution_profile_activation",
	"0094_device_model_binding_target_policy",
	"0095_execution_profile_revoke",
	"0096_execution_profile_list",
	"0097_active_execution_profile",
	"0098_resume_checkpoint_progress",
	"0099_task_delete_content_references",
	"0100_egress_rejection_recovery",
	"0101_content_object_lifecycle",
	"0102_content_object_rekey",
	"0103_host_org_binding",
}

func TestEmbeddedManifestLoads(t *testing.T) {
	manifest, err := LoadManifest(embedded.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Baseline) != 2 {
		t.Fatalf("baseline entries = %d, want 2", len(manifest.Baseline))
	}
	if manifest.Baseline[1].Name != "0002_initial_r0a_schema" {
		t.Fatalf("baseline name = %q", manifest.Baseline[1].Name)
	}
	if len(manifest.Increments) != len(publishedIncrements) {
		var names []string
		for _, migration := range manifest.Increments {
			names = append(names, migration.Name)
		}
		t.Fatalf("increments = %d, want %d: %v", len(manifest.Increments),
			len(publishedIncrements), names)
	}
	for i, name := range publishedIncrements {
		if manifest.Increments[i].Name != name {
			t.Fatalf("increment %d name = %q, want %q", i, manifest.Increments[i].Name, name)
		}
	}
}

// TestManifestCoversEveryIncrementFile closes the direction the list above cannot see.
// publishedIncrements asserts the manifest carries what it names; it says nothing about a
// .sql file that was dropped into increments/ and never registered. Such a file is not
// "not yet applied" - nothing applies it, because both the runner and testpg take their
// order of operations from manifest.json, so the schema it describes exists only in the
// head of whoever wrote it.
func TestManifestCoversEveryIncrementFile(t *testing.T) {
	manifest, err := LoadManifest(embedded.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, migration := range manifest.Increments {
		listed[migration.File] = true
	}
	entries, err := fs.ReadDir(embedded.FS, "increments")
	if err != nil {
		t.Fatal(err)
	}
	var unlisted []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		if path := "increments/" + entry.Name(); !listed[path] {
			unlisted = append(unlisted, path)
		}
	}
	if len(unlisted) > 0 {
		t.Fatalf("increment files with no manifest entry, so nothing would ever apply them: %s",
			strings.Join(unlisted, ", "))
	}
}

func TestManifestRejectsModifiedPublishedBody(t *testing.T) {
	files, manifest := testManifest(t)
	files["baseline/schema.sql"] = &fstest.MapFile{Data: []byte("SELECT 2;")}
	writeManifest(t, files, manifest)
	_, err := LoadManifest(files, ".")
	assertCode(t, err, "published_migration_modified")
}

func TestManifestRejectsNonMonotonicVersions(t *testing.T) {
	files, manifest := testManifest(t)
	manifest.Increments = []Migration{{
		Version: 2, Name: "duplicate", Kind: "increment", File: "increment.sql",
		Checksum: checksumBytes([]byte("SELECT 1;")), Transactional: true, Executable: true,
		Catalog: "baseline/catalog.json", CatalogChecksum: checksumBytes([]byte("{}")),
	}}
	files["increment.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	writeManifest(t, files, manifest)
	_, err := LoadManifest(files, ".")
	assertCode(t, err, "manifest_invalid")
}

func TestManifestRequiresIncrementCatalog(t *testing.T) {
	files, manifest := testManifest(t)
	manifest.Increments = []Migration{{
		Version: 3, Name: "no-catalog", Kind: "increment", File: "increment.sql",
		Checksum: checksumBytes([]byte("SELECT 1;")), Transactional: true, Executable: true,
	}}
	files["increment.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	writeManifest(t, files, manifest)
	_, err := LoadManifest(files, ".")
	assertCode(t, err, "manifest_invalid")
}

func TestManifestRequiresNamedProtocolForNonTransactionalIncrement(t *testing.T) {
	files, manifest := testManifest(t)
	manifest.Increments = []Migration{{
		Version: 3, Name: "concurrent-index", Kind: "increment", File: "increment.sql",
		Checksum: checksumBytes([]byte("SELECT 1;")), Transactional: false, Executable: true,
		Catalog: "baseline/catalog.json", CatalogChecksum: checksumBytes([]byte("{}")),
	}}
	files["increment.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	writeManifest(t, files, manifest)
	_, err := LoadManifest(files, ".")
	assertCode(t, err, "manifest_invalid")
}

func TestCatalogForVersionUsesAppliedCheckpoint(t *testing.T) {
	files, manifest := testManifest(t)
	manifest.Increments = []Migration{{
		Version: 3, Name: "third", Kind: "increment", File: "increment.sql",
		Checksum: checksumBytes([]byte("SELECT 1;")), Transactional: true, Executable: true,
		Catalog: "baseline/catalog.json", CatalogChecksum: checksumBytes([]byte("{}")),
	}}
	files["increment.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	writeManifest(t, files, manifest)
	loaded, err := LoadManifest(files, ".")
	if err != nil {
		t.Fatal(err)
	}
	path, _, err := loaded.CatalogForVersion(3)
	if err != nil {
		t.Fatal(err)
	}
	if path != "baseline/catalog.json" {
		t.Fatalf("catalog path = %q", path)
	}
}

func testManifest(t *testing.T) (fstest.MapFS, Manifest) {
	t.Helper()
	roles := []byte("SELECT 1;")
	schema := []byte("SELECT 1;")
	catalog := []byte("{}")
	files := fstest.MapFS{
		"baseline/roles.sql":    &fstest.MapFile{Data: roles},
		"baseline/schema.sql":   &fstest.MapFile{Data: schema},
		"baseline/catalog.json": &fstest.MapFile{Data: catalog},
	}
	manifest := Manifest{
		SchemaVersion:   1,
		LedgerTable:     "work.schema_migration",
		Catalog:         "baseline/catalog.json",
		CatalogChecksum: checksumBytes(catalog),
		Baseline: []Migration{
			{
				Version: 1, Name: "0001_roles", Kind: "precondition", File: "baseline/roles.sql",
				Checksum: checksumBytes(roles), Transactional: true, Executable: false,
			},
			{
				Version: 2, Name: "0002_schema", Kind: "baseline", File: "baseline/schema.sql",
				Checksum: checksumBytes(schema), Transactional: true, Executable: true,
			},
		},
	}
	writeManifest(t, files, manifest)
	return files, manifest
}

func writeManifest(t *testing.T, files fstest.MapFS, manifest Manifest) {
	t.Helper()
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	files["manifest.json"] = &fstest.MapFile{Data: body}
}

func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	var migrationError *Error
	if !errors.As(err, &migrationError) {
		t.Fatalf("error = %v, want *Error %s", err, code)
	}
	if migrationError.Code != code {
		t.Fatalf("error code = %q, want %q", migrationError.Code, code)
	}
}
