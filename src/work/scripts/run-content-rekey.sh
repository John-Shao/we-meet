#!/usr/bin/env bash
set -uo pipefail

SQL="$(dirname "$0")/content-rekey-scan.sql"
LIMIT="${WORK_CONTENT_REKEY_LIMIT:-100}"
LEASE_SECONDS="${WORK_CONTENT_REKEY_LEASE_SECONDS:-60}"
OWNER="${WORK_CONTENT_REKEY_OWNER:-content-rekey-scan}"
TARGET_VERSION="${WORK_CONTENT_REKEY_TARGET_VERSION:-}"
RETRY_REPAIRS="${WORK_CONTENT_REKEY_RETRY_REPAIRS:-0}"

if [ -z "${WORK_DATABASE_URL:-}" ]; then
  echo "run-content-rekey: WORK_DATABASE_URL is required" >&2
  exit 1
fi
if [ -z "${WORK_CONTENT_REKEY_ORGS:-}" ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_ORGS is empty; rekey scanning is disabled" >&2
  exit 1
fi
if ! [[ "$TARGET_VERSION" =~ ^[0-9]+$ ]] || [ "$TARGET_VERSION" -lt 1 ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_TARGET_VERSION must be a positive integer" >&2
  exit 1
fi
if ! [[ "$LIMIT" =~ ^[0-9]+$ ]] || [ "$LIMIT" -lt 1 ] || [ "$LIMIT" -gt 100 ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_LIMIT must be 1..100" >&2
  exit 1
fi
if ! [[ "$LEASE_SECONDS" =~ ^[0-9]+$ ]] || [ "$LEASE_SECONDS" -lt 5 ] || [ "$LEASE_SECONDS" -gt 300 ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_LEASE_SECONDS must be 5..300" >&2
  exit 1
fi
if [ -z "$OWNER" ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_OWNER is empty" >&2
  exit 1
fi
if [ "$RETRY_REPAIRS" != "0" ] && [ "$RETRY_REPAIRS" != "1" ]; then
  echo "run-content-rekey: WORK_CONTENT_REKEY_RETRY_REPAIRS must be 0 or 1" >&2
  exit 1
fi
if [ ! -f "$SQL" ]; then
  echo "run-content-rekey: missing $SQL" >&2
  exit 1
fi

scan_errors=0
claimed_total=0
retried_total=0
org_count=0
for org in $WORK_CONTENT_REKEY_ORGS; do
  org_count=$((org_count + 1))
  out=$(psql "$WORK_DATABASE_URL" -X -q -At -v ON_ERROR_STOP=1 -v org="$org" \
        -v owner="$OWNER" -v limit="$LIMIT" -v lease_seconds="$LEASE_SECONDS" \
        -v target_version="$TARGET_VERSION" -v retry_repairs="$RETRY_REPAIRS" -f "$SQL" 2>&1)
  rc=$?
  if [ "$rc" != "0" ]; then
    echo "run-content-rekey: org $org FAILED (psql rc=$rc)" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi
  claimed="$(printf '%s\n' "$out" | sed -n 's/^gauge=content_rekeys_claimed=//p')"
  retried="$(printf '%s\n' "$out" | sed -n 's/^gauge=content_repairs_retried=//p')"
  if ! [[ "$claimed" =~ ^[0-9]+$ ]] || ! [[ "$retried" =~ ^[0-9]+$ ]]; then
    echo "run-content-rekey: org $org returned no valid claim/retry count" >&2
    printf '%s\n' "$out" >&2
    scan_errors=$((scan_errors + 1))
    continue
  fi
  claimed_total=$((claimed_total + claimed))
  retried_total=$((retried_total + retried))
  echo "run-content-rekey: ok org=$org content_rekeys_claimed=$claimed content_repairs_retried=$retried"
done

echo "run-content-rekey summary: orgs=$org_count content_rekeys_claimed=$claimed_total content_repairs_retried=$retried_total scan_errors=$scan_errors"
if [ "$scan_errors" -gt 0 ]; then
  exit 1
fi
exit 0
