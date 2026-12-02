#!/usr/bin/env bash
# Read-only acceptance checks for rollout-r0a-0027.sh.
#
#   sudo ./verify-r0a-0027.sh "2026-11-03 00:00:00"
#
# Prints the ledger, the rejection-reconcile command identity and privileges,
# unit states, listeners, directory freshness, workflow switches, journal
# warnings since the rollout and leftover artifacts. It never writes to the
# database, env files or systemd units.
set -uo pipefail

verify_governance_client_cert() {
  local cert="$1" key="$2" ca="$3" expected_cn="$4"
  local subject cert_pub key_pub ca_subject issuer
  if [[ ! -r "$cert" || ! -r "$key" || ! -r "$ca" ]]; then
    echo "governance client cert/key/CA must be readable" >&2
    return 1
  fi
  subject="$(openssl x509 -in "$cert" -noout -subject -nameopt RFC2253 2>/dev/null)" || {
    echo "governance client certificate is not valid PEM/DER" >&2
    return 1
  }
  if ! grep -Eq '(^|[=,])CN='"$expected_cn"'([,]|$)' <<<"$subject"; then
    echo "governance client certificate CN must be $expected_cn" >&2
    return 1
  fi
  ca_subject="$(openssl x509 -in "$ca" -noout -subject -nameopt RFC2253 2>/dev/null)" || {
    echo "governance client CA is not valid PEM/DER" >&2
    return 1
  }
  issuer="$(openssl x509 -in "$cert" -noout -issuer -nameopt RFC2253 2>/dev/null)" || {
    echo "governance client certificate issuer is unreadable" >&2
    return 1
  }
  if [[ "${ca_subject#subject=}" != "${issuer#issuer=}" ]]; then
    echo "governance client certificate must be issued directly by the configured client CA" >&2
    return 1
  fi
  if ! openssl x509 -in "$cert" -noout -ext extendedKeyUsage 2>/dev/null | grep -q 'TLS Web Client Authentication'; then
    echo "governance client certificate must carry clientAuth EKU" >&2
    return 1
  fi
  if ! openssl verify -CAfile "$ca" -purpose sslclient "$cert" >/dev/null 2>&1; then
    echo "governance client certificate failed CA, validity or clientAuth purpose verification" >&2
    return 1
  fi
  cert_pub="$(openssl x509 -in "$cert" -pubkey -noout 2>/dev/null | openssl pkey -pubin -outform DER 2>/dev/null | openssl dgst -sha256 2>/dev/null)" || cert_pub=""
  key_pub="$(openssl pkey -in "$key" -passin pass: -pubout -outform DER 2>/dev/null | openssl dgst -sha256 2>/dev/null)" || key_pub=""
  if [[ -z "$cert_pub" || "$cert_pub" != "$key_pub" ]]; then
    echo "governance client private key does not match the certificate" >&2
    return 1
  fi
}

