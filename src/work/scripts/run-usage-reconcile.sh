#!/usr/bin/env bash
# Read-only model usage/dispatch reconciliation; anomalies are reported, never repaired.
set -uo pipefail

SQL="$(dirname "$0")/usage-reconcile.sql"
REQUIRED=(
  succeeded_model_without_usage_fact unknown_model_ops consumed_without_receipt
  stale_unknown_model_ops stale_consumed_without_receipt terminal_held_reservations
  usage_facts counted_usage_facts
)
STALE_HOURS="${WORK_USAGE_RECONCILE_STALE_HOURS:-168}"
FAIL_ON_DRIFT="${WORK_USAGE_RECONCILE_FAIL_ON_DRIFT:-0}"

if [ -z "${WORK_DATABASE_URL:-}" ]; then
  echo "run-usage-reconcile: WORK_DATABASE_URL is required" >&2
  exit 1
fi
if [ ! -f "$SQL" ]; then
  echo "run-usage-reconcile: missing $SQL - release run-usage-reconcile.sh and usage-reconcile.sql together" >&2
  exit 1
fi
if [ -z "${WORK_USAGE_RECONCILE_ORGS:-}" ]; then
  echo "run-usage-reconcile: WORK_USAGE_RECONCILE_ORGS is empty; nothing to reconcile" >&2
  exit 1
fi
if [[ "$STALE_HOURS" =~ ^[1-9][0-9]*$ ]]; then
  :
else
  echo "run-usage-reconcile: WORK_USAGE_RECONCILE_STALE_HOURS must be a positive integer" >&2
  exit 1
fi
if [ "$FAIL_ON_DRIFT" != "0" ] && [ "$FAIL_ON_DRIFT" != "1" ]; then
  echo "run-usage-reconcile: WORK_USAGE_RECONCILE_FAIL_ON_DRIFT must be 0 or 1" >&2
  exit 1
fi

scan_errors=0
drift_total=0
org_count=0
shopt -s nullglob

for org in $WORK_USAGE_RECONCILE_ORGS; do
  org_count=$((org_count + 1))
  out=$(psql "$WORK_DATABASE_URL" -X -q -At -v ON_ERROR_STOP=1 -v org="$org" \
        -v stale_hours="$STALE_HOURS" -f "$SQL" 2>&1)
  rc=$?
  if [ "$rc" != "0" ]; then
    echo "run-usage-reconcile: org $org FAILED (psql rc=$rc)" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi

  unset values
  declare -A values=()
  while IFS= read -r line; do
    case "$line" in
      gauge=*)
        name=${line#gauge=}
        name=${name%% value=*}
        val=${line#* value=}
        values["$name"]="$val"
        ;;
      missing_fact=*|unknown_op=*|consumed_no_receipt=*)
        printf 'run-usage-reconcile: DETAIL org=%s %s\n' "$org" "$line"
        ;;
    esac
  done <<< "$out"

  missing=()
  for key in "${REQUIRED[@]}"; do
    if [[ ! "${values[$key]:-}" =~ ^[0-9]+$ ]]; then
      missing+=("$key")
    fi
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "run-usage-reconcile: org $org returned invalid or missing ${missing[*]}" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi

  missing_facts=${values[succeeded_model_without_usage_fact]}
  unknown_ops=${values[unknown_model_ops]}
  consumed=${values[consumed_without_receipt]}
  held=${values[terminal_held_reservations]}
  drift=$((missing_facts + unknown_ops + consumed + held))
  drift_total=$((drift + drift_total))
  line="org=$org succeeded_model_without_usage_fact=$missing_facts unknown_model_ops=$unknown_ops consumed_without_receipt=$consumed stale_unknown_model_ops=${values[stale_unknown_model_ops]} stale_consumed_without_receipt=${values[stale_consumed_without_receipt]} terminal_held_reservations=$held usage_facts=${values[usage_facts]} counted_usage_facts=${values[counted_usage_facts]}"
  echo "run-usage-reconcile: RECONCILE $line"
  if [ "$drift" -gt 0 ]; then
    echo "run-usage-reconcile: DRIFT $line" >&2
  fi
done

echo "run-usage-reconcile summary: orgs=$org_count scan_errors=$scan_errors drift=$drift_total stale_hours=$STALE_HOURS fail_on_drift=$FAIL_ON_DRIFT"
if [ "$scan_errors" -gt 0 ]; then
  exit 1
fi
if [ "$FAIL_ON_DRIFT" = "1" ] && [ "$drift_total" -gt 0 ]; then
  exit 2
fi
exit 0
