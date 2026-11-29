import test from 'node:test';
import assert from 'node:assert/strict';
import { chmodSync, copyFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ASSET_DIR = join(HERE, '..', '..', '..');
const WORK_ROOT = join(ASSET_DIR, '..', '..', 'src', 'work');
const SCRIPT = join(WORK_ROOT, 'scripts', 'run-usage-reconcile.sh');
const SQL = join(WORK_ROOT, 'scripts', 'usage-reconcile.sql');
const ORG = '4a2d3f28-38b9-4d6c-8614-70ef9a83960d';
const OP = '33333333-3333-4333-8333-333333333333';
const RUN = '11111111-1111-4111-8111-111111111111';
const GAUGES = [
  'succeeded_model_without_usage_fact', 'unknown_model_ops', 'consumed_without_receipt',
  'stale_unknown_model_ops', 'stale_consumed_without_receipt', 'terminal_held_reservations',
  'usage_facts', 'counted_usage_facts',
];

const sandbox = mkdtempSync(join(tmpdir(), 'work-usage-reconcile-'));
test.after(() => rmSync(sandbox, { recursive: true, force: true }));
const stub = join(sandbox, 'psql');
const stubBody = (omitGauge = false) => [
  '#!/usr/bin/env bash',
  'if [ "${FAKE_PSQL_RC:-0}" != "0" ]; then echo "fixture psql failure" >&2; exit "$FAKE_PSQL_RC"; fi',
  ...GAUGES.filter((name) => !(omitGauge && name === 'counted_usage_facts')).map(
    (name) => `printf 'gauge=${name} value=%s\\n' "\${FAKE_${name.toUpperCase()}:-0}"`,
  ),
  'if [ "${FAKE_MISSING_FACT:-0}" = "1" ]; then printf \'missing_fact=%s run_id=%s created_at=2026-10-29T12:00:00Z\\n\' "$FAKE_OP" "$FAKE_RUN"; fi',
  '',
].join('\n');
writeFileSync(stub, stubBody(), { encoding: 'utf8' });
chmodSync(stub, 0o755);

function runReconcile({
  failOnDrift = false, psqlRC = 0, omitGauge = false, withOrgs = true,
  staleHours = '168', values = {},
} = {}) {
  const runDir = mkdtempSync(join(sandbox, 'run-'));
  const script = join(runDir, 'run-usage-reconcile.sh');
  copyFileSync(SCRIPT, script);
  copyFileSync(SQL, join(runDir, 'usage-reconcile.sql'));
  if (omitGauge) {
    writeFileSync(stub, stubBody(true), { encoding: 'utf8' });
    chmodSync(stub, 0o755);
  }
  const env = {
    ...process.env,
    PATH: `${sandbox}${delimiter}${process.env.PATH}`,
    WORK_DATABASE_URL: 'postgres://stub/stub',
    WORK_USAGE_RECONCILE_ORGS: withOrgs ? ORG : '',
    WORK_USAGE_RECONCILE_FAIL_ON_DRIFT: failOnDrift ? '1' : '0',
    WORK_USAGE_RECONCILE_STALE_HOURS: staleHours,
    FAKE_PSQL_RC: String(psqlRC),
    FAKE_OP: OP,
    FAKE_RUN: RUN,
    ...Object.fromEntries(Object.entries(values).map(([key, value]) => [`FAKE_${key.toUpperCase()}`, String(value)])),
  };
  const result = spawnSync('bash', [script], { encoding: 'utf8', env });
  if (omitGauge) {
    writeFileSync(stub, stubBody(), { encoding: 'utf8' });
    chmodSync(stub, 0o755);
  }
  return { status: result.status, text: `${result.stdout}\n${result.stderr}` };
}

test('read-only reconciliation reports usage and dispatch debt together', () => {
  const run = runReconcile({
    values: {
      succeeded_model_without_usage_fact: 1,
      missing_fact: 1,
      unknown_model_ops: 2,
      consumed_without_receipt: 1,
      stale_unknown_model_ops: 2,
      stale_consumed_without_receipt: 1,
      usage_facts: 121,
      counted_usage_facts: 121,
    },
  });
  assert.equal(run.status, 0, run.text);
  assert.match(run.text, /succeeded_model_without_usage_fact=1/);
  assert.match(run.text, /unknown_model_ops=2/);
  assert.match(run.text, /consumed_without_receipt=1/);
  assert.match(run.text, /usage_facts=121/);
  assert.match(run.text, /counted_usage_facts=121/);
  assert.match(run.text, /DETAIL org=.*missing_fact=33333333-3333-4333-8333-333333333333/);
  assert.match(run.text, /DRIFT /);
});

test('fail-on-drift is opt-in and a clean reading stays successful', () => {
  const drifted = runReconcile({
    failOnDrift: true,
    values: { succeeded_model_without_usage_fact: 1 },
  });
  assert.equal(drifted.status, 2, drifted.text);
  const clean = runReconcile({ failOnDrift: true });
  assert.equal(clean.status, 0, clean.text);
  assert.doesNotMatch(clean.text, /DRIFT /);
});

test('database, gauge and configuration failures fail closed', () => {
  const database = runReconcile({ psqlRC: 1 });
  assert.equal(database.status, 1, database.text);
  const gauge = runReconcile({ omitGauge: true });
  assert.equal(gauge.status, 1, gauge.text);
  assert.match(gauge.text, /counted_usage_facts/);
  const orgs = runReconcile({ withOrgs: false });
  assert.equal(orgs.status, 1, orgs.text);
  const stale = runReconcile({ staleHours: '0' });
  assert.equal(stale.status, 1, stale.text);
});

test('the SQL is read-only and scopes every ledger to the selected organization', () => {
  const sql = readFileSync(SQL, 'utf8');
  assert.match(sql, /set_config\('app\.org_id', :'org', false\)/);
  assert.match(sql, /work\.operation_usage_fact/);
  assert.match(sql, /work\.dispatch_delivery/);
  assert.match(sql, /work\.quota_reservation/);
  assert.doesNotMatch(sql, /\b(INSERT|UPDATE|DELETE|TRUNCATE|ALTER|CREATE|DROP|BEGIN|COMMIT|ROLLBACK)\b/i);
  assert.doesNotMatch(sql, /reconcile_operation|release_unreceipted|finish_operation/);
});
