#!/usr/bin/env bash
# Read-only Content Store reconciliation; anomalies are reported, never repaired.
set -uo pipefail

SQL="$(dirname "$0")/content-reconcile.sql"
REQUIRED=(content_refs content_ref_ids content_shared_refs shred_stuck)
GRACE_MINUTES="${WORK_CONTENT_RECONCILE_GRACE_MINUTES:-15}"
FAIL_ON_DRIFT="${WORK_CONTENT_RECONCILE_FAIL_ON_DRIFT:-0}"

if [ -z "${WORK_DATABASE_URL:-}" ]; then
  echo "run-content-reconcile: WORK_DATABASE_URL is required" >&2
  exit 1
fi
if [ ! -f "$SQL" ]; then
  echo "run-content-reconcile: missing $SQL - release run-content-reconcile.sh and content-reconcile.sql together" >&2
  exit 1
fi
if [ -z "${WORK_CONTENT_RECONCILE_ORGS:-}" ]; then
  echo "run-content-reconcile: WORK_CONTENT_RECONCILE_ORGS is empty; nothing to reconcile" >&2
  exit 1
fi
if [ -z "${WORK_CONTENT_DIR:-}" ] || [ ! -d "$WORK_CONTENT_DIR" ]; then
  echo "run-content-reconcile: WORK_CONTENT_DIR must name an existing content root" >&2
  exit 1
fi
if [[ "$GRACE_MINUTES" =~ ^[0-9]+$ ]]; then
  :
else
  echo "run-content-reconcile: WORK_CONTENT_RECONCILE_GRACE_MINUTES must be a non-negative integer" >&2
  exit 1
fi
if [ "$FAIL_ON_DRIFT" != "0" ] && [ "$FAIL_ON_DRIFT" != "1" ]; then
  echo "run-content-reconcile: WORK_CONTENT_RECONCILE_FAIL_ON_DRIFT must be 0 or 1" >&2
  exit 1
fi

scan_errors=0
drift_total=0
org_count=0
shopt -s nullglob

for org in $WORK_CONTENT_RECONCILE_ORGS; do
  org_count=$((org_count + 1))
  out=$(psql "$WORK_DATABASE_URL" -X -q -At -v ON_ERROR_STOP=1 -v org="$org" \
        -v grace_minutes="$GRACE_MINUTES" -f "$SQL" 2>&1)
  rc=$?
  if [ "$rc" != "0" ]; then
    echo "run-content-reconcile: org $org FAILED (psql rc=$rc)" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi

  unset values refs
  declare -A values=()
  declare -A refs=()
  while IFS= read -r line; do
    case "$line" in
      refid=*) refs["${line#refid=}"]=1 ;;
      gauge=*)
        name=${line#gauge=}
        name=${name%% value=*}
        val=${line#* value=}
        values["$name"]="$val"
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
    echo "run-content-reconcile: org $org returned invalid or missing ${missing[*]}" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi

  dir_hash=$(printf '%s' "$org" | sha256sum | cut -c1-32)
  org_dir="$WORK_CONTENT_DIR/$dir_hash"
  objects=0
  live=0
  orphans=0
  invalid_objects=0
  invalid_refs=0
  temporary=0
  unset present
  declare -A present=()

  for path in "$org_dir"/*.enc; do
    id=$(basename "$path" .enc)
    if [[ ! "$id" =~ ^[0-9a-f]{32}$ ]]; then
      invalid_objects=$((invalid_objects + 1))
      continue
    fi
    objects=$((objects + 1))
    present["$id"]=1
    if [ -n "${refs[$id]:-}" ]; then
      live=$((live + 1))
    else
      orphans=$((orphans + 1))
    fi
  done
  for path in "$org_dir"/*.tmp; do
    temporary=$((temporary + 1))
  done

  dangling=0
  for id in "${!refs[@]}"; do
    if [[ ! "$id" =~ ^[0-9a-f]{32}$ ]]; then
      invalid_refs=$((invalid_refs + 1))
    elif [ -z "${present[$id]:-}" ]; then
      dangling=$((dangling + 1))
    fi
  done

  refs_count=${values[content_refs]}
  ref_ids=${values[content_ref_ids]}
  shared=${values[content_shared_refs]}
  stuck=${values[shred_stuck]}
  drift=$((orphans + dangling + invalid_objects + invalid_refs + temporary + stuck))
  drift_total=$((drift_total + drift))
  line="org=$org content_refs=$refs_count content_ref_ids=$ref_ids content_objects=$objects content_live=$live content_orphans=$orphans content_dangling=$dangling content_shared_refs=$shared content_tmp=$temporary content_invalid_objects=$invalid_objects content_invalid_refs=$invalid_refs shred_stuck=$stuck"
  echo "run-content-reconcile: RECONCILE $line"
  if [ "$drift" -gt 0 ]; then
    echo "run-content-reconcile: DRIFT $line" >&2
  fi
done

echo "run-content-reconcile summary: orgs=$org_count scan_errors=$scan_errors drift=$drift_total grace_minutes=$GRACE_MINUTES fail_on_drift=$FAIL_ON_DRIFT content_dir=$WORK_CONTENT_DIR"
if [ "$scan_errors" -gt 0 ]; then
  exit 1
fi
if [ "$FAIL_ON_DRIFT" = "1" ] && [ "$drift_total" -gt 0 ]; then
  exit 2
fi
exit 0
