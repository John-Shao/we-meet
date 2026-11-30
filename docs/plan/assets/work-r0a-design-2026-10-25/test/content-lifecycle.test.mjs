import test from 'node:test';
import assert from 'node:assert/strict';
import { chmodSync, copyFileSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ASSET_DIR = join(HERE, '..', '..', '..');
const WORK_ROOT = join(ASSET_DIR, '..', '..', 'src', 'work');
const SCRIPT = join(WORK_ROOT, 'scripts', 'run-content-lifecycle.sh');
const SQL = join(WORK_ROOT, 'scripts', 'content-lifecycle-scan.sql');
const MIGRATION = join(WORK_ROOT, 'migrations', 'increments', '0101_content_object_lifecycle.sql');
const ORG = 'org_lifecycle_test';

const bashProbe = spawnSync('bash', ['-c', 'command -v sed >/dev/null'], { encoding: 'utf8' });
assert.equal(bashProbe.status, 0, `bash/sed unavailable: ${bashProbe.stderr || bashProbe.error}`);

const sandbox = mkdtempSync(join(tmpdir(), 'content-lifecycle-'));
const stub = join(sandbox, 'psql');
writeFileSync(stub, [
  '#!/usr/bin/env bash',
  'if [[ "${FAKE_PSQL_FAIL:-0}" == 1 ]]; then echo injected >&2; exit 1; fi',
  'printf \'ctx_org=%s\\n\' "$1"',
  'if [[ "${FAKE_MISSING_GAUGE:-0}" == 1 ]]; then exit 0; fi',
  'printf \'gauge=content_shreds_claimed=%s\\n\' "${FAKE_CLAIMED:-0}"',
  '',
].join('\n'), { encoding: 'utf8' });
chmodSync(stub, 0o755);

const runScan = (overrides = {}) => {
  const runDir = mkdtempSync(join(sandbox, 'run-'));
  const script = join(runDir, 'run-content-lifecycle.sh');
  copyFileSync(SCRIPT, script);
  copyFileSync(SQL, join(runDir, 'content-lifecycle-scan.sql'));
  const env = {
    ...process.env,
    PATH: `${sandbox}${delimiter}${process.env.PATH}`,
    WORK_DATABASE_URL: 'postgres://stub/stub',
    WORK_CONTENT_LIFECYCLE_ORGS: ORG,
    ...Object.fromEntries(Object.entries(overrides).map(([key, value]) => [key, String(value)])),
  };
  const result = spawnSync('bash', [script], { encoding: 'utf8', env });
  return { status: result.status, text: `${result.stdout}\n${result.stderr}` };
};

test('lifecycle scanner is opt-in and refuses an empty organization roster', () => {
  const run = runScan({ WORK_CONTENT_LIFECYCLE_ORGS: '' });
  assert.notEqual(run.status, 0);
  assert.match(run.text, /WORK_CONTENT_LIFECYCLE_ORGS is empty/);
});

test('lifecycle scanner validates claim bounds before invoking psql', () => {
  for (const [name, value, message] of [
    ['WORK_CONTENT_LIFECYCLE_LIMIT', 0, /1\.\.100/],
    ['WORK_CONTENT_LIFECYCLE_LIMIT', 101, /1\.\.100/],
    ['WORK_CONTENT_LIFECYCLE_LEASE_SECONDS', 4, /5\.\.300/],
    ['WORK_CONTENT_LIFECYCLE_LEASE_SECONDS', 301, /5\.\.300/],
  ]) {
    const run = runScan({ [name]: value });
    assert.notEqual(run.status, 0, run.text);
    assert.match(run.text, message);
  }
});

test('lifecycle scanner prints a required claim count and fails closed on missing output', () => {
  const ok = runScan({ FAKE_CLAIMED: 2 });
  assert.equal(ok.status, 0, ok.text);
  assert.match(ok.text, /content_shreds_claimed=2/);
  const missing = runScan({ FAKE_MISSING_GAUGE: 1 });
  assert.notEqual(missing.status, 0);
  assert.match(missing.text, /no valid claim count/);
});

test('lifecycle scanner propagates database failures', () => {
  const run = runScan({ FAKE_PSQL_FAIL: 1 });
  assert.notEqual(run.status, 0);
  assert.match(run.text, /FAILED \(psql rc=1\)/);
});

test('shipped lifecycle SQL only claims through the fenced domain function', () => {
  const sql = readFileSync(SQL, 'utf8');
  assert.match(sql, /work\.claim_content_shred\(/);
  assert.doesNotMatch(sql, /\b(INSERT|UPDATE|DELETE|ALTER|DROP)\b/i);
});

test('migration backfill only parses Content Store references', () => {
  const sql = readFileSync(MIGRATION, 'utf8');
  for (const table of ['runtime_execution', 'dispatch_delivery', 'operation']) {
    const branch = sql.match(new RegExp(`FROM work\\.${table} [a-z]+ WHERE [a-z]+\\.(?:intent_ref|receipt_ref) ([^\\n]+)`));
    assert.ok(branch, `missing ${table} backfill branch`);
    assert.match(branch[1], /LIKE 'content:\/\/work\/%'/, `${table} backfill must ignore legacy refs`);
    assert.doesNotMatch(branch[1], /IS NOT NULL/, `${table} backfill must not send legacy refs to the strict parser`);
  }
  assert.match(sql, /\^\[\^\?\]\*\\\?v=\[0-9\]\+\$/, 'key version validation must consume the entire query suffix');
});