if [[ "${1:-}" == "--verify-governance-client" ]]; then
  shift
  if [[ $# -ne 4 ]]; then
    echo "usage: $0 --verify-governance-client CERT KEY CA EXPECTED_CN" >&2
    exit 2
  fi
  if verify_governance_client_cert "$@"; then
    echo "work_governance_client_cert=true"
    exit 0
  fi
  echo "work_governance_client_cert=FALSE" >&2
  exit 1
fi

if [[ "$(id -u)" -ne 0 ]]; then
  echo "run as root" >&2
  exit 1
fi

SINCE="${1:-2026-11-03 00:00:00}"

# Every acceptance verdict is printed as `label=value`; a value of FALSE or MISSING is the check
# answering "no", and the script used to exit 0 regardless. That made it a transcript to read,
# not an acceptance check: a caller in a Makefile or a runbook step could not tell a green host
# from one that failed every probe. Counted here and turned into the exit status at the end.
FAILURES=0

verify_scan_org_coverage() {
  local label="$1" env_file="$2" knob="$3"
  local configured database configured_sorted database_sorted duplicates lines
  local valid=true
  if [[ ! -r "$env_file" ]]; then
    printf '%s_org_coverage=FALSE\n' "$label"
    echo "  $env_file is missing or unreadable" >&2
    FAILURES=$((FAILURES + 1))
    return
  fi
  lines="$(grep -c "^${knob}=" "$env_file" || true)"
  configured="$(grep "^${knob}=" "$env_file" | tail -1 | cut -d= -f2-)"
  if [[ "$lines" != "1" ]]; then
    valid=false
  fi
  configured="${configured#"${configured%%[![:space:]\"\']*}"}"
  configured="${configured%"${configured##*[![:space:]\"\']}"}"
  if ! database="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c 'select id from work.org')"; then
    printf '%s_org_coverage=FALSE\n' "$label"
    echo "  could not read work.org for $label coverage" >&2
    FAILURES=$((FAILURES + 1))
    return
  fi
  configured_sorted="$(printf '%s\n' "$configured" | tr '[:space:]' '\n' | sed '/^$/d' | LC_ALL=C sort)"
  database_sorted="$(printf '%s\n' "$database" | sed '/^$/d' | LC_ALL=C sort)"
  duplicates="$(printf '%s\n' "$configured_sorted" | uniq -d)"
  if [[ -z "$configured_sorted" || -n "$duplicates" || "$configured_sorted" != "$database_sorted" ]]; then
    valid=false
  fi
  if [[ "$valid" == true ]]; then
    printf '%s_org_coverage=true\n' "$label"
  else
    printf '%s_org_coverage=FALSE\n' "$label"
    printf '  %s must contain every work.org id exactly once; configured=%s directory=%s\n' \
      "$knob" "$(printf '%s\n' "$configured_sorted" | wc -l)" \
      "$(printf '%s\n' "$database_sorted" | wc -l)" >&2
    FAILURES=$((FAILURES + 1))
  fi
}

read_env_exact() {
  local env_file="$1" key="$2" lines value
  lines="$(grep -c "^${key}=" "$env_file" || true)"
  if [[ "$lines" != "1" ]]; then
    echo "  $key must appear exactly once in $env_file (found $lines)" >&2
    return 1
  fi
  value="$(grep "^${key}=" "$env_file" | tail -1 | cut -d= -f2-)"
  value="${value#"${value%%[![:space:]\"\']*}"}"
  value="${value%"${value##*[![:space:]\"\']}"}"
  printf '%s' "$value"
}

verify_governance_bindings() {
  local env_file="$1" orgs="$2" configured_hosts="$3"
  local configured_sorted duplicates invalid probe valid=true
  configured_sorted="$(printf '%s\n' "$configured_hosts" | tr '[:space:]' '\n' | sed '/^$/d' | tr '[:upper:]' '[:lower:]' | LC_ALL=C sort)"
  duplicates="$(printf '%s\n' "$configured_sorted" | uniq -d)"
  invalid="$(printf '%s\n' "$configured_sorted" | grep -Eiv '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' || true)"
  if [[ -z "$configured_sorted" || -n "$duplicates" || -n "$invalid" ]]; then
    echo "  WORK_GOVERNANCE_HOST_ORGS must be a non-empty list of distinct Host organization UUIDs" >&2
    echo "  Work organization ids are not Host ids; unmapped Work orgs are not inferred into this list" >&2
    [[ -z "$duplicates" ]] || { echo "  duplicate configured Host UUIDs: $duplicates" >&2; }
    [[ -z "$invalid" ]] || { echo "  configured values that are not UUIDs: $invalid" >&2; }
    valid=false
  fi
  if ! probe="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c "select json_build_object(
    'complete', v.complete, 'org_count', v.org_count, 'binding_count', v.binding_count,
    'mapped_count', v.mapped_count, 'unmapped_count', v.unmapped_count,
    'duplicate_host_count', v.duplicate_host_count, 'missing_binding_count', v.missing_binding_count,
    'invalid_shape_count', v.invalid_shape_count,
    'bindings', coalesce((select json_agg(json_build_object('work_org_id', b.work_org_id, 'host_org_id', b.host_org_id)
      order by b.work_org_id, b.host_org_id) from work.governance_host_bindings() b), '[]'::json)) -- schema-ref-exempt: set-returning binding snapshot
    from work.verify_host_org_bindings((SELECT array_agg(id ORDER BY id) FROM work.org)) v -- schema-ref-exempt: set-returning verifier
" 2>/dev/null)"; then
    echo "  could not verify Work org <-> Host UUID bindings" >&2
    valid=false
  fi
  if [[ "$valid" == true ]]; then
    if ! WORK_GOVERNANCE_BINDING_PROBE="$probe" WORK_GOVERNANCE_CONFIGURED_HOSTS="$configured_sorted" \
      WORK_GOVERNANCE_CONFIGURED_WORKS="$(printf '%s\n' "$orgs" | tr '[:space:]' '\n' | sed '/^$/d' | LC_ALL=C sort)" python3 - <<'PYEOF'
import json, os, sys

def fail(message):
    print('  ' + message, file=sys.stderr)
    sys.exit(1)

try:
    probe = json.loads(os.environ['WORK_GOVERNANCE_BINDING_PROBE'])
except (ValueError, TypeError):
    fail('Work org <-> Host UUID binding probe did not return valid JSON')
if not isinstance(probe, dict):
    fail('Work org <-> Host UUID binding probe must return a JSON object')
for key in ('complete', 'org_count', 'binding_count', 'mapped_count', 'unmapped_count',
            'duplicate_host_count', 'missing_binding_count', 'invalid_shape_count', 'bindings'):
    if key not in probe:
        fail('Work org <-> Host UUID binding probe is missing ' + key)
if probe['complete'] is not True:
    fail('work.verify_host_org_bindings(text[]) must report complete=true')
for key in ('org_count', 'binding_count', 'mapped_count', 'unmapped_count',
            'duplicate_host_count', 'missing_binding_count', 'invalid_shape_count'):
    if type(probe[key]) is not int or probe[key] < 0:
        fail('Work org <-> Host UUID binding count is invalid: ' + key)
for key in ('duplicate_host_count', 'missing_binding_count', 'invalid_shape_count'):
    if probe[key] != 0:
        fail('work.verify_host_org_bindings(text[]) reported ' + key + '=' + str(probe[key]))
if probe['binding_count'] != probe['org_count']:
    fail('binding_count must equal org_count; every Work org must have an explicit mapping row (possibly unmapped)')
if probe['mapped_count'] + probe['unmapped_count'] != probe['org_count']:
    fail('mapped_count plus unmapped_count must equal org_count')
bindings = probe['bindings']
if not isinstance(bindings, list) or len(bindings) != probe['binding_count']:
    fail('binding projection row count does not equal binding_count')
work_ids, host_ids = [], []
for binding in bindings:
    if not isinstance(binding, dict) or not isinstance(binding.get('work_org_id'), str) or not binding['work_org_id']:
        fail('binding projection contains an invalid Work org id')
    work_ids.append(binding['work_org_id'])
    host_id = binding.get('host_org_id')
    if host_id is not None and not isinstance(host_id, str):
        fail('binding projection contains an invalid Host org id')
    if host_id:
        host_ids.append(host_id.lower())
if len(work_ids) != len(set(work_ids)):
    fail('binding projection contains duplicate Work org ids')
if sorted(work_ids) != sorted(os.environ['WORK_GOVERNANCE_CONFIGURED_WORKS'].splitlines()):
    fail('binding Work org ids must exactly match WORK_GOVERNANCE_ORGS')
if len(host_ids) != len(set(host_ids)):
    fail('binding projection contains duplicate Host org UUIDs')
if len(host_ids) != probe['mapped_count'] or sorted(host_ids) != sorted(os.environ['WORK_GOVERNANCE_CONFIGURED_HOSTS'].splitlines()):
    fail('mapped Host UUIDs must exactly match WORK_GOVERNANCE_HOST_ORGS')
print('governance Host binding coverage: orgs=%d bindings=%d mapped=%d unmapped=%d exact match' % (
    probe['org_count'], probe['binding_count'], probe['mapped_count'], probe['unmapped_count']))
PYEOF
    then
      valid=false
    fi
  fi
  if [[ "$valid" == true ]]; then
    echo "work_governance_host_bindings=true"
  else
    echo "work_governance_host_bindings=FALSE"
    FAILURES=$((FAILURES + 1))
  fi
}

psql_ro() {
  # ON_ERROR_STOP turns a SQL error into a non-zero exit: without it a broken check printed
  # its ERROR line and the script went on looking green (found 2026-11-05 - the parity query
  # below had been erroring since it was written, and "missing: none" was never its output).
  local out status
  out="$(runuser -u postgres -- psql -v ON_ERROR_STOP=1 -d work -Atc "$1")"
  status=$?
  [[ -n "$out" ]] && printf '%s\n' "$out"
  if [[ "$status" -ne 0 ]]; then
    # A check that could not run has not passed; counting it would be wrong in the other
    # direction (a silent green), so it counts as a failure with the reason printed.
    printf '  ^^ check failed: psql exited %d\n' "$status"
    FAILURES=$((FAILURES + 1))
    return 0
  fi
  if grep -qE '(^|[^A-Za-z])(FALSE|MISSING)([^A-Za-z]|$)' <<<"$out"; then
    printf '  ^^ check failed: verdict above reads FALSE/MISSING\n'
    FAILURES=$((FAILURES + 1))
  fi
  return 0
}

echo "== host =="
hostname
date -u +%FT%TZ

echo
echo "== ledger =="
psql_ro "select version || ' ' || name from work.schema_migration order by version"
psql_ro "select 'rows=' || count(*) || ' max=' || coalesce(max(version), 0) from work.schema_migration"
psql_ro "select '0027=' || coalesce((select name from work.schema_migration where version = 27), 'MISSING')"
psql_ro "select '0028=' || coalesce((select name from work.schema_migration where version = 28), 'MISSING')"
# Every increment in the list has to be recorded by name as well as by number: a database that
# reached the chain head through some other sequence of files would otherwise look fine.
psql_ro "select 'missing rows against the list this script ships: ' || coalesce(string_agg(expected.version || ':' || expected.name, ', '), 'none (all present)') from (values
  (17, '0017_r0b_transition_authority'), (18, '0018_r0b_governance_authority'),
  (19, '0019_r0b_deny_lifecycle'), (20, '0020_r0b_local_execution_policy'),
  (21, '0021_r0b_operation_resolution'), (22, '0022_org_execution_reason_split'),
  (23, '0023_operator_entitlement_and_intents'), (24, '0024_provider_probe_grant'),
  (25, '0025_provider_config_conflict_detail'), (26, '0026_audit_export_org_gate'),
  (27, '0027_governance_receipt_payload_binding'),
  (28, '0028_runtime_execution_lease_takeover'),
  (29, '0029_terminal_reservation_release'),
  (30, '0030_durable_receipt_head_commit'),
  (31, '0031_audit_export_stale_lease_discovery'),
  (32, '0032_content_ref_reads_for_orphan_report'),
  (33, '0033_list_content_refs_full_ref_coverage'),
  (34, '0034_restore_function_security_definer'),
  (35, '0035_release_restriction_single_writer'),
  (36, '0036_audit_export_content_prefetch'),
  (37, '0037_fix_epoch_deduplication'),
  (38, '0038_revert_epoch_deduplication_overloads'),
  (39, '0039_mass_absence_epoch_dedup'),
  (40, '0040_device_identity_and_workspace_grants'),
  (41, '0041_local_run_orchestration'),
  (42, '0042_local_actions_receipts_finish'),
  (43, '0043_local_artifact_replica_finalize'),
  (44, '0044_local_approval_reads'),
  (45, '0045_local_acceptance'),
  (46, '0046_device_pairing_signature_verify'),
  (47, '0047_device_signing_key'),
  (48, '0048_device_receipt_signature_verify'),
  (49, '0049_pending_device_resolutions'),
  (50, '0050_device_checkpoint_binding_watermark'),
  (51, '0051_device_lease_renewal_ownership'),
  (52, '0052_pending_device_offers'),
  (53, '0053_local_run_finish_ownership'),
  (54, '0054_local_action_prepare_signature'),
  (55, '0055_device_permit_mint_command_claim'),
  (56, '0056_device_cancel_face'),
  (57, '0057_cancellation_intent_consumer'),
  (58, '0058_device_certificate_issuance'),
  (59, '0059_device_execution_review'),
  (60, '0060_egress_output_recovery'),
  (61, '0061_local_finish_cross_session_reconcile'),
  (62, '0062_run_history_handback'),
  (63, '0063_device_model_execution_usage'),
  (64, '0064_resolution_audit_basis'),
  (65, '0065_late_success_receipt_reconciles'),
  (66, '0066_reconcile_lease_cannot_mint_permit'),
  (67, '0067_gap_report_rejects_consumed_interval'),
  (68, '0068_governance_cursor_getter'),
  (69, '0069_atomic_run_binding_activation'),
  (70, '0070_independent_model_result_reconciliation'),
  (71, '0071_supersede_limit_waiting_input'),
  (72, '0072_run_supersede_budgets'),
  (73, '0073_governance_cursor_seat_write_permission'),
  (74, '0074_grant_succession_proof_verification'),
  (75, '0075_approval_decision_proof_verification'),
  (76, '0076_user_version_signing_key'),
  (77, '0077_local_approval_readonly_scope'),
  (78, '0078_possession_proof_signing_key'),
  (79, '0079_permit_destination_refusal_cancels'),
  (80, '0080_local_preview_facts'),
  (81, '0081_local_task_submission'),
  (82, '0082_local_approval_ttl'),
  (83, '0083_local_destination_facts'),
  (84, '0084_device_resume_offers'),
  (85, '0085_execution_profile_binding'),
  (86, '0086_configuration_probe_submission'),
  (87, '0087_configuration_probe_offer'),
  (88, '0088_configuration_probe_grant'),
  (89, '0089_device_model_probe_preview_refresh'),
  (90, '0090_device_model_probe_status'),
  (91, '0091_signed_offer_resource_limits'),
  (92, '0092_execution_profile_resource_bounds'),
  (93, '0093_execution_profile_activation'),
  (94, '0094_device_model_binding_target_policy'),
  (95, '0095_execution_profile_revoke'),
  (96, '0096_execution_profile_list'),
  (97, '0097_active_execution_profile'),
  (98, '0098_resume_checkpoint_progress'),
  (99, '0099_task_delete_content_references'),
  (100, '0100_egress_rejection_recovery'),
  (101, '0101_content_object_lifecycle'),
  (102, '0102_content_object_rekey'),
  (103, '0103_host_org_binding')) expected(version, name)
  left join work.schema_migration m on m.version = expected.version and m.name = expected.name
  where m.version is null"
psql_ro "select 'task_delete_content_references=' || case when
    position('FROM work.content_reference cr' in (select prosrc from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'delete_task_core')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'egress_rejection_recovery=' || case when
    position('rejection_evidence_locator' in (select prosrc from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'stage_egress_output')) > 0
    and position('rejection_evidence_locator' in (select prosrc from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'list_content_refs')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'content_object_lifecycle=' || case when
    to_regclass('work.content_object') is not null
    and (select relrowsecurity and relforcerowsecurity from pg_class where oid = 'work.content_object'::regclass)
    and has_function_privilege('work_worker', 'work.claim_content_shred(text,text,integer,integer)', 'EXECUTE')
    and not has_function_privilege('work_api', 'work.claim_content_shred(text,text,integer,integer)', 'EXECUTE')
    and position('content_shred_lifecycle' in pg_get_functiondef('work.claim_content_shred(text,text,integer,integer)'::regprocedure)) > 0
    and position('work.content_object_has_live_shred_event' in pg_get_functiondef('work.claim_content_shred(text,text,integer,integer)'::regprocedure)) > 0
    and position('work.audit_export' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.input_object' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.artifact_version' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.content_reference' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.runtime_execution' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.dispatch_delivery' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and position('work.operation' in pg_get_functiondef('work.content_object_has_live_holder(text,text)'::regprocedure)) > 0
    and (select count(*) from pg_trigger where tgrelid = 'work.content_object'::regclass and tgname = 'content_object_validate_ref') = 1
    and (select count(*) from pg_trigger where tgname = 'content_object_register_operation') = 1
    then 'true' else 'FALSE' end"
psql_ro "select 'content_object_rekey=' || case when
    has_function_privilege('work_worker', 'work.claim_content_rekey(text,text,integer,integer,integer)', 'EXECUTE')
    and not has_function_privilege('work_api', 'work.claim_content_rekey(text,text,integer,integer,integer)', 'EXECUTE')
    and position('content_rekey' in pg_get_functiondef('work.claim_content_rekey(text,text,integer,integer,integer)'::regprocedure)) > 0
    and position('repair_required' in pg_get_functiondef('work.claim_content_rekey(text,text,integer,integer,integer)'::regprocedure)) > 0
    and position('GREATEST(key_version, p_target_version)' in pg_get_functiondef('work.complete_content_rekey(text,uuid,uuid,bigint,integer)'::regprocedure)) > 0
    and has_function_privilege('work_worker', 'work.retry_content_rekeys(text,text,integer)', 'EXECUTE')
    and has_function_privilege('work_worker', 'work.content_object_rekey_in_progress(text,text)', 'EXECUTE')
    then 'true' else 'FALSE' end"
psql_ro "select 'host_org_binding=' || case when
    to_regclass('work.host_org_binding') is not null
    and (select relrowsecurity and relforcerowsecurity from pg_class where oid = 'work.host_org_binding'::regclass)
    and (select count(*) from pg_policy where polrelid = 'work.host_org_binding'::regclass
      and polname in ('tenant_isolation', 'host_org_binding_owner_read')) = 2
    and not has_table_privilege('work_api', 'work.host_org_binding', 'SELECT')
    and not has_table_privilege('work_worker', 'work.host_org_binding', 'SELECT')
    and not has_table_privilege('work_ops', 'work.host_org_binding', 'SELECT')
    and not exists (select 1 from pg_policy where polrelid = 'work.org'::regclass and polname = 'org_owner_read')
    and has_function_privilege('work_governance_events', 'work.governance_host_bindings()', 'EXECUTE')
    and has_function_privilege('work_governance_events', 'work.lock_governance_host_binding(text,bigint)', 'EXECUTE')
    and has_function_privilege('work_ops', 'work.governance_host_bindings()', 'EXECUTE')
    and has_function_privilege('work_ops', 'work.bind_host_org(text,uuid,text,bigint)', 'EXECUTE')
    and has_function_privilege('work_ops', 'work.mark_host_org_unmapped(text,text,bigint)', 'EXECUTE')
    and has_function_privilege('work_governance_events', 'work.verify_host_org_bindings(text[])', 'EXECUTE')
    and has_function_privilege('work_ops', 'work.verify_host_org_bindings(text[])', 'EXECUTE')
    and position('provisioned_unmapped' in pg_get_functiondef('work.provision_org_defaults(text,text)'::regprocedure)) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'approval_proof_es256=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'approval_decision_signing_key'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and exists (select 1 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'decide_local_approval'
        and position('^[A-Za-z0-9_-]{86}$' in p.prosrc) > 0)
    then 'true' else 'FALSE' end"
psql_ro "select 'user_version_signing_key=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'user_version_signing_key'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and not has_table_privilege('work_api', 'work.device_session', 'SELECT')
    and not has_table_privilege('work_api', 'work.device', 'SELECT')
    then 'true' else 'FALSE' end"
psql_ro "select 'local_preview_facts=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'local_preview_facts'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and has_function_privilege('work_api',
      'work.local_preview_facts(text,text,bigint,uuid,uuid,uuid[],text[],text,text,bigint,text,text,text)', 'EXECUTE')
    and not has_table_privilege('work_api', 'work.device', 'SELECT')
    and not has_table_privilege('work_api', 'work.device_session', 'SELECT')
    and not has_table_privilege('work_api', 'work.workspace_grant', 'SELECT')
    and not has_table_privilege('work_api', 'work.org_policy', 'SELECT')
    then 'true' else 'FALSE' end"
psql_ro "select 'local_destination_facts=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname in ('local_preview_destination_facts', 'local_approval_destination_facts')
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 2
    and has_function_privilege('work_api',
      'work.local_preview_destination_facts(text,text,uuid[])', 'EXECUTE')
    and has_function_privilege('work_api',
      'work.local_approval_destination_facts(text,text,uuid)', 'EXECUTE')
    and not has_table_privilege('work_api', 'work.workspace_grant', 'SELECT')
    and not has_table_privilege('work_api', 'work.local_execution_policy', 'SELECT')
    and not has_table_privilege('work_api', 'work.local_action', 'SELECT')
    then 'true' else 'FALSE' end"
psql_ro "select 'local_task_submission=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'submit_local_task'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and has_function_privilege('work_api',
      'work.submit_local_task(text,text,bigint,text,uuid,text,bigint,text,timestamptz,text,text,text,jsonb,text[],jsonb,jsonb,jsonb)', 'EXECUTE')
    and not has_table_privilege('work_api', 'work.local_submission_intent', 'SELECT')
    and not has_table_privilege('work_api', 'work.device_run_binding', 'SELECT')
    and not has_table_privilege('work_api', 'work.outbox', 'DELETE')
    and position('work.submit_task' in (select prosrc from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'submit_local_task')) > 0
    and position('DELETE FROM work.outbox' in (select prosrc from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'submit_local_task')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_registry=' || case when
    (select count(*) from pg_class c join pg_namespace n on n.oid=c.relnamespace
      where n.nspname='work' and c.relname in
        ('execution_profile_revision','device_model_binding','model_profile_probe')
        and c.relrowsecurity and c.relforcerowsecurity) = 3
    and (select count(*) from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname in
        ('publish_execution_profile','get_execution_profile','verified_execution_profile',
         'create_device_model_binding','record_execution_profile_probe')
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog']) = 5
    and has_function_privilege('work_api','work.publish_execution_profile(text,text,text,jsonb)','EXECUTE')
    and has_function_privilege('work_api','work.get_execution_profile(text,text,bigint)','EXECUTE')
    and has_function_privilege('work_api','work.create_device_model_binding(text,text,bigint,uuid,uuid,text,text,bigint,text,text,text,text,jsonb)','EXECUTE')
    and has_function_privilege('work_api','work.record_execution_profile_probe(text,text,bigint,uuid,uuid,text,uuid,text,text,text,text)','EXECUTE')
    and has_function_privilege('work_api','work.local_preview_facts(text,text,bigint,uuid,uuid,uuid[],text[],text,text,bigint,text,text,text)','EXECUTE')
    and not has_function_privilege('work_api','work.verified_execution_profile(text,uuid,uuid,text,bigint,text)','EXECUTE')
    and not has_table_privilege('work_api','work.execution_profile_revision','SELECT')
    and not has_table_privilege('work_api','work.device_model_binding','SELECT')
    and not has_table_privilege('work_api','work.model_profile_probe','SELECT')
    and position('work.verified_execution_profile' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='local_preview_facts')) > 0
    and position('work.verified_execution_profile' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_local_task')) > 0
    and position('preview_stale' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='record_execution_profile_probe')) > 0
    and position('expires_at <= now()' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='record_execution_profile_probe')) > 0
    and position('v_result.request_hash <> v_probe.preview_hash' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='record_execution_profile_probe')) > 0
    and position('configuration_probe' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='record_execution_profile_probe')) > 0
    and exists (select 1 from information_schema.columns where table_schema='work'
      and table_name='device_run_binding' and column_name='purpose')
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_guards=' || case when
    (select count(*) from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and p.proname in
        ('execution_profile_revision_guard','device_model_binding_guard','model_profile_probe_guard')) = 3
    and exists (select 1 from pg_index i join pg_class c on c.oid=i.indexrelid
      where c.relname='work_device_model_binding_one_active' and i.indisunique and i.indpred is not null)
    then 'true' else 'FALSE' end"
psql_ro "select 'configuration_probe_submission=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog']) = 1
    and has_function_privilege('work_api',
      'work.submit_configuration_probe(text,text,bigint,text,uuid,uuid,uuid,uuid,text,text,jsonb)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.submit_configuration_probe(text,text,bigint,text,uuid,uuid,uuid,uuid,text,text,jsonb)', 'EXECUTE')
    and position('device.model_probe.submit' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe')) > 0
    and position('work.submit_task' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe')) > 0
    and position('work.activate_device_run_binding' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe')) > 0
    and position('probe:' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'configuration_probe_guards=' || case when
    exists (select 1 from information_schema.columns where table_schema='work' and table_name='task'
      and column_name='task_kind' and is_nullable='NO' and column_default='''task''::text')
    and exists (select 1 from pg_constraint c join pg_class t on t.oid=c.conrelid
      join pg_namespace n on n.oid=t.relnamespace
      where n.nspname='work' and t.relname='task' and c.conname='task_task_kind_check'
        and pg_get_constraintdef(c.oid) like '%configuration_probe%')
    and exists (select 1 from pg_constraint c join pg_class t on t.oid=c.conrelid
      join pg_namespace n on n.oid=t.relnamespace
      where n.nspname='work' and t.relname='device_run_binding'
        and c.conname='device_run_binding_grant_set_shape'
        and pg_get_constraintdef(c.oid) like '%configuration_probe%'
        and pg_get_constraintdef(c.oid) like '%jsonb_array_length(grant_set) = 1%')
    and position('(t.task_kind = ''task''::text)' in pg_get_viewdef('work.task_summary'::regclass, true)) > 0
    and exists (select 1 from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and t.tgrelid='work.run'::regclass
        and p.proname='reject_configuration_probe_retry')
    and exists (select 1 from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and t.tgrelid='work.model_profile_probe'::regclass
        and p.proname='guard_configuration_probe_result')
    and exists (select 1 from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and t.tgrelid='work.operation'::regclass
        and p.proname='enforce_configuration_probe_operation')
    and exists (select 1 from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and t.tgrelid='work.device_model_result'::regclass
        and p.proname='enforce_configuration_probe_model_result')
    and position('v_probe.state <> ''queued''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='submit_configuration_probe')) > 0
    and position('mp.binding_id' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_pending_device_offers')) > 0
    and exists (select 1 from pg_trigger t join pg_proc p on p.oid=t.tgfoid
      where not t.tgisinternal and t.tgrelid='work.device_run_binding'::regclass
        and p.proname='provide_configuration_probe_grant')
    and exists (select 1 from information_schema.columns where table_schema='work'
      and table_name='workspace_grant' and column_name='purpose')
    and position('''snapshot_descriptor_ref = ''''probe:''''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='provide_configuration_probe_grant')) > 0
    and position('''configuration_probe''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='provide_configuration_probe_grant')) > 0
    and position('''probe:''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='provide_configuration_probe_grant')) > 0
    and position('''g.purpose = ''''workspace''''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_workspace_grants')) > 0
    and exists (select 1 from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='refresh_device_model_probe_preview'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog'])
    and has_function_privilege('work_api',
      'work.refresh_device_model_probe_preview(text,text,bigint,uuid,uuid,uuid,text,bigint)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.refresh_device_model_probe_preview(text,text,bigint,uuid,uuid,uuid,text,bigint)', 'EXECUTE')
    and position('''device.model_probe.refresh''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='refresh_device_model_probe_preview')) > 0
    and position('''v_probe.expires_at > now()''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='refresh_device_model_probe_preview')) > 0
    and position('''probe''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_pending_device_offers')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'model_probe_status_guard=' || case when
    exists (select 1 from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='get_device_model_probe'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog'])
    and has_function_privilege('work_api',
      'work.get_device_model_probe(text,text,uuid,uuid)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.get_device_model_probe(text,text,uuid,uuid)', 'EXECUTE')
    and position('''d.owner_subject_id = p_actor_subject_id''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='get_device_model_probe')) > 0
    and position('''safe_error''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='get_device_model_probe')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'signed_offer_resource_limits=' || case when
    position('''p.max_turns''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_pending_device_offers')) > 0
    and position('''p.max_output_tokens''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_pending_device_offers')) > 0
    and position('''p.max_request_bytes''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_pending_device_offers')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_resource_bounds=' || case when
    (select count(*) from pg_constraint where conrelid='work.execution_profile_revision'::regclass
      and conname in ('execution_profile_revision_request_bytes_bound',
        'execution_profile_revision_context_tokens_bound',
        'execution_profile_revision_output_tokens_bound',
        'execution_profile_revision_output_within_context',
        'execution_profile_revision_turns_bound')) = 5
    and position('262144' in (select pg_get_constraintdef(oid) from pg_constraint
      where conrelid='work.execution_profile_revision'::regclass
        and conname='execution_profile_revision_request_bytes_bound')) > 0
    and position('9007199254740991' in (select pg_get_constraintdef(oid) from pg_constraint
      where conrelid='work.execution_profile_revision'::regclass
        and conname='execution_profile_revision_context_tokens_bound')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_activation_guard=' || case when
    exists (select 1 from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='activate_execution_profile'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog'])
    and has_function_privilege('work_api',
      'work.activate_execution_profile(text,text,text,text,bigint,bigint)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.activate_execution_profile(text,text,text,text,bigint,bigint)', 'EXECUTE')
    and position('''revision_conflict''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='activate_execution_profile')) > 0
    and exists (select 1 from pg_indexes where schemaname='work'
      and indexname='work_execution_profile_one_active')
    then 'true' else 'FALSE' end"
psql_ro "select 'device_model_binding_target_policy=' || case when
    position('''allowed_ports''' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='publish_execution_profile')) > 0
    and position('listener_signer_thumbprint' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('listener_owner_is_current_user' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('jsonb_typeof(p_native_confirmation_proof' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('allowed_service_sids' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('octet_length(p_org_id)' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('clock_timestamp()' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    and position('^http://127[.]0[.]0[.]1:' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='create_device_model_binding')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_revoke_guard=' || case when
    exists (select 1 from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='revoke_execution_profile'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog'])
    and has_function_privilege('work_api',
      'work.revoke_execution_profile(text,text,text,text,bigint,text)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.revoke_execution_profile(text,text,text,text,bigint,text)', 'EXECUTE')
    and position('work.cancel_operation' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='revoke_execution_profile')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'execution_profile_list_guard=' || case when
    exists (select 1 from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_execution_profiles'
        and p.prosecdef and p.proowner=(select oid from pg_roles where rolname='work_owner')
        and p.proconfig @> array['search_path=work, pg_catalog'])
    and has_function_privilege('work_api',
      'work.list_execution_profiles(text,text)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.list_execution_profiles(text,text)', 'EXECUTE')
    and position('row_number()' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_execution_profiles')) > 0
    and position('active_revision' in (select prosrc from pg_proc p join pg_namespace n on n.oid=p.pronamespace
      where n.nspname='work' and p.proname='list_execution_profiles')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'device_resume_offers=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'ensure_device_resume_offers'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and has_function_privilege('work_worker',
      'work.ensure_device_resume_offers(text,uuid,uuid)', 'EXECUTE')
    and not has_function_privilege('work_api',
      'work.ensure_device_resume_offers(text,uuid,uuid)', 'EXECUTE')
    and not has_function_privilege('public',
      'work.ensure_device_resume_offers(text,uuid,uuid)', 'EXECUTE')
    and position('v_binding.session_id <> p_session_id' in (select prosrc from pg_proc p
      join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'ensure_device_resume_offers')) > 0
    and position('FOR SHARE OF g' in (select prosrc from pg_proc p
      join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'ensure_device_resume_offers')) > 0
    and position('device_lease.acquired' in (select prosrc from pg_proc p
      join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'ensure_device_resume_offers')) > 0
    then 'true' else 'FALSE' end"
psql_ro "select 'permit_destination_refusal=' || case when
    exists (select 1 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'consume_device_permit'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')
        and position('work.cancel_operation' in p.prosrc) > 0
        and position('''status'', ''refused''' in p.prosrc) > 0)
    and has_function_privilege('work_worker',
      'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)', 'EXECUTE')
    and not has_function_privilege('work_worker',
      'work.consume_device_permit_unfiltered(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)', 'EXECUTE')
    then 'true' else 'FALSE' end"
psql_ro "select 'approval_readonly_scope=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname = 'local_approval_readonly_scope'
        and p.prosecdef and p.proowner = (select oid from pg_roles where rolname = 'work_owner')) = 1
    and not has_table_privilege('work_api', 'work.local_action', 'SELECT')
    then 'true' else 'FALSE' end"
psql_ro "select 'possession_signing_key=' || case when
    has_function_privilege('work_api', 'work.device_signing_key(text,uuid)', 'EXECUTE')
    and not has_table_privilege('work_api', 'work.device', 'SELECT')
    and not has_table_privilege('work_api', 'work.device_session', 'SELECT')
    then 'true' else 'FALSE' end"
# A ledger row for 0038 only proves the file ran; the entire semantic of the revert is that the
# two 0037 overloads are gone from pg_proc. Count pronames, not oids: an ALTER-own or a partial
# re-apply would still show oid-level entries but keep the overload count above one.
psql_ro "select 'epoch_dedup_reverted=' || case when
    (select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
      where n.nspname = 'work' and p.proname in
        ('record_member_narrowing','record_member_narrowing_with_intents')) = 1
      and not exists (select 1 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
        where n.nspname = 'work' and p.proname = 'record_member_narrowing'
          and p.pronargs > 0)
      and not exists (select 1 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
        where n.nspname = 'work' and p.proname = 'record_member_narrowing_with_intents')
  then 'true' else 'FALSE' end"
# 0039 (V1) is about how many times the epoch moves, and only the two bodies show that: a ledger row
# and pronargs would certify a build that still bumped the org epoch twice per absent member, which
# is what made a 5-member mass absence read +10 where the ruled contract says +1. So count the
# needles inside prosrc: the narrowing trigger must guard its own UPDATE with the staged-epoch check
# in BOTH branches (status and seat), keep its own bump for everything that is not a batch, and the
# batch command must own exactly one bump for the event, hand it off (2 set_config calls) and retire
# the hand-off again (2 clear calls).
psql_ro "with b as (
    select p.proname,
      (length(prosrc) - length(replace(prosrc,
        'IF v_staged IS NOT NULL AND v_staged_org = NEW.org_id THEN', '')))
        / length('IF v_staged IS NOT NULL AND v_staged_org = NEW.org_id THEN') as staged_guards,
      (length(prosrc) - length(replace(prosrc,
        'UPDATE work.org SET access_epoch = access_epoch + 1', '')))
        / length('UPDATE work.org SET access_epoch = access_epoch + 1') as bumps,
      (length(prosrc) - length(replace(prosrc,
        'PERFORM set_config(''work.mass_absence_epoch', '')))
        / length('PERFORM set_config(''work.mass_absence_epoch') as handoffs
    from pg_proc p join pg_namespace n on n.oid = p.pronamespace
    where n.nspname = 'work'
      and ((p.proname = 'record_member_narrowing' and p.pronargs = 0)
        or p.proname = 'mark_members_absent'))
  select 'mass_absence_epoch_dedup=' || case when
      coalesce((select staged_guards from b where proname = 'record_member_narrowing'), -1) = 2
      and coalesce((select bumps from b where proname = 'record_member_narrowing'), -1) = 2
      and coalesce((select bumps from b where proname = 'mark_members_absent'), -1) = 1
      and coalesce((select handoffs from b where proname = 'mark_members_absent'), -1) = 4
    then 'true' else 'FALSE' end"
# 0039 restates that trigger, and CREATE OR REPLACE does not inherit SECURITY DEFINER or the
# search_path pin - that is the 0031/0034 failure class #87 was opened for, so read the attributes
# of the function that exists now rather than trusting the file that made it. Honest scope: this
# one already reads true at 38 (0023 pinned it), so it is a tripwire for the *next* restatement of
# this function, not a second proof that 0039 ran - the count probe above is what discriminates.
psql_ro "select 'narrowing_trigger_hardened=' || case when p.prosecdef
      and p.proconfig @> array['search_path=work, pg_catalog']
    then 'true' else 'FALSE' end
  from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'record_member_narrowing' and p.pronargs = 0"
# Same reason as the 0028 probe below: a ledger row only proves a file ran. 0029 is the
# increment that stops a terminal Run from keeping a reservation held, and its whole subject is
# the trigger - so read the live catalog for the trigger plus the ruled scope inside the helper body.
# The scope check is the point: #79=B narrowed the release to operations in state 'unknown' with no
# recorded receipt, so a probe that only looked for the trigger would happily certify the pre-B
# blanket-release build. Both shapes exist in this repo's history, which is what makes this check
# worth having rather than decorative.
psql_ro "select 'terminal_release_guard=' || case when exists (
  select 1 from pg_trigger t
  join pg_proc p on p.oid = t.tgfoid
  where t.tgrelid = 'work.run'::regclass
    and t.tgname = 'run_terminal_reservation_release'
    and not t.tgisinternal
    and pg_get_functiondef(p.oid) like '%release_unreceipted_reservations%'
    and exists (select 1 from pg_proc h
      join pg_namespace n on n.oid = h.pronamespace
      where n.nspname = 'work' and h.proname = 'release_unreceipted_reservations'
        and pg_get_functiondef(h.oid) like '%gate_state = ''receipt_recorded''%'
        and pg_get_functiondef(h.oid) like '%o.state = ''unknown''%'))
  then 'true' else 'FALSE' end"
# A ledger row only proves the file ran. 0028 is the increment that gives an elapsed
# execute lease an exit, so read the live function bodies: a database that recorded
# version 28 while running some other claim_runtime_execution would otherwise pass.
psql_ro "select 'claim_carries_takeover=' || case when pg_get_functiondef(
    'work.claim_runtime_execution(text,uuid,text)'::regprocedure) like '%runtime.execution_taken_over%'
  then 'true' else 'FALSE' end"
psql_ro "select 'guard_allows_takeover_shape=' || case when pg_get_functiondef(
    'work.runtime_execution_guard()'::regprocedure) like '%clock_timestamp()%'
  then 'true' else 'FALSE' end"
# 0034 (#87) is a permission fix, and a ledger row does not certify a permission. 0031 recorded
# itself while leaving the function it rewrote with invoker rights - CREATE OR REPLACE does not
# inherit SECURITY DEFINER or SET search_path - and that is what put
# `permission denied for table audit_export (SQLSTATE 42501)` in every work-export poll from
# 18:44:12 on 2026-11-06, 1,713 of them by 21:06:50. Read the attribute together with the discovery predicate the row is
# supposed to carry, so neither a build that has the door but not the predicate, nor one that has
# the predicate but not the door, can pass. The value is pulled out of proconfig by key rather than
# dumping the array under this label: proconfig elements already read `search_path=work,pg_catalog`,
# so printing the array after `search_path=` duplicated the prefix (and a function that pinned some
# other SET clause would have been reported as if it pinned the search path).
psql_ro "select 'export_discovery_hardened=' || prosecdef
  || ' search_path=' || coalesce((select regexp_replace(e, '^search_path=', '') from unnest(proconfig) as e
                                   where e like 'search_path=%'), 'MISSING')
  || ' body_has_stale_lease_branch=' || (prosrc like '%lease_until <= clock_timestamp()%')
  from pg_proc where oid = 'work.list_pending_audit_exports(text)'::regprocedure"
psql_ro "select 'immutable_guard_hardened=' || prosecdef
  || ' search_path=' || coalesce((select regexp_replace(e, '^search_path=', '') from unnest(proconfig) as e
                                   where e like 'search_path=%'), 'MISSING')
  from pg_proc where oid = 'work.artifact_version_immutable_content()'::regprocedure"
# coalesce(indisunique::text, ...) would print Postgres's lowercase `false`, which the failure
# counter (uppercase FALSE/MISSING, the convention every other verdict in this file already uses)
# could not see - a non-unique index would have been reported and still exited 0.
psql_ro "select 'gap_skip_index_unique=' || coalesce(case when i.indisunique then 'true' else 'FALSE' end, 'MISSING')
  from pg_class c join pg_namespace n on n.oid = c.relnamespace
  left join pg_index i on i.indexrelid = c.oid
  where n.nspname = 'work' and c.relname = 'work_audit_event_gap_skip_request'"
psql_ro "select 'artifact_version.content_ref nullable=' || is_nullable
  from information_schema.columns where table_schema = 'work'
   and table_name = 'artifact_version' and column_name = 'content_ref'"

echo
echo "== rejection-reconcile command =="
psql_ro "select 'security_definer=' || prosecdef
  || ' owner=' || (select rolname from pg_roles where oid = proowner)
  || ' search_path=' || coalesce((select regexp_replace(e, '^search_path=', '') from unnest(proconfig) as e
                                   where e like 'search_path=%'), '-')
  || ' body_has_resolution=' || (prosrc like '%rejected_not_executed%')
 from pg_proc where oid = 'work.reconcile_operation(text,uuid,text,text,bigint,text)'::regprocedure"
psql_ro "select 'worker_execute=' || has_function_privilege('work_worker',
    'work.reconcile_operation(text,uuid,text,text,bigint,text)', 'EXECUTE')
  || ' api_execute=' || has_function_privilege('work_api',
    'work.reconcile_operation(text,uuid,text,text,bigint,text)', 'EXECUTE')
  || ' worker_gate_update=' || has_table_privilege('work_worker', 'work.dispatch_delivery', 'UPDATE')"

echo
echo "== schema objects =="
psql_ro "select coalesce(string_agg(name, ', '), 'none') from (values
  ('work.runtime_execution'), ('work.dispatch_delivery'),
  ('work.runtime_checkpoint_head'), ('work.operation_usage_fact'),
  ('work.runtime_capability'), ('work.content_reference'),
  ('work.directory_sync_state'), ('work.resolution_state_map'),
  ('work.execution_entitlement'), ('work.local_execution_policy'),
  ('work.operation_resolution'), ('work.provider_probe_grant'),
  ('work.device'), ('work.device_pairing'), ('work.device_session'),
  ('work.device_session_ticket'), ('work.workspace_grant'),
  ('work.workspace_grant_succession'), ('work.execution_lease'),
  ('work.device_run_binding'), ('work.readonly_approval_grant'),
  ('work.device_checkpoint'), ('work.execution_profile_revision'),
  ('work.device_model_binding'), ('work.model_profile_probe')) v(name)
 where to_regclass(name) is null" | sed 's/^/missing: /'
# The commands this range replaces keep their SECURITY DEFINER identity, and the new
# guard triggers are what make the append-only tables hold. Both are matched by name
# rather than by signature, so a parameter change cannot silently disable the check.
psql_ro "select proname || ' | definer=' || prosecdef
  || ' | owner=' || (select rolname from pg_roles where oid = proowner)
  || ' | search_path=' || coalesce((select regexp_replace(e, '^search_path=', '') from unnest(p.proconfig) as e
                                     where e like 'search_path=%'), '-')
 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
 where n.nspname = 'work' and proname in (
   'set_provider_config', 'create_audit_export', 'consume_governance_events',
   'advance_governance_event_cursor', 'apply_execution_entitlement',
   'issue_provider_probe_grant') order by proname"
psql_ro "select tgrelid::regclass || ' -> ' || tgname from pg_trigger
 where not tgisinternal and tgname in (
   'provider_probe_grant_guard', 'operation_resolution_guard',
   'operation_resolution_no_delete', 'execution_entitlement_guard',
   'run_admission_access_epoch', 'operation_reconcile_clock') order by 1"
psql_ro "select 'content slots: ' || coalesce(string_agg(slot_state || '=' || n, ', '), 'none')
 from (select slot_state, count(*) n from work.content_reference group by slot_state) s"

echo
echo "== units =="
for unit in work-api work-relay work-worker work-authz work-content-proxy \
  work-egress work-export work-runtime work-directory-sync.timer work-directory-sync-full.timer; do
  printf '%-30s %-10s restarts=%s\n' "$unit" \
    "$(systemctl is-active "$unit" 2>/dev/null || true)" \
    "$(systemctl show -p NRestarts --value "$unit" 2>/dev/null || true)"
done

echo
echo "== running binary vs installed =="
# `systemctl start` on an already-active unit is a no-op, so a rollout can leave
# the new binary on disk while the old process keeps serving. A replaced
# executable shows up as a deleted inode in /proc/<pid>/exe.
for unit in work-api work-relay work-worker work-authz work-content-proxy work-egress work-export; do
  pid="$(systemctl show -p MainPID --value "$unit" 2>/dev/null)"
  if [[ -z "$pid" || "$pid" == "0" ]]; then
    printf '%-20s not running\n' "$unit"
    continue
  fi
  exe="$(readlink "/proc/$pid/exe" 2>/dev/null)"
  if [[ "$exe" == *"(deleted)" ]]; then
    printf '%-20s STALE: pid %s runs a replaced binary\n' "$unit" "$pid"
  else
    printf '%-20s ok: pid %s -> %s\n' "$unit" "$pid" "${exe:-unknown}"
  fi
done

echo
echo "== installed binary hashes =="
sha256sum /usr/local/bin/work-worker /usr/local/bin/work-reconcile \
  /usr/local/bin/work-migrate /usr/local/bin/work-api /usr/local/bin/work-export \
  /usr/local/bin/work-provider-setup /usr/local/bin/work-operator-entitlement 2>/dev/null

echo
echo "== reconcile wiring =="
# rollout-r0a-0016 shipped work-reconcile as a binary, and on the pilot host nothing ever
# referenced it: no unit file, no timer, so the rejection-reconcile path was "deployed" while
# never running. A binary with no scheduler is reported here rather than assumed present.
# 2026-11-04 (#50 A): the units the repo actually ships are work-reconcile-scan.{service,timer}
# — this used to ask systemd about work-reconcile.service/.timer, names that never existed, so
# the check could only ever print WARN even after a correct install. The reconcile *write*
# path stays hand-invoked by design (#34 A); only the read-only scan is scheduled.
scan_state="$(systemctl is-enabled work-reconcile-scan.service 2>/dev/null || true)"
scan_timer="$(systemctl is-enabled work-reconcile-scan.timer 2>/dev/null || true)"
scan_script_state="$(systemctl is-active work-reconcile-scan.service 2>/dev/null || true)"
scan_script_result="$(systemctl show -p Result --value work-reconcile-scan.service 2>/dev/null || true)"
printf 'work-reconcile-scan  service=%s timer=%s last_active=%s last_result=%s script=%s env=%s\n' \
  "${scan_state:-none}" "${scan_timer:-none}" "${scan_script_state:-none}" "${scan_script_result:-none}" \
  "$(test -x /usr/local/bin/work-reconcile-scan.sh && echo present || echo MISSING)" \
  "$(test -e /etc/work/work-reconcile-scan.env && echo present || echo MISSING)"
if [[ -f /usr/local/bin/work-reconcile ]] && [[ -z "$scan_timer" ]]; then
  echo "WARN: /usr/local/bin/work-reconcile exists but work-reconcile-scan.timer is not enabled;"
  echo "      orphan Runs are only found if someone invokes the scan by hand."
fi
configured="$(grep '^WORK_RECONCILE_ORGS=' /etc/work/work-reconcile-scan.env 2>/dev/null | tail -1 | cut -d= -f2- | tr -d "\"'" | wc -w)"
verify_scan_org_coverage reconcile /etc/work/work-reconcile-scan.env WORK_RECONCILE_ORGS
if [[ -n "$scan_timer" ]]; then
  synced="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c 'select count(*) from work.org' 2>/dev/null || echo '?')"
  echo "  orgs configured for scan=${configured:-0} orgs in directory=${synced}"
fi
grep -rl work-reconcile /etc/systemd/system 2>/dev/null | sed 's/^/  referenced by: /'

echo
echo "== operator binaries (#54) =="
# These operator tools used to live only as hand-placed files: the release never carried work-e2e-seed, so a
# drill prerequisite had no source commit, no checksum and no install path. Reported, not asserted -
# MISSING means the host has not run a rollout that installs them yet, which is a deployment state,
# not a defect in the package.
for b in work-e2e-seed work-e2e-provider work-replay work-org-host-map; do
  if [[ -x /usr/local/bin/$b ]]; then
    printf '  %s installed sha16=%s\n' "$b" "$(sha256sum /usr/local/bin/$b | cut -c1-16)"
  else
    printf '  %s MISSING (packaged, not yet installed by a rollout)\n' "$b"
  fi
done

echo
echo "== deploy/ecs closure files (卡片 W: packaged != installed) =="
# 2026-11-13 卡片 W：make-release.sh 的 deploy/ecs 闭包把"从来没进过包"的那批 unit／env／helper
# 补进了包，而包里有 ≠ 主机上有——安装是另一段半径。主签按分组裁定：只给 work-api.service（与卡片 V
# 同日补的 work-chain-check.service）加安装步骤，其余逐名走这里的读数。present＝主机上有这一份
# （多数是初次装机手工放的，仓库此刻才有出处）；MISSING＝按本包重建的主机上会缺。两者都是部署状态，
# 不进 FAILURES（与上面 drill 二进制、restore drill 同一口径：本脚本只报，不因此拒绝）。
# 2026-11-27：work-cancel 三件已进入 full rollout 安装链；env 仍由操作员按 work.org 全集预置。
# 本段保留 present/MISSING 的 report-only 语义；消费者是否真正可运行由后面的独立硬判据负责。
for pair in \
  "work-relay.service:/etc/systemd/system/work-relay.service" \
  "work-worker.service:/etc/systemd/system/work-worker.service" \
  "work-export.service:/etc/systemd/system/work-export.service" \
  "work-worker.env.example:/etc/work/work-worker.env" \
  "work-export.env.example:/etc/work/work-export.env" \
  "work-health-alert.py:/usr/local/bin/work-health-alert.py" \
  "work-cancel.service:/etc/systemd/system/work-cancel.service" \
  "work-cancel.timer:/etc/systemd/system/work-cancel.timer" \
  "work-cancel.env.example:/etc/work/work-cancel.env" \
  "work-governance-events.service:/etc/systemd/system/work-governance-events.service" \
  "work-governance-events.timer:/etc/systemd/system/work-governance-events.timer" \
  "work-governance-events.env.example:/etc/work/work-governance-events.env"; do
  name="${pair%%:*}"
  host="${pair#*:}"
  printf '  %s -> %s = %s\n' "$name" "$host" "$(test -e "$host" && echo present || echo MISSING)"
done
# content-backup 三件的读数（2026-11-22 卡片 W 重开，W1＝甲／W2＝甲）：2026-11-13 那笔删除让这三件在
# 仓库没有出处，本脚本当时报在位性是为了让"主机那份是唯一的份"进入验收转写；三件已回植 deploy/ecs，
# rollout 也逐名装了，所以这里改成同时报在位性与主机那份的哈希——主机文件是 CRLF 版，剥 CR 再算才和
# 仓库 blob、和 release-payload-closure 门里那三枚字面钉可比。本脚本仍只读取，不动 timer，也不构成
# 停它或起它的授权；缺与不缺都不改变退出码（部署状态，不是打包缺陷）。
for pair in \
  "work-content-backup.service:/etc/systemd/system/work-content-backup.service" \
  "work-content-backup.timer:/etc/systemd/system/work-content-backup.timer" \
  "work-content-backup.py:/opt/meet-db-backup/work-content-backup.py"; do
  name="${pair%%:*}"
  host="${pair#*:}"
  # 空输入的 sha 会被读成"和仓库一致"，所以取不到文件就报短横，不报哈希。
  host_sha16="$(test -e "$host" && tr -d '\r' <"$host" | sha256sum | cut -c1-16 || printf '-')"
  printf '  %s -> %s = %s sha16(cr-stripped)=%s\n' \
    "$name" "$host" "$(test -e "$host" && echo present || echo MISSING)" "$host_sha16"
done

echo
echo "== cancellation consumer (GW16) =="
# Unlike the report-only closure list above, this is an executable acceptance criterion: a host
# that has not run the authorized full rollout must fail rather than look ready.
cancel_env="/etc/work/work-cancel.env"
cancel_configured=""
cancel_database=""
if [[ -r "$cancel_env" ]]; then
  cancel_configured="$(grep '^WORK_CANCEL_ORGS=' "$cancel_env" | tail -1 | cut -d= -f2- | tr -d "\"'" || true)"
fi
if ! cancel_database="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c 'select id from work.org')"; then
  cancel_database=""
fi
cancel_configured_sorted="$(printf '%s\n' "$cancel_configured" | tr '[:space:]' '\n' | sed '/^$/d' | sort -u)"
cancel_database_sorted="$(printf '%s\n' "$cancel_database" | sed '/^$/d' | sort -u)"
cancel_timer_enabled="$(systemctl is-enabled work-cancel.timer 2>/dev/null || true)"
cancel_timer_active="$(systemctl is-active work-cancel.timer 2>/dev/null || true)"
if [[ -x /usr/local/bin/work-cancel && -r "$cancel_env" && \
      -f /etc/systemd/system/work-cancel.service && -f /etc/systemd/system/work-cancel.timer && \
      -n "$cancel_configured_sorted" && "$cancel_configured_sorted" == "$cancel_database_sorted" && \
      "$cancel_timer_enabled" == "enabled" && "$cancel_timer_active" == "active" ]]; then
  echo "work_cancel_consumer=true"
else
  echo "work_cancel_consumer=FALSE"
  FAILURES=$((FAILURES + 1))
fi

echo
echo "== governance event consumer (0068) =="
governance_env="/etc/work/work-governance-events.env"
governance_orgs=""
governance_host_orgs=""
governance_database=""
governance_dsn=""
governance_host=""
governance_cert=""
governance_key=""
governance_ca=""
governance_client_ca=""
governance_role=""
governance_subject=""
governance_env_shape_valid=true
if [[ -r "$governance_env" ]]; then
  # Every key must occur exactly once; taking the last duplicate could report an inventory the
  # running consumer does not use. Keep secrets out of the verifier's output.
  governance_orgs="$(read_env_exact "$governance_env" WORK_GOVERNANCE_ORGS)" || governance_env_shape_valid=false
  governance_host_orgs="$(read_env_exact "$governance_env" WORK_GOVERNANCE_HOST_ORGS)" || governance_env_shape_valid=false
  governance_dsn="$(read_env_exact "$governance_env" WORK_DATABASE_URL)" || governance_env_shape_valid=false
  governance_host="$(read_env_exact "$governance_env" WORK_GOVERNANCE_HOST_BASE_URL)" || governance_env_shape_valid=false
  governance_cert="$(read_env_exact "$governance_env" WORK_GOVERNANCE_CLIENT_CERT)" || governance_env_shape_valid=false
  governance_key="$(read_env_exact "$governance_env" WORK_GOVERNANCE_CLIENT_KEY)" || governance_env_shape_valid=false
  governance_ca="$(read_env_exact "$governance_env" WORK_GOVERNANCE_CA)" || governance_env_shape_valid=false
  governance_client_ca="$(read_env_exact "$governance_env" "WORK_GOVERNANCE_CLIENT_CA")" || governance_env_shape_valid=false
  governance_role="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c "select rolname from pg_roles where rolname='work_governance_events_login'" 2>/dev/null || true)"
  governance_subject="$(openssl x509 -in "$governance_cert" -noout -subject -nameopt RFC2253 2>/dev/null || true)"
fi
if ! governance_database="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c 'select id from work.org' 2>/dev/null)"; then
  governance_database=""
fi
governance_configured_sorted="$(printf '%s\n' "$governance_orgs" | tr '[:space:]' '\n' | sed '/^$/d' | LC_ALL=C sort)"
governance_database_sorted="$(printf '%s\n' "$governance_database" | sed '/^$/d' | LC_ALL=C sort)"
governance_org_coverage_valid=true
governance_duplicates="$(printf '%s\n' "$governance_configured_sorted" | uniq -d)"
if [[ -z "$governance_configured_sorted" || -n "$governance_duplicates" || "$governance_configured_sorted" != "$governance_database_sorted" ]]; then
  governance_org_coverage_valid=false
fi
verify_governance_bindings "$governance_env" "$governance_orgs" "$governance_host_orgs"
governance_timer_enabled="$(systemctl is-enabled work-governance-events.timer 2>/dev/null || true)"
governance_timer_active="$(systemctl is-active work-governance-events.timer 2>/dev/null || true)"
governance_dsn_valid=0
governance_cn_valid=0
governance_cert_valid=0
if [[ "$governance_dsn" =~ ^postgresql://work_governance_events_login:[^@]+@ ]]; then
  governance_dsn_valid=1
fi
if grep -Eq '(^|[=,])CN=work-governance-events(,|$)' <<<"$governance_subject"; then
  governance_cn_valid=1
fi
if [[ -n "$governance_cert" && -n "$governance_key" && -n "$governance_client_ca" ]] && \
   verify_governance_client_cert "$governance_cert" "$governance_key" "$governance_client_ca" work-governance-events >/dev/null 2>&1; then
  governance_cert_valid=1
fi
printf 'work_governance_client_cert=%s\n' "$([[ "$governance_cert_valid" -eq 1 ]] && echo true || echo FALSE)"
if [[ -x /usr/local/bin/work-governance-events && -r "$governance_env" && \
      -f /etc/systemd/system/work-governance-events.service && -f /etc/systemd/system/work-governance-events.timer && \
      -n "$governance_configured_sorted" && "$governance_configured_sorted" == "$governance_database_sorted" && \
      "$governance_env_shape_valid" == true && "$governance_org_coverage_valid" == true && \
      -n "$governance_host" && -r "$governance_cert" && -r "$governance_key" && -r "$governance_ca" && -r "$governance_client_ca" && \
      "$governance_dsn" != *CHANGE_ME* && "$governance_dsn_valid" -eq 1 && \
      "$governance_role" == "work_governance_events_login" && "$governance_cn_valid" -eq 1 && "$governance_cert_valid" -eq 1 && \
      "$governance_timer_enabled" == "enabled" && "$governance_timer_active" == "active" ]]; then
  echo "work_governance_consumer=true"
else
  echo "work_governance_consumer=FALSE"
  FAILURES=$((FAILURES + 1))
fi

echo
echo "== runstream gauges wiring (C17 minimal set) =="
# 2026-11-04: main signing chose C (no per-binary Prometheus). The compensation is this read-only
# gauge scan, whose whole reason to exist is that work-reconcile -scan cannot see a parked Run -
# its workflow is still Running, so isOrphan() returns false and the summary prints orphans=0.
# The wrapper resolves runstream-gauges.sql next to itself, so a host with only one of the two
# files is an empty run: both are checked, and the org count is compared with the directory.
rs_timer="$(systemctl is-enabled work-runstream-scan.timer 2>/dev/null || true)"
rs_result="$(systemctl show -p Result --value work-runstream-scan.service 2>/dev/null || true)"
rs_last="$(systemctl show -p ExecMainStartTimestamp --value work-runstream-scan.service 2>/dev/null || true)"
printf 'work-runstream-scan  timer=%s last_result=%s last_start=%s wrapper=%s sql=%s env=%s\n' \
  "${rs_timer:-none}" "${rs_result:-none}" "${rs_last:-none}" \
  "$(test -x /usr/local/bin/run-runstream-gauges.sh && echo present || echo MISSING)" \
  "$(test -e /usr/local/bin/runstream-gauges.sql && echo present || echo MISSING)" \
  "$(test -e /etc/work/work-runstream-scan.env && echo present || echo MISSING)"
if [[ ! -x /usr/local/bin/run-runstream-gauges.sh || ! -e /usr/local/bin/runstream-gauges.sql ]]; then
  echo "  WARN: wrapper and SQL must be installed side by side - the scan silently cannot run with only one"
fi
# #57 (2026-11-05): D3-b failed partly because the restore drill existed only on this host. The
# script now ships with the release; verify only asserts it is in place and non-empty, because a
# missing file is the failure mode that bit us, not a wrong byte in it.
restore_drill="$(test -s /opt/meet-db-backup/work-db-restore-drill.py && echo present || echo MISSING)"
printf 'restore-drill script=%s\n' "$restore_drill"
if [[ "$restore_drill" != "present" ]]; then
  echo "  WARN: /opt/meet-db-backup/work-db-restore-drill.py absent - a restore drill cannot run on this machine"
fi
# C16 复跑通道：两个文件必须同目录，否则扫描器找不到、复跑会静默退化成"没有扫描"。
c16_wrapper="$(test -x /usr/local/bin/work-c16-log-scan.sh && echo present || echo MISSING)"
c16_scanner="$(test -e /usr/local/bin/log-scan.mjs && echo present || echo MISSING)"
# D 段（留存清扫欠账预检）成对交付的在位断言：包装件按 dirname $0 找 SQL，只装一个就是空跑。
# 与 runstream／c16 同口径——缺件先记在位性，不改动清扫本身（那是带内容删除的写操作，另行授权）。
printf 'retention preflight wrapper=%s sql=%s\n' \
  "$(test -x /usr/local/bin/run-retention-preflight.sh && echo present || echo MISSING)" \
  "$(test -e /usr/local/bin/retention-preflight-d0.sql && echo present || echo MISSING)"
if [[ ! -x /usr/local/bin/run-retention-preflight.sh || ! -e /usr/local/bin/retention-preflight-d0.sql ]]; then
  echo "  WARN: run-retention-preflight.sh and retention-preflight-d0.sql must be installed side by side - the D4-6b preflight cannot run with only one"
fi
# D4 裁定＝B（2026-11-05 主签选"每小时"）：清扫的执行体在位与否必须被读出来，不能靠"应该会跑"。
# 这一段只报状态、不代跑——真跑会经由 outbox 让 relay 删内容对象，节奏交给 timer 本身。
ret_wrapper="$(test -x /usr/local/bin/run-retention-scan.sh && echo present || echo MISSING)"
ret_sql="$(test -e /usr/local/bin/retention-scan.sql && echo present || echo MISSING)"
ret_state="$(systemctl is-active work-retention-scan.timer 2>/dev/null || true)"
ret_enabled="$(systemctl is-enabled work-retention-scan.timer 2>/dev/null || true)"
ret_result="$(systemctl show -p Result --value work-retention-scan.service 2>/dev/null || true)"
# 时刻只从 journal 取：实测本机的 work-retention-scan.service 在成功跑过之后
# InactiveExitTimestamp／ExecMainStartTimestamp／ActiveEnterTimestamp 全是空（原因未查清，不猜），
# 所以"上一次什么时候跑的"这件事，唯一可靠来源是它自己的日志行。
ret_last="$(journalctl -u work-retention-scan.service --no-pager -o short-iso 2>/dev/null | grep -E 'Finished|Failed|Deactivated' | tail -1 | cut -d' ' -f1)"
ret_runs="$(journalctl -u work-retention-scan.service --no-pager -o cat 2>/dev/null | grep -c 'run-retention-scan summary:')"
ret_orgs="$(grep '^WORK_RETENTION_ORGS=' /etc/work/work-retention-scan.env 2>/dev/null | tail -1 | cut -d= -f2- | tr -d "\"'" | wc -w)"
ret_next="$(systemctl show -p NextElapseUSecRealtime --value work-retention-scan.timer 2>/dev/null || true)"
printf 'work-retention-scan  timer=%s enabled=%s next=%s last_result=%s last_run=%s runs_logged=%s wrapper=%s sql=%s orgs=%s\n' \
  "${ret_state:-none}" "${ret_enabled:-none}" "${ret_next:-none}" "${ret_result:-none}" \
  "${ret_last:-none}" "${ret_runs:-0}" "$ret_wrapper" "$ret_sql" "${ret_orgs:-0}"
if [[ "$ret_wrapper" != "present" || "$ret_sql" != "present" ]]; then
  echo "  WARN: run-retention-scan.sh and retention-scan.sql must be installed side by side - the sweep silently cannot run with only one"
fi
if [[ -z "$ret_enabled" ]]; then
  echo "  WARN: work-retention-scan.timer not installed - 留存清扫仍无执行者（§5 那两行「不可停」只对投递成立；2026-11-04 那批欠账堆到 2 条超期 4 天就是这种状态）"
fi
verify_scan_org_coverage retention /etc/work/work-retention-scan.env WORK_RETENTION_ORGS
# #96 C1（2026-11-07）：在位性之外还要读出"有没有执行者、跑过没有"。controls_fired 数的是包装件
# 自己打印的 positive control fired 行——0 与"跑过且正控成立"是两件事，只看在位性分不出来。
c16_timer="$(systemctl is-enabled work-c16-log-scan.timer 2>/dev/null || true)"
c16_active="$(systemctl is-active work-c16-log-scan.timer 2>/dev/null || true)"
c16_result="$(systemctl show -p Result --value work-c16-log-scan.service 2>/dev/null || true)"
c16_next="$(systemctl show -p NextElapseUSecRealtime --value work-c16-log-scan.timer 2>/dev/null || true)"
c16_controls="$(journalctl -u work-c16-log-scan.service --no-pager -o cat 2>/dev/null | grep -c 'positive control fired')"
printf 'c16 log-scan wrapper=%s scanner=%s timer=%s active=%s next=%s last_result=%s controls_fired=%s\n' \
  "$c16_wrapper" "$c16_scanner" "${c16_timer:-none}" "${c16_active:-none}" "${c16_next:-none}" \
  "${c16_result:-none}" "${c16_controls:-0}"
if [[ "$c16_wrapper" != "present" || "$c16_scanner" != "present" ]]; then
  echo "  WARN: work-c16-log-scan.sh and log-scan.mjs must ship side by side - the C16 re-run channel cannot work with only one"
fi
if [[ "$c16_timer" != "enabled" ]]; then
  echo "  WARN: work-c16-log-scan.timer not enabled - 正文/canary 检测仍只在有人手跑时发生（#96 C1 未生效）"
fi
rs_configured="$(grep '^WORK_RUNSTREAM_ORGS=' /etc/work/work-runstream-scan.env 2>/dev/null | tail -1 | cut -d= -f2- | tr -d "\"'" | wc -w)"
verify_scan_org_coverage runstream /etc/work/work-runstream-scan.env WORK_RUNSTREAM_ORGS
if [[ -n "$rs_timer" ]]; then
  rs_synced="$(runuser -u postgres -- psql -d work -X -At -v ON_ERROR_STOP=1 -c 'select count(*) from work.org' 2>/dev/null || echo '?')"
  echo "  orgs configured for gauges=${rs_configured:-0} orgs in directory=${rs_synced}"
  # 容差是临时值，必须能被读出来；#56 收口后应回到 0。
  rs_tolerance="$(grep '^WORK_RUNSTREAM_MAX_HELD_ON_TERMINAL=' /etc/work/work-runstream-scan.env 2>/dev/null | tail -1 | cut -d= -f2- | tr -d "\"'")"
  echo "  max_held_on_terminal tolerance=${rs_tolerance:-unit default} (2026-11-04 演练残留 2 笔，待裁 #56-A／B 后改回 0)"
fi

echo
echo "== listeners =="
ss -ltnp 2>/dev/null | awk 'NR == 1 || $4 ~ /:(8443|8444|8445|8446)$/'

echo
echo "== directory sync =="
psql_ro "select org_id || ' | ' || last_mode
  || ' | last_success=' || coalesce(last_success_at::text, '-')
  || ' | age=' || coalesce(round(extract(epoch from now() - last_success_at))::text, '-') || 's'
  || ' | error=' || coalesce(last_error, '-')
 from work.directory_sync_state order by org_id"

echo
echo "== in-flight runs =="
psql_ro "select coalesce(string_agg(state || '=' || n, ', '), 'none')
 from (select state, count(*) n from work.run
        where state in ('queued', 'active', 'waiting', 'cancel_requested')
        group by state) s"

echo
echo "== workflow switch =="
grep -hE '^(WORK_WORKFLOW_ADVANCE|WORK_TEMPORAL_WORKFLOW_TYPE)=' \
  /etc/work/work-worker.env /etc/work/work-relay.env 2>/dev/null \
  || echo "advance not enabled"

echo
echo "== journal warnings since $SINCE =="
journalctl --since "$SINCE" -p warning --no-pager \
  -u work-api -u work-relay -u work-worker -u work-authz \
  -u work-content-proxy -u work-egress -u work-runtime -u work-directory-sync \
  2>/dev/null | tail -40

echo
echo "== runtime listeners in journal =="
journalctl --since "$SINCE" --no-pager \
  -u work-authz -u work-content-proxy -u work-egress -u work-runtime \
  2>/dev/null | grep -iE 'listen' | tail -8

echo
echo "== leftover rollout artifacts =="
psql_ro "select coalesce((select 'role work_rollout_r0a present'
 from pg_roles where rolname = 'work_rollout_r0a'), 'temporary role absent')"
ls -1 /usr/local/bin/*.bak-* 2>/dev/null | tail -12 | sed 's/^/backup: /' || true

echo
echo "== 0036 audit_export_content_prefetch =="
# 0036 added work.prefetch_audit_export_content as a SECURITY DEFINER function so the download
# handler can read content_ref without burning the one-time ticket. The work_api role has no
# direct SELECT on work.audit_export (baseline 0002:5186), so this function is the only path.
psql_ro "select 'prefetch_function_exists=' || case when exists (
  select 1 from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'prefetch_audit_export_content'
) then 'true' else 'FALSE' end"
psql_ro "select 'prefetch_is_security_definer=' || p.prosecdef::text
  from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'prefetch_audit_export_content'"
psql_ro "select 'prefetch_pins_search_path=' || case when coalesce(
  (select bool_or(cfg::text like '%search_path%') from unnest(p.proconfig) as cfg),
  false) then 'true' else 'FALSE' end
  from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'prefetch_audit_export_content'"
psql_ro "select 'work_api_can_execute_prefetch=' || has_function_privilege(
  'work_api', 'work.prefetch_audit_export_content(text, text, text)', 'EXECUTE')::text"
psql_ro "select 'work_api_cannot_select_audit_export=' || case when has_table_privilege(
  'work_api', 'work.audit_export'::regclass, 'SELECT') then 'FALSE' else 'true' end"

echo
echo "== 0040 device_identity_and_workspace_grants =="
# A ledger row for 0040 only proves the file ran. These probes read the live catalog for the
# facts the increment is actually for: the nine tables, the three foreign keys 0017/0018 owed,
# the definer identity of all eleven commands, and the two index predicates that carry security
# meaning (one active session per device; a revoked device must not keep its key reserved).
psql_ro "select 'device_slice_table_count=' || case when (
  select count(*) from (values
    ('work.device'), ('work.device_pairing'), ('work.device_session'),
    ('work.device_session_ticket'), ('work.workspace_grant'),
    ('work.workspace_grant_succession'), ('work.execution_lease'),
    ('work.device_run_binding'), ('work.readonly_approval_grant')) v(name)
  where to_regclass(name) is not null) = 9 then 'true' else 'FALSE' end"
psql_ro "select 'device_fk_debt_repaid=' || case when (
  select count(*) from pg_constraint
  where conname in ('artifact_version_device_fkey', 'access_restriction_device_fkey',
                    'access_restriction_workspace_grant_fkey')
    and contype = 'f') = 3 then 'true' else 'FALSE' end"
psql_ro "select 'device_commands_definer_and_pinned=' || case when (
  select count(*) from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('pair_device', 'confirm_device_pairing', 'mint_device_session_ticket',
      'renew_device_certificate', 'activate_device_session', 'revoke_device',
      'register_workspace_grant', 'revoke_workspace_grant', 'rebind_run_workspace',
      'list_devices', 'list_workspace_grants')
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 11
  then 'true' else 'FALSE' end"
psql_ro "select 'device_commands_not_public=' || case when exists (
  select 1 from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('pair_device', 'confirm_device_pairing', 'mint_device_session_ticket',
      'renew_device_certificate', 'activate_device_session', 'revoke_device',
      'register_workspace_grant', 'revoke_workspace_grant', 'rebind_run_workspace',
      'list_devices', 'list_workspace_grants')
    and has_function_privilege('public', p.oid, 'EXECUTE')) then 'FALSE' else 'true' end"
psql_ro "select 'work_api_cannot_select_device=' || case when has_table_privilege(
  'work_api', 'work.device'::regclass, 'SELECT') then 'FALSE' else 'true' end"
psql_ro "select 'work_worker_cannot_select_workspace_grant=' || case when has_table_privilege(
  'work_worker', 'work.workspace_grant'::regclass, 'SELECT') then 'FALSE' else 'true' end"
# Both indexes must be UNIQUE *and* partial. A plain unique index on (org_id, device_id) would
# forbid a second session row ever existing; a plain unique index on the key thumbprint would
# make revocation permanent for that key, contradicting "重新配对生成新 ID".
psql_ro "select 'device_session_one_active_is_partial_unique=' || case when (
  select count(*) from pg_index i
  join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_session_one_active'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'device_key_unique_is_partial=' || case when (
  select count(*) from pg_index i
  join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_one_live_per_key'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'device_state_edges_registered=' || case when (
  select count(*) from work.state_transition
  where entity in ('device', 'device_pairing', 'device_session', 'device_session_ticket',
    'workspace_grant', 'execution_lease', 'device_run_binding', 'readonly_approval_grant')) = 25
  then 'true' else 'FALSE' end"
# The receipt index is what makes a replayed revoke/rebind a database fact rather than a
# convention the handler has to remember.
psql_ro "select 'device_command_receipt_index=' || case when (
  select count(*) from pg_index i
  join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_audit_device_command_receipt'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"

echo
echo "== 0041 local_run_orchestration =="
# A ledger row for 0041 only proves the file ran. The probes below read the live catalog
# for what the increment is for, including the one fact a ledger row cannot show: that
# rebind_run_workspace was actually RESTATED to reference device_checkpoint (0040 left it
# NULL on purpose), and that the restatement kept its definer identity (#87).
psql_ro "select 'checkpoint_table_present=' || case when to_regclass('work.device_checkpoint')
  is not null then 'true' else 'FALSE' end"
psql_ro "select 'checkpoint_baseline_shape=' || case when (
  select count(*) from pg_constraint
  where conname = 'device_checkpoint_baseline_shape' and contype = 'c') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'checkpoint_run_index_is_partial=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_checkpoint_run_recorded'
    and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'orchestration_commands_definer_and_pinned=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('create_device_run_binding', 'acknowledge_run_ready',
      'acquire_device_lease', 'renew_device_lease', 'record_device_checkpoint')
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 5
  then 'true' else 'FALSE' end"
psql_ro "select 'rebind_restated_reads_checkpoint=' || case when
  pg_get_functiondef('work.rebind_run_workspace(text,text,text,bigint,uuid,text,uuid,uuid,jsonb)'::regprocedure)
  like '%device_checkpoint%' then 'true' else 'FALSE' end"
psql_ro "select 'rebind_kept_definer_after_replace=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'rebind_run_workspace'
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'checkpoint_state_edge=' || case when (
  select count(*) from work.state_transition
  where entity = 'device_checkpoint' and from_state = 'recorded'
    and to_state = 'conflict') = 1 then 'true' else 'FALSE' end"
psql_ro "select 'lease_purpose_is_enforceable=' || case when (
  select count(*) from pg_constraint
  where conname = 'execution_lease_purpose_shape' and contype = 'c') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'work_api_cannot_select_checkpoint=' || case when has_table_privilege(
  'work_api', 'work.device_checkpoint'::regclass, 'SELECT') then 'FALSE' else 'true' end"

echo
echo "== 0042 local_actions_receipts_finish =="
# A ledger row for 0042 only proves the file ran. These probes read the live catalog for
# the facts the increment exists to create: the per-action carrier both predicates read,
# the two single-use keys that replace a permit table, the partial indexes that make
# "one final receipt" and "one accepted finish" database facts, the six-value supersede
# closed set, the nonce single-use index, and the two things a restatement can silently
# lose - the table reads that replaced the attestations, and the definer identity (#87).
psql_ro "select 'action_ledger_tables_present=' || case when (
  select count(*) from (values ('work.local_action'), ('work.device_dispatch'),
    ('work.device_receipt'), ('work.device_run_finish')) t(n)
  where to_regclass(t.n) is not null) = 4 then 'true' else 'FALSE' end"
psql_ro "select 'local_action_kind_closed=' || case when (
  select count(*) from pg_constraint
  where conname = 'local_action_kind_check' and contype = 'c') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'dispatch_permit_single_use=' || case when (
  select count(*) from pg_constraint
  where conname in ('device_dispatch_command_unique', 'device_dispatch_jti_unique')
    and contype = 'u') = 2 then 'true' else 'FALSE' end"
psql_ro "select 'dispatch_unresolved_index_is_partial=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_dispatch_unresolved'
    and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'dispatch_superseded_edge=' || case when (
  select count(*) from work.state_transition
  where entity = 'device_dispatch' and from_state = 'not_applicable'
    and to_state = 'superseded') = 1 then 'true' else 'FALSE' end"
psql_ro "select 'receipt_one_final_is_partial=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_receipt_one_final'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'receipt_provenance_shape=' || case when (
  select count(*) from pg_constraint
  where conname = 'device_receipt_provenance_shape' and contype = 'c') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'finish_one_accepted_is_partial=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_device_run_finish_one_accepted'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'finish_verdict_shape=' || case when (
  select count(*) from pg_constraint
  where conname = 'device_run_finish_verdict_shape' and contype = 'c') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'supersede_reason_six_values=' || case when (
  select count(*) from pg_constraint
  where conname = 'operation_supersede_reason_check' and contype = 'c'
    and pg_get_constraintdef(oid) like '%workspace_rebound%'
    and pg_get_constraintdef(oid) like '%tool_params_changed%') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'action_commands_definer_and_pinned=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('prepare_local_operation', 'consume_device_permit',
      'record_device_receipt', 'finish_local_run', 'finish_local_run_state',
      'consume_device_ack', 'decide_local_approval', 'revoke_readonly_grant',
      'list_readonly_grants')
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 9
  then 'true' else 'FALSE' end"
psql_ro "select 'approval_nonce_single_use=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'work_approval_decision_nonce_once'
    and i.indisunique and i.indpred is not null) = 1 then 'true' else 'FALSE' end"
psql_ro "select 'operation_set_hash_formula_defined=' || case when
  pg_get_functiondef('work.local_operation_set_hash(text,uuid)'::regprocedure)
  like '%result_hash%' then 'true' else 'FALSE' end"
# The restatement's two halves: the attestation keys became table reads, and seal_checked
# is gone rather than replaced. A restatement that kept the old keys would still pass a
# ledger check and still let an operator attest a fact the server can read itself.
# Comments are stripped first: the body's own comment says "seal_checked is DELETED", and
# a substring test over the whole definition would be fed by that sentence instead of by
# the code that does the work.
psql_ro "select 'resolution_reads_tables_not_attestations=' || case when (
  with body as (
    select regexp_replace(pg_get_functiondef(
      'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure),
      '--[^\n]*', '', 'g') as t)
  select count(*) from body
  where t like '%execution_lease%' and t like '%device_session%'
    and t not like '%seal_checked%' and t like '%journal_unavailable%') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'resolution_kept_definer_after_replace=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'issue_operation_resolution'
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'work_api_cannot_select_action_tables=' || case when (
  select count(*) from (values ('work.local_action'), ('work.device_dispatch'),
    ('work.device_receipt'), ('work.device_run_finish')) t(n)
  where has_table_privilege('work_api', t.n::regclass, 'SELECT')) = 0
  then 'true' else 'FALSE' end"

echo
echo "== 0043 local_artifact_replica_finalize =="
# 0043 is two tables, two new commands and one restatement, so the probes are split the same
# way: the closed sets that carry O-7 (single-value state) and O-17 (the nonce's two
# purposes), the two triggers that make "a replica never drifts from its version" and
# "neither table is edited after the fact" database facts rather than command behaviour,
# the definer identity of the two new writers plus the grant boundary that makes each of
# them the only way in, and last the one thing a restatement can silently lose - 0041's
# rebind did not consume a nonce, and step four of §12.12 only became true here.
psql_ro "select 'replica_and_nonce_tables_present=' || case when (
  select count(*) from (values ('work.artifact_replica'),
    ('work.consumed_possession_nonce')) t(n)
  where to_regclass(t.n) is not null) = 2 then 'true' else 'FALSE' end"
# O-7 was decided as 甲: the state column admits exactly one value. Compared as the whole
# definition, because a probe that only asked "does it mention published" would also pass
# on a set that grew a second value.
psql_ro "select 'replica_state_is_published_only=' || case when (
  select count(*) from pg_constraint
  where conname = 'artifact_replica_state_check' and contype = 'c'
    and pg_get_constraintdef(oid) = 'CHECK ((state = ''published''::text))') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'replica_location_is_local_only=' || case when (
  select count(*) from pg_constraint
  where conname = 'artifact_replica_location_check' and contype = 'c'
    and pg_get_constraintdef(oid) = 'CHECK ((location = ''local''::text))') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'replica_matches_version_trigger=' || case when (
  select count(*) from pg_trigger t join pg_class c on c.oid = t.tgrelid
  where c.relname = 'artifact_replica' and t.tgname = 'artifact_replica_matches_version'
    and not t.tgisinternal and t.tgtype::int & 2 = 2 and t.tgtype::int & 4 = 4) = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'replica_and_nonce_append_only=' || case when (
  select count(*) from pg_trigger t join pg_class c on c.oid = t.tgrelid
  where t.tgname in ('artifact_replica_append_only',
    'consumed_possession_nonce_append_only') and not t.tgisinternal) = 2
  then 'true' else 'FALSE' end"
# O-17 was decided as 乙: one general table. 0045 later added the possession-proof
# 'accept' purpose, so the closed set is the three current writers. Compare the whole
# definition: a fourth purpose turns this red. The nonce column deliberately has no
# shape CHECK, so nothing here asserts one.
psql_ro "select 'nonce_purpose_closed_set=' || case when (
  select count(*) from pg_constraint
  where conname = 'consumed_possession_nonce_purpose_check' and contype = 'c'
    and pg_get_constraintdef(oid) =
      'CHECK ((purpose = ANY (ARRAY[''user_version''::text, ''workspace_rebind''::text, ''accept''::text])))') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'nonce_key_is_org_and_nonce=' || case when (
  select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
  where c.relname = 'consumed_possession_nonce_pkey' and i.indisunique
    and pg_get_indexdef(i.indexrelid) =
      'CREATE UNIQUE INDEX consumed_possession_nonce_pkey '
      || 'ON work.consumed_possession_nonce USING btree (org_id, nonce)') = 1
  then 'true' else 'FALSE' end"
psql_ro "select 'local_finalize_pair_definer_and_pinned=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('finalize_local_artifact', 'create_local_user_artifact_version')
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']) = 2
  then 'true' else 'FALSE' end"
# Writer closure, read as an ACL rather than a grep: finalize is work_worker's, the user
# save is work_api's, and neither command is reachable through PUBLIC.
psql_ro "select 'local_finalize_worker_only=' || case when (
  has_function_privilege('work_worker',
    'work.finalize_local_artifact(text,uuid,uuid,jsonb)', 'EXECUTE')
  and not has_function_privilege('work_api',
    'work.finalize_local_artifact(text,uuid,uuid,jsonb)', 'EXECUTE')
  and not has_function_privilege('public',
    'work.finalize_local_artifact(text,uuid,uuid,jsonb)', 'EXECUTE')) then 'true' else 'FALSE' end"
psql_ro "select 'user_save_api_only=' || case when (
  has_function_privilege('work_api',
    'work.create_local_user_artifact_version(text,text,text,bigint,uuid,uuid,uuid,text,text,jsonb)',
    'EXECUTE')
  and not has_function_privilege('work_worker',
    'work.create_local_user_artifact_version(text,text,text,bigint,uuid,uuid,uuid,text,text,jsonb)',
    'EXECUTE')
  and not has_function_privilege('public',
    'work.create_local_user_artifact_version(text,text,text,bigint,uuid,uuid,uuid,text,text,jsonb)',
    'EXECUTE')) then 'true' else 'FALSE' end"
psql_ro "select 'validators_callable_by_no_one=' || case when (
  select count(*) from (values
    ('work.local_artifact_version_payload_valid(jsonb)'),
    ('work.user_version_proof_valid(jsonb)')) t(f)
  where has_function_privilege('work_api', t.f, 'EXECUTE')
     or has_function_privilege('work_worker', t.f, 'EXECUTE')
     or has_function_privilege('public', t.f, 'EXECUTE')) = 0
  then 'true' else 'FALSE' end"
psql_ro "select 'runtime_roles_cannot_touch_new_tables=' || case when (
  select count(*) from (values ('work_api'), ('work_worker'), ('work_directory'),
    ('work_governance_events'), ('work_operator'), ('work_ops')) r(role),
    (values ('work.artifact_replica'), ('work.consumed_possession_nonce')) t(n)
  where has_table_privilege(r.role, t.n, 'SELECT')
     or has_table_privilege(r.role, t.n, 'INSERT')
     or has_table_privilege(r.role, t.n, 'UPDATE')
     or has_table_privilege(r.role, t.n, 'DELETE')) = 0
  then 'true' else 'FALSE' end"
# The restatement, and the only part of it that is new: 0041's rebind offered a nonce it
# never spent, so §12.12 step four was prose. Comments are stripped first, because the
# body's own header says the old version "验签＋原子消费 nonce" in the past tense and a
# substring test would read that sentence instead of the statement that does the work.
psql_ro "select 'rebind_consumes_nonce_after_replace=' || case when (
  with body as (
    select regexp_replace(pg_get_functiondef(
      'work.rebind_run_workspace(text,text,text,bigint,uuid,text,uuid,uuid,jsonb)'::regprocedure),
      '--[^\n]*', '', 'g') as t)
  select count(*) from body
  where t like '%consumed_possession_nonce%' and t like '%workspace_rebind%'
    and t like '%nonce%') = 1
  then 'true' else 'FALSE' end"

# The definer identity of the restated rebind is not re-asserted here: the 0041 section
# above already reads prosecdef and the pinned search_path from the live tail, and that
# row is what catches a #87 regression introduced by this restatement.

# 0044 local approval reads: both owner-scoped definer reads exist, carry the pinned
# search_path, and reach work_api only through EXECUTE (no table privilege). A read
# face that lost SECURITY DEFINER would be unreachable for work_api (0024 grants no
# table privilege), so the definer bit is the load-bearing assertion, not decoration.
psql_ro "select 'approval_reads_are_definer_and_granted=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname in ('list_local_approvals', 'get_local_approval')
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 2
  and has_function_privilege('work_api',
        'work.list_local_approvals(text,text,text,text,int)', 'EXECUTE')
  and has_function_privilege('work_api',
        'work.get_local_approval(text,text,uuid)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0045 local acceptance: the Bearer-plane accept_local_task is a definer reachable by
# work_api only through EXECUTE, its possession-proof validator exists, and the single-use
# nonce table's purpose closed set was widened to include 'accept' (the CHECK is the carrier
# of single-use per purpose; losing 'accept' would make every local acceptance fail 23514).
psql_ro "select 'local_acceptance_is_definer_and_granted=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'accept_local_task'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and exists (
    select 1 from pg_proc p join pg_namespace n on n.oid = p.pronamespace
    where n.nspname = 'work' and p.proname = 'possession_proof_valid')
  and has_function_privilege('work_api',
        'work.accept_local_task(text,text,text,bigint,uuid,uuid,uuid,text,bigint,uuid,jsonb)', 'EXECUTE')
  and exists (
    select 1 from pg_constraint c
    join pg_class t on t.oid = c.conrelid
    join pg_namespace n on n.oid = t.relnamespace
    where n.nspname = 'work' and t.relname = 'consumed_possession_nonce'
      and c.conname = 'consumed_possession_nonce_purpose_check'
      and pg_get_constraintdef(c.oid) like '%accept%')
  then 'true' else 'FALSE' end"

# 0049 claim pending device resolutions: the gateway's server-signed downlink claims the
# un-acked resolution queue (pending->delivered) through this definer command, reachable by
# work_worker only through EXECUTE (0024 grants no table privilege on operation_resolution /
# device_run_binding / device_session). Losing the definer bit would make the queue
# unreachable for the gateway; granting work_api would widen the read+write face beyond the
# machine workload that owns the downlink.
psql_ro "select 'pending_resolutions_is_definer_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'claim_pending_device_resolutions'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.claim_pending_device_resolutions(text,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.claim_pending_device_resolutions(text,uuid,uuid)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0050 restated record_device_checkpoint with two new identity arguments. Count pronames, not
# oids: the old six-argument overload must be GONE (DROP + CREATE, not a second overload), and
# the surviving one must be definer with the pinned search_path and worker-only EXECUTE.
psql_ro "select 'checkpoint_command_is_bound_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'record_device_checkpoint'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.record_device_checkpoint(text,uuid,bigint,bigint,text,jsonb,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.record_device_checkpoint(text,uuid,bigint,bigint,text,jsonb,uuid,uuid)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0051 restated renew_device_lease with two new identity arguments. Count pronames, not
# oids: the old four-argument overload must be GONE (DROP + CREATE, not a second overload),
# and the surviving one must be definer with the pinned search_path and worker-only EXECUTE.
psql_ro "select 'lease_renewal_is_bound_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'renew_device_lease'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.renew_device_lease(text,uuid,int,bigint,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.renew_device_lease(text,uuid,int,bigint,uuid,uuid)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0052 added the read-only offer getter and restated acknowledge_run_ready with two identity
# arguments. Three facts a ledger row cannot show: the getter exists once, is definer with the
# pinned search_path and worker-only; it really is READ-ONLY (its body never UPDATEs the
# binding, so offered->ready stays acknowledge_run_ready's unique transition); and the old
# five-argument acknowledge_run_ready overload is GONE (DROP + CREATE, not a second overload).
psql_ro "select 'offer_getter_is_readonly_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'list_pending_device_offers'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.list_pending_device_offers(text,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.list_pending_device_offers(text,uuid,uuid)', 'EXECUTE')
  and pg_get_functiondef('work.list_pending_device_offers(text,uuid,uuid)'::regprocedure)
      not like '%UPDATE work.device_run_binding%'
  then 'true' else 'FALSE' end"

psql_ro "select 'run_ready_command_is_bound_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'acknowledge_run_ready'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.acknowledge_run_ready(text,uuid,bigint,text,jsonb,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.acknowledge_run_ready(text,uuid,bigint,text,jsonb,uuid,uuid)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0053 restated finish_local_run with two identity arguments. Four facts a ledger row cannot
# show: the old seven-argument overload is GONE (DROP + CREATE, not a second overload); it is
# definer with the pinned search_path and worker-only; BOTH gates are really in the body (the
# caller's session epoch check, and the lease compared against the CALLER rather than only
# against the binding, which is the whole point of the batch); and the internal sha256
# placeholder shape no longer appears, i.e. device_signature now demands the real ES256 form.
psql_ro "select 'run_finish_command_is_bound_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'finish_local_run'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)', 'EXECUTE')
  and pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)
      like '%v_lease.device_id <> p_device_id OR v_lease.session_id <> p_session_id%'
  and position('v_session.auth_epoch' in pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)) > 0
  and position('^sha256:' in pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)) = 0
  then 'true' else 'FALSE' end"

# 0053 change 3: the deliverable shape gate must exempt the REJECTED evidence row, otherwise a
# completed proposal with an empty deliverable list dies on 23514 while inserting its own refusal
# evidence and the device never receives the finish_precondition_failed verdict §6.4 step 4
# defines. The accepted path must still carry the original criterion, so the exemption is read as
# a disjunction rather than as a dropped constraint.
psql_ro "select 'finish_deliverable_gate_exempts_only_rejected=' || case when (
  select count(*) from pg_constraint c
  join pg_class t on t.oid = c.conrelid
  join pg_namespace n on n.oid = t.relnamespace
  where n.nspname = 'work' and t.relname = 'device_run_finish'
    and c.conname = 'device_run_finish_deliverable_shape'
    and pg_get_constraintdef(c.oid) like '%rejected%'
    and pg_get_constraintdef(c.oid) like '%deliverable_versions_valid%') = 1
  then 'true' else 'FALSE' end"

# 0061 relaxes ONE clause of finish_local_run and nothing else: the binding-vs-lease session
# equality, which 0053/0059 asserted unconditionally, becomes purpose-gated so a reconcile_finish
# lease minted after a reconnect (bound to the caller's fresh session, while device_run_binding
# still names the superseded session of the SAME device) can hand its history back. A ledger row
# cannot show the relaxation actually happened rather than the file merely running, so read the
# live body for three facts: the purpose-gated session clause is present; the old UNCONDITIONAL
# conjunction that tied the binding's session to the lease is GONE; and the caller gate 0053 added
# (lease vs p_device_id/p_session_id) still holds, so the relax is bounded to the calling device
# and never to a foreign one.
psql_ro "select 'run_finish_cross_session_reconcile_gated=' || case when
    pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)
      like '%v_lease.purpose = ''execute'' AND v_binding.session_id <> v_lease.session_id%'
  and position('v_binding.device_id <> v_lease.device_id OR v_binding.session_id <> v_lease.session_id' in
      pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)) = 0
  and pg_get_functiondef('work.finish_local_run(text,uuid,uuid,uuid,bigint,bigint,jsonb,uuid,uuid)'::regprocedure)
      like '%v_lease.device_id <> p_device_id OR v_lease.session_id <> p_session_id%'
  -- 0061 change 2: the reconcile_finish mint reclaims the run's active-lease slot, otherwise the
  -- relaxation above cannot be reached (the mint dies on work_execution_lease_one_active_per_run).
  and pg_get_functiondef('work.acquire_device_lease(text,uuid,uuid,uuid,bigint,text,uuid,int)'::regprocedure)
      like '%AND purpose = ''execute'' AND device_id = p_device_id%'
  and pg_get_functiondef('work.acquire_device_lease(text,uuid,uuid,uuid,bigint,text,uuid,int)'::regprocedure)
      like '%SET state = ''expired''%dead.state <> ''active''%'
  -- 0061 change 3: the mint's REPLAY branch re-checked the binding against the caller's session with
  -- no purpose gate (0059:587-590), so the second lease_acquire of a cross-session hand-back was
  -- refused even though the fresh mint never demanded that equality. Assert the gated form is in and
  -- the un-gated equality is out.
  and pg_get_functiondef('work.acquire_device_lease(text,uuid,uuid,uuid,bigint,text,uuid,int)'::regprocedure)
      like '%OR (v_lease.purpose = ''execute''%'
  and position('OR v_binding.session_id IS DISTINCT FROM p_session_id THEN' in -- schema-ref-exempt: 匹配 pg_get_functiondef 正文的常量串（PL/pgSQL 形参名），不是值班可执行的表引用
      pg_get_functiondef('work.acquire_device_lease(text,uuid,uuid,uuid,bigint,text,uuid,int)'::regprocedure)) = 0
  then 'true' else 'FALSE' end"

# 0062 adds the ONE server fact device-design §3.3 needs so the hand-back does not read as a stuck
# task: a live reconcile_finish lease on this Run. A ledger row proves the file ran, not that the
# projection says what §3.3 means, so read catalog attributes and prosrc for four things. ① the
# judgment is exactly purpose='reconcile_finish' AND state='active' AND expires_at > now() — the
# three together are what makes 0040:876-877's one-active-lease-per-run index turn "a hand-back lease
# exists" into "this run is handing back", and a predicate missing expires_at would report the
# hand-back forever because 0051/J12 lets an expired lease sit in the table; ② the response is the
# two keys §3.3 asks about and nothing else; ③ the definer actually carries SECURITY DEFINER plus
# the pinned search_path (CREATE OR REPLACE inherits neither, and without them the read of the
# work_owner-only lease table fails as work_api); ④ ownership is answered as not-found in BOTH
# branches - missing Run and foreign Task - so the face never confirms that somebody else's Run
# exists. Catalog attributes avoid depending on pg_get_functiondef's printable formatting.
psql_ro "select 'run_history_handback_projects_the_lease=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'run_history_handback'
    and pg_get_function_identity_arguments(p.oid) =
        'p_org_id text, p_run_id uuid, p_actor_subject_id text'
    and p.prosecdef
    and p.proconfig @> array['search_path=work, pg_catalog']
    and p.prosrc like '%AND l.state = ''active''%'
    and p.prosrc like '%AND l.purpose = ''reconcile_finish''%'
    and p.prosrc like '%AND l.expires_at > now()%'
    and p.prosrc like '%jsonb_build_object(%'
    and p.prosrc like '%''run_id'', run_row.id%'
    and p.prosrc like '%''history_handback'', v_handback%'
    and (length(p.prosrc) - length(replace(p.prosrc, 'RAISE EXCEPTION ''task_not_found''', '')))
        / length('RAISE EXCEPTION ''task_not_found''') = 2
) = 1 then 'true' else 'FALSE' end"

# 0054 restated prepare_local_operation for the real device signature. A ledger row cannot show
# that the placeholder is actually gone: the whole point of the increment is that a genuine
# ES256 action_prepare (86 base64url characters) stops being refused as invalid_request, while
# the old sha256 placeholder form is no longer accepted. Also assert the restatement kept the
# definer + pinned search_path (CREATE OR REPLACE inherits neither) and the worker-only EXECUTE,
# and that the lease/fence gates the new frame keys feed are still in the body.
psql_ro "select 'local_action_prepare_demands_real_signature=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'prepare_local_operation'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)', 'EXECUTE')
  and position('^[A-Za-z0-9_-]{86}' in pg_get_functiondef('work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('^sha256:' in pg_get_functiondef('work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) = 0
  and position('v_lease.purpose' in pg_get_functiondef('work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('stale_fence' in pg_get_functiondef('work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0055 made the permit server-minted. A ledger row cannot show that the OLD input-permit
# overload is gone (DROP + CREATE, not a second overload), that the command now takes the
# permit key id instead of a document, or that the mint really happens after the CAS. The
# last fact is read as the order of two markers in the body: the CAS update precedes the
# jti mint, which is what device-design §3.3 requires ("签发发生在 dispatch CAS 持久提交之后").
psql_ro "select 'device_permit_is_minted_after_the_cas_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'consume_device_permit'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)', 'EXECUTE')
  and position('p_permit' in pg_get_functiondef('work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure)) = 0
  and position('v_jti := gen_random_uuid()' in pg_get_functiondef('work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure)) > 0
  and position('state = ''dispatching''' in pg_get_functiondef('work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure))
      < position('v_jti := gen_random_uuid()' in pg_get_functiondef('work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure))
  then 'true' else 'FALSE' end"

# 0063 is the device_local execution/usage spine: permit consumption must create an active
# runtime execution with the +2s lease margin, and the adapter result writer must be a
# worker-only definer that records device_adapter/device_local usage and settles quota.
psql_ro "select 'device_model_execution_and_usage_are_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname in
    ('register_device_model_execution','complete_device_model_execution','record_device_model_result')
    and p.prosecdef and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 3
  and not has_function_privilege('work_worker',
    'work.register_device_model_execution(text,uuid,uuid,uuid,uuid,uuid,uuid,text,text,timestamptz)', 'EXECUTE')
  and not has_function_privilege('work_worker',
    'work.complete_device_model_execution(text,uuid,text)', 'EXECUTE')
  and has_function_privilege('work_worker',
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)', 'EXECUTE')
  and not has_function_privilege('work_api',
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)', 'EXECUTE')
  and position('register_device_model_execution' in pg_get_functiondef(
    'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure)) > 0
  and position('interval ''2 seconds''' in pg_get_functiondef(
    'work.register_device_model_execution(text,uuid,uuid,uuid,uuid,uuid,uuid,text,text,timestamptz)'::regprocedure)) > 0
  and position('''active''' in pg_get_functiondef(
    'work.register_device_model_execution(text,uuid,uuid,uuid,uuid,uuid,uuid,text,text,timestamptz)'::regprocedure)) > 0
  and position('device_adapter' in pg_get_functiondef(
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) > 0
  and position('device_local' in pg_get_functiondef(
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) > 0
  and position('settle_quota' in pg_get_functiondef(
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) > 0
  and position('quota_reservation_not_held' in pg_get_functiondef(
    'work.record_device_model_result(text,uuid,uuid,uuid,uuid,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) > 0
  and position('device_adapter' in pg_get_functiondef(
    'work.finish_operation_from_receipt(text,uuid,text,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) = 0
  and position('device_local' in pg_get_functiondef(
    'work.finish_operation_from_receipt(text,uuid,text,text,text,text,date,bigint,bigint,bigint,bigint)'::regprocedure)) = 0
  and (select count(*) from pg_constraint c
       join pg_class t on t.oid = c.conrelid
       join pg_namespace n on n.oid = t.relnamespace
       where n.nspname = 'work' and t.relname in ('operation_usage_fact','operation_resolution')
         and c.conname in ('operation_usage_fact_usage_source_check',
                           'operation_resolution_usage_source_check')
         and pg_get_constraintdef(c.oid) like '%device_adapter%') = 2
  then 'true' else 'FALSE' end"

# 0064 makes the degradation decision basis server-authored. The lease expiry and
# identity facts must be persisted, and a caller-provided server_basis must be overwritten.
psql_ro "select 'resolution_audit_basis_is_server_authored=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'issue_operation_resolution'
    and p.prosecdef and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)', 'EXECUTE')
  and not has_function_privilege('work_api',
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)', 'EXECUTE')
  and position('v_evidence || jsonb_build_object(''server_basis'', v_basis)' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''expires_at'', l.expires_at' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''device_id'', l.device_id' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''session_id'', l.session_id' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''dispatch_gate_present''' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('jsonb_typeof(p_evidence) <> ''object''' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''journal_unavailable''' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''caller_attestation''' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and position('''ticket_id''' in pg_get_functiondef(
    'work.issue_operation_resolution(text,uuid,text,text,text,text,text,jsonb)'::regprocedure)) > 0
  and has_function_privilege('work_api',
    'work.list_run_reconciliations(text,uuid,text)', 'EXECUTE')
  and position('''reservations'', ''server_basis'')' in pg_get_functiondef(
    'work.list_run_reconciliations(text,uuid,text)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0065 lets a late successful receipt settle an unknown Operation as reconciled, without
# inventing the forbidden direct unknown -> succeeded edge.
psql_ro "select 'late_success_receipt_reconciles_unknown=' || case when (
  select count(*) from work.resolution_state_map
  where resolution_state = 'succeeded' and operation_state = 'reconciled') = 1
  and not exists (select 1 from work.state_transition
    where entity = 'operation' and from_state = 'unknown' and to_state = 'succeeded')
  and exists (select 1 from work.state_transition
    where entity = 'operation' and from_state = 'unknown' and to_state = 'reconciled')
  then 'true' else 'FALSE' end"

# 0066 closes the second J12 enforcement point: permit consumption requires an execute
# lease, so a reconcile_finish lease cannot mint a new device_dispatch permit.
psql_ro "select 'reconcile_lease_cannot_mint_permit=' || case when (
  position('v_lease.purpose <> ''execute''' in pg_get_functiondef(
    'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure)) > 0
  and position('v_lease.purpose <> ''execute''' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0067 rejects both listed overlaps and consumed events omitted from a gap report.
psql_ro "select 'gap_report_rejects_consumed_interval=' || case when (
  position('c.event_seq >= report_row.from_seq' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text,text[])'::regprocedure)) > 0
  and position('c.event_seq < report_row.to_seq_exclusive' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text,text[])'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0068 gives the puller a tenant-scoped cursor getter without granting table reads.
psql_ro "select 'governance_cursor_getter=' || case when (
  position('RETURN (SELECT last_event_seq FROM work.governance_event_cursor' in pg_get_functiondef(
    'work.governance_event_cursor_current(text)'::regprocedure)) > 0
  and position('current_setting(''app.org_id'', true)' in pg_get_functiondef(
    'work.governance_event_cursor_current(text)'::regprocedure)) > 0
  and has_function_privilege('work_governance_events',
    'work.governance_event_cursor_current(text)'::regprocedure, 'EXECUTE')
  and not has_table_privilege('work_governance_events', 'work.governance_event_cursor', 'SELECT')
  and position('p_gap_attestation ->> ''coverage''' in pg_get_functiondef(
    'work.consume_governance_events(text,jsonb,jsonb,bigint)'::regprocedure)) > 0
  and has_function_privilege('work_governance_events',
    'work.record_governance_gap(text,jsonb,bigint)'::regprocedure, 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0069 makes binding creation atomic and keeps the pre-created lease non-executable
# until the exact lease has a committed device_lease.acquired receipt.
psql_ro "select 'atomic_binding_activation=' || case when (
  position('work.activate_device_run_binding(' in pg_get_functiondef(
    'work.create_device_run_binding(text,uuid,uuid,uuid,bigint,text,jsonb)'::regprocedure)) > 0
  and position('work.acquire_run(' in pg_get_functiondef(
    'work.activate_device_run_binding(text,uuid,bigint,int)'::regprocedure)) > 0
  and position('work.resume_run(' in pg_get_functiondef(
    'work.activate_device_run_binding(text,uuid,bigint,int)'::regprocedure)) > 0
  and position('device_lease.acquired' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('device_lease.acquired' in pg_get_functiondef(
    'work.consume_device_permit(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)'::regprocedure)) > 0
  and not has_function_privilege('work_worker',
    'work.activate_device_run_binding(text,uuid,bigint,int)'::regprocedure, 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0070 records model results outside the ACTION receipt sequence, with replay identity,
# immutable dispatch ownership, optional quota settlement and worker-only execution.
psql_ro "select 'independent_model_result_reconciliation=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'record_device_model_result_frame'
    and p.prosecdef and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure, 'EXECUTE')
  and not has_function_privilege('work_api',
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure, 'EXECUTE')
  and (select relrowsecurity and relforcerowsecurity from pg_class c
       join pg_namespace n on n.oid = c.relnamespace
       where n.nspname = 'work' and c.relname = 'device_model_result')
  and (select count(*) from pg_constraint c
       join pg_class t on t.oid = c.conrelid
       join pg_namespace n on n.oid = t.relnamespace
       where n.nspname = 'work' and t.relname = 'device_model_result'
         and c.contype = 'u'
         and pg_get_constraintdef(c.oid) like '%(operation_id, attempt_id)%') = 1
  and position('work.mark_operation_unknown(' in pg_get_functiondef(
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure)) > 0
  and position('work.issue_operation_resolution(' in pg_get_functiondef(
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure)) > 0
  and position('work.settle_quota(' in pg_get_functiondef(
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure)) > 0
  and position('v_reservation.id IS NOT NULL' in pg_get_functiondef(
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure)) > 0
  and position('work.record_device_receipt(' in pg_get_functiondef(
    'work.record_device_model_result_frame(text,uuid,jsonb)'::regprocedure)) = 0
  then 'true' else 'FALSE' end"

# 0071 makes supersedes executable: old actions terminate before replacements, every supersede
# requires fresh approval, resend needs undelivered evidence, and active overflow commits
# waiting(input) plus a closed error result in the same transaction.
psql_ro "select 'supersede_limit_waiting_input=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'prepare_local_operation'
    and p.prosecdef and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and position('work.sha256_text(v_assertion::text)' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('work.cancel_operation(' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure))
      < position('work.create_operation(' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure))
  and position('AND NOT v_is_supersede' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('delivery_state = ''undelivered''' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and exists (select 1 from work.state_transition
              where entity='device_dispatch' and from_state='undelivered' and to_state='superseded')
  and position('run.supersede_limit_wait' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('wait_reason = ''input''' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  and position('''error'', ''supersede_limit_exceeded''' in pg_get_functiondef(
    'work.prepare_local_operation(text,uuid,uuid,uuid,uuid,bigint,bigint,jsonb)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0072 keeps the UI's n/5 budget on the same active-bucket predicate as prepare. The
# frozen R0a operation list has no supersede_reason, so its #n suffix cannot be reused.
psql_ro "select 'run_supersede_budgets=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'run_supersede_budgets'
    and p.prosecdef and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_api',
        'work.run_supersede_budgets(text,uuid,text)', 'EXECUTE')
  and position('''workspace_rebound'', ''tool_params_changed''' in pg_get_functiondef(
    'work.run_supersede_budgets(text,uuid,text)'::regprocedure)) > 0
  and position('''active_supersede_limit'', 5' in pg_get_functiondef(
    'work.run_supersede_budgets(text,uuid,text)'::regprocedure)) > 0
  and position('budgets.active_supersede_count >= 5' in pg_get_functiondef(
    'work.run_supersede_budgets(text,uuid,text)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0073 replaces the interim org-admin gate with Host's fine-grained seat.write permission.
psql_ro "select 'governance_cursor_seat_write=' || case when (
  position('''org.work.seat.write'' = ANY' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text,text[])'::regprocedure)) > 0
  and position('work.assert_org_admin' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text,text[])'::regprocedure)) = 0
  and position('admin_access_denied' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text)'::regprocedure)) > 0
  and position('work.assert_org_admin' in pg_get_functiondef(
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text)'::regprocedure)) = 0
  and has_function_privilege('work_api',
    'work.advance_governance_event_cursor(text,bigint,uuid,text,text,text,text[])'::regprocedure, 'EXECUTE')
  then 'true' else 'FALSE' end"

# 0074 binds the real ES256 proof shape, five-minute freshness and current device session.
psql_ro "select 'grant_succession_proof_verified=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work' and p.proname = 'grant_succession_proof_valid'
    and p.prosecdef is false) = 1
  and position('''<> 10''' in pg_get_functiondef(
    'work.grant_succession_proof_valid(jsonb)'::regprocedure)) > 0
  and position('''{86}''' in pg_get_functiondef(
    'work.grant_succession_proof_valid(jsonb)'::regprocedure)) > 0
  and position('work.grant_succession_proof_valid' in pg_get_functiondef(
    'work.rebind_run_workspace(text,text,text,bigint,uuid,text,uuid,uuid,jsonb)'::regprocedure)) > 0
  and position('''interval ''5 minutes''' in pg_get_functiondef(
    'work.rebind_run_workspace(text,text,text,bigint,uuid,text,uuid,uuid,jsonb)'::regprocedure)) > 0
  and position('v_session.auth_epoch' in pg_get_functiondef(
    'work.rebind_run_workspace(text,text,text,bigint,uuid,text,uuid,uuid,jsonb)'::regprocedure)) > 0
  and has_function_privilege('work_api',
    'work.workspace_rebind_signing_key(text,text,uuid,uuid)'::regprocedure, 'EXECUTE')
  then 'true' else 'FALSE' end"

# The permit document is durable evidence on the dispatch row, not a second single-use
# authority: the column is NOT NULL, the closed 28-key validator is a real CHECK, and the
# guard treats it as immutable like every other content column.
psql_ro "select 'dispatch_permit_is_immutable_closed_evidence=' || case when (
  select count(*) from pg_attribute a
  join pg_class t on t.oid = a.attrelid
  join pg_namespace n on n.oid = t.relnamespace
  where n.nspname = 'work' and t.relname = 'device_dispatch'
    and a.attname = 'permit' and a.attnotnull and not a.attisdropped) = 1
  and (select count(*) from pg_constraint c
       join pg_class t on t.oid = c.conrelid
       join pg_namespace n on n.oid = t.relnamespace
       where n.nspname = 'work' and t.relname = 'device_dispatch'
         and c.conname = 'device_dispatch_permit_shape'
         and pg_get_constraintdef(c.oid) like '%device_permit_valid%') = 1
  and position('NEW.permit' in pg_get_functiondef('work.device_dispatch_guard()'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# The command claim is the heartbeat-driven entry point, so it must carry the same caller
# gates as the rest of the device plane and must not advance delivery_state (only
# not_applicable -> superseded is registered, and §3.1 has no command_ack frame).
psql_ro "select 'command_claim_is_bound_and_worker_only=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'claim_pending_device_commands'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.claim_pending_device_commands(text,uuid,uuid,text)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.claim_pending_device_commands(text,uuid,uuid,text)', 'EXECUTE')
  and position('v_session.auth_epoch' in pg_get_functiondef('work.claim_pending_device_commands(text,uuid,uuid,text)'::regprocedure)) > 0
  and position('device_revoked' in pg_get_functiondef('work.claim_pending_device_commands(text,uuid,uuid,text)'::regprocedure)) > 0
  and position('delivery_state' in pg_get_functiondef('work.claim_pending_device_commands(text,uuid,uuid,text)'::regprocedure)) = 0
  then 'true' else 'FALSE' end"

# 0056 added the device cancel face. A ledger row cannot show that the getter is genuinely
# read-only (ruled: cancel_requested + control_revision is already a durable fact, so re-push
# needs no delivered state), that its targeting is RUN-level through the latest binding rather
# than session-level (a cancel must survive a reconnect), or that it is worker-only.
psql_ro "select 'pending_cancel_getter_is_read_only_and_run_targeted=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'list_pending_device_cancels'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.list_pending_device_cancels(text,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.list_pending_device_cancels(text,uuid,uuid)', 'EXECUTE')
  and position('UPDATE' in pg_get_functiondef('work.list_pending_device_cancels(text,uuid,uuid)'::regprocedure)) = 0
  and position('INSERT' in pg_get_functiondef('work.list_pending_device_cancels(text,uuid,uuid)'::regprocedure)) = 0
  and position('device_run_binding' in pg_get_functiondef('work.list_pending_device_cancels(text,uuid,uuid)'::regprocedure)) > 0
  and position('MAX(b2.binding_revision)' in pg_get_functiondef('work.list_pending_device_cancels(text,uuid,uuid)'::regprocedure)) > 0
  and position('cancel_requested' in pg_get_functiondef('work.list_pending_device_cancels(text,uuid,uuid)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# The ack records the stop fact and settles Operations; it must NOT write run.state, because
# 0042 made finish_local_run_state the local Run's only terminal writer and §3.1's semantics
# are "stopped 只确认本地可控进程停止，不宣称外部动作未发生". Also assert the closed
# stopped/unknown vocabulary, the real 86-character ES256 shape, the revision gate, and that
# an 'unknown' assertion leaves an in-flight Operation dispatching rather than claiming a stop
# the device never made.
psql_ro "select 'cancel_ack_settles_operations_without_writing_run_state=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'acknowledge_device_cancel'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)', 'EXECUTE')
  and position('UPDATE work.run' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) = 0
  and position('work.cancel_operation' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) > 0
  and position('NOT IN (''stopped'', ''unknown'')' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) > 0
  and position('^[A-Za-z0-9_-]{86}' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) > 0
  and position('revision_conflict' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) > 0
  and position('v_operation.state = ''dispatching'' AND p_stopped_or_unknown = ''unknown''' in pg_get_functiondef('work.acknowledge_device_cancel(text,uuid,bigint,text,bigint,uuid,uuid,text)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# 0057 gave cancellation_intent's consumed/dead_letter states their first writers. The replay
# edge is a ROW in work.state_transition, so no catalog section can show it: without it ops
# replay is uncallable (no_delete plus the composite PK also forbid expressing a replay as a
# fresh row). `consumed` must stay terminal - the guard refuses consumed->dead_letter and no
# consumed->pending edge may exist, or a settled intent could be re-opened.
psql_ro "select 'cancellation_replay_edge_registered_and_consumed_terminal=' || case when (
  select count(*) from work.state_transition
  where entity = 'cancellation_intent' and from_state = 'dead_letter' and to_state = 'pending') = 1
  and (select count(*) from work.state_transition
       where entity = 'cancellation_intent' and from_state = 'consumed') = 0
  and (select count(*) from work.state_transition
       where entity = 'cancellation_intent') = 3
  and has_function_privilege('work_ops',
        'work.requeue_cancellation_dead_letter(text,uuid,uuid,text,text)', 'EXECUTE')
  and not has_function_privilege('work_worker',
        'work.requeue_cancellation_dead_letter(text,uuid,uuid,text,text)', 'EXECUTE')
  then 'true' else 'FALSE' end"

# The consumer must re-check §6.1's predicate per scope inside the Task lock rather than
# trusting the producer, must NOT test deny.state (a released deny still cancels its old Runs),
# and must not become a Run terminal writer. All four scope branches are asserted present
# because a missing one silently narrows or widens the cancel range.
psql_ro "select 'cancellation_consumer_rechecks_scope_and_writes_no_terminal_state=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'consume_cancellation_intent'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.consume_cancellation_intent(text,uuid,uuid)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.consume_cancellation_intent(text,uuid,uuid)', 'EXECUTE')
  and position('WHEN ''org''' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  and position('WHEN ''member''' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  and position('WHEN ''device''' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  and position('WHEN ''grant''' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  and position('admission_access_epoch' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  and position('v_deny.state' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) = 0
  and position('SET state = ''canceled''' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) = 0
  and position('cancel_signal' in pg_get_functiondef('work.consume_cancellation_intent(text,uuid,uuid)'::regprocedure)) > 0
  then 'true' else 'FALSE' end"

# §6.1's ladder is 1s..60s with dead-letter at 10 and an alert; the outbox precedent's ceiling
# is 300s, so a copy-paste of that ladder would silently retry five times longer than ruled.
# The claim caps are DB facts too: a producer-side cap would drop cancellations (0023:103).
psql_ro "select 'cancellation_ladder_and_claim_caps_match_the_ruling=' || case when (
  select count(*) from pg_proc p join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'work'
    and p.proname = 'fail_cancellation_intent'
    and p.prosecdef
    and p.proconfig @> ARRAY['search_path=work, pg_catalog']) = 1
  and has_function_privilege('work_worker',
        'work.fail_cancellation_intent(text,uuid,uuid,boolean)', 'EXECUTE')
  and position('LEAST(power(2, v_attempts - 1), 60)' in pg_get_functiondef('work.fail_cancellation_intent(text,uuid,uuid,boolean)'::regprocedure)) > 0
  and position('v_attempts >= 10' in pg_get_functiondef('work.fail_cancellation_intent(text,uuid,uuid,boolean)'::regprocedure)) > 0
  and position('cancellation_intent.dead_lettered' in pg_get_functiondef('work.fail_cancellation_intent(text,uuid,uuid,boolean)'::regprocedure)) > 0
  and position('LEAST(GREATEST(COALESCE(p_task_limit, 100), 1), 100)' in pg_get_functiondef('work.claim_pending_cancellation_intents(text,integer,integer)'::regprocedure)) > 0
  and position('LEAST(GREATEST(COALESCE(p_intent_limit, 500), 1), 500)' in pg_get_functiondef('work.claim_pending_cancellation_intents(text,integer,integer)'::regprocedure)) > 0
  and has_function_privilege('work_worker',
        'work.claim_pending_cancellation_intents(text,integer,integer)', 'EXECUTE')
  and not has_function_privilege('work_api',
        'work.claim_pending_cancellation_intents(text,integer,integer)', 'EXECUTE')
  then 'true' else 'FALSE' end"

echo
if [[ "$FAILURES" -ne 0 ]]; then
  # Loud and non-zero: the transcript above already says which check failed, so a pipeline cannot
  # treat printed FALSE verdicts as a pass. WARN lines about not-yet-deployed packaging (drill
  # binaries, restore drill) stay out of the count; scan org coverage is asserted above.
  echo "FAIL: ${FAILURES} acceptance check(s) answered FALSE/MISSING or could not run; see failed verdicts and reasons above" >&2
  exit 1
fi
echo "OK: every acceptance verdict read true/present (WARN lines above, if any, are deployment state)"
