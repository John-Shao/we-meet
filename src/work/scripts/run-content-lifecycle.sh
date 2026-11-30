#!/usr/bin/env bash
set -uo pipefail

SQL="$(dirname "$0")/content-lifecycle-scan.sql"
LIMIT="${WORK_CONTENT_LIFECYCLE_LIMIT:-100}"
LEASE_SECONDS="${WORK_CONTENT_LIFECYCLE_LEASE_SECONDS:-60}"
OWNER="${WORK_CONTENT_LIFECYCLE_OWNER:-content-lifecycle-scan}"

if [ -z "${WORK_DATABASE_URL:-}" ]; then
  echo "run-content-lifecycle: WORK_DATABASE_URL is required" >&2
  exit 1
fi
if [ -z "${WORK_CONTENT_LIFECYCLE_ORGS:-}" ]; then
  echo "run-content-lifecycle: WORK_CONTENT_LIFECYCLE_ORGS is empty; lifecycle scanning is disabled" >&2
  exit 1
fi
if [ ! -f "$SQL" ]; then
  echo "run-content-lifecycle: missing $SQL" >&2
  exit 1
fi
if ! [[ "$LIMIT" =~ ^[0-9]+$ ]] || [ "$LIMIT" -lt 1 ] || [ "$LIMIT" -gt 100 ]; then
  echo "run-content-lifecycle: WORK_CONTENT_LIFECYCLE_LIMIT must be 1..100" >&2
  exit 1
fi
if ! [[ "$LEASE_SECONDS" =~ ^[0-9]+$ ]] || [ "$LEASE_SECONDS" -lt 5 ] || [ "$LEASE_SECONDS" -gt 300 ]; then
  echo "run-content-lifecycle: WORK_CONTENT_LIFECYCLE_LEASE_SECONDS must be 5..300" >&2
  exit 1
fi
if [ -z "$OWNER" ]; then
  echo "run-content-lifecycle: WORK_CONTENT_LIFECYCLE_OWNER is empty" >&2
  exit 1
fi

scan_errors=0
claimed_total=0
org_count=0
for org in $WORK_CONTENT_LIFECYCLE_ORGS; do
  org_count=$((org_count + 1))
  out=$(psql "$WORK_DATABASE_URL" -X -q -At -v ON_ERROR_STOP=1 -v org="$org" \
        -v owner="$OWNER" -v limit="$LIMIT" -v lease_seconds="$LEASE_SECONDS" -f "$SQL" 2>&1)
  rc=$?
  if [ "$rc" != "0" ]; then
    echo "run-content-lifecycle: org $org FAILED (psql rc=$rc)" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi
  claimed="$(printf '%s\n' "$out" | sed -n 's/^gauge=content_shreds_claimed=//p')"
  if ! [[ "$claimed" =~ ^[0-9]+$ ]]; then
    echo "run-content-lifecycle: org $org returned no valid claim count" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi
  claimed_total=$((claimed_total + claimed))
  echo "run-content-lifecycle: ok org=$org content_shreds_claimed=$claimed"
done

echo "run-content-lifecycle summary: orgs=$org_count content_shreds_claimed=$claimed_total scan_errors=$scan_errors"
if [ "$scan_errors" -gt 0 ]; then
  exit 1
fi
exit 0
