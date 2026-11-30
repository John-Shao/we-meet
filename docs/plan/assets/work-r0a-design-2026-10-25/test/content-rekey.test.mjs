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
const SCRIPT = join(WORK_ROOT, 'scripts', 'run-content-rekey.sh');
const SQL = join(WORK_ROOT, 'scripts', 'content-rekey-scan.sql');
const ORG = 'org_rekey_test';

const bashProbe = spawnSync('bash', ['-c', 'command -v sed >/dev/null'], { encoding: 'utf8' });
assert.equal(bashProbe.status, 0, `bash/sed unavailable: ${bashProbe.stderr || bashProbe.error}`);

const sandbox = mkdtempSync(join(tmpdir(), 'content-rekey-'));
const stub = join(sandbox, 'psql');
writeFileSync(stub, [
  '#!/usr/bin/env bash',
  'if [[ "${FAKE_PSQL_FAIL:-0}" == 1 ]]; then echo injected >&2; exit 1; fi',
  'printf \'ctx_org=%s\\n\' "$1"',
  'if [[ "${FAKE_MISSING_GAUGE:-0}" == 1 ]]; then exit 0; fi',
  'printf \'gauge=content_repairs_retried=%s\\n\' "${FAKE_RETRIED:-0}"',
  'printf \'gauge=content_rekeys_claimed=%s\\n\' "${FAKE_CLAIMED:-0}"',
  '',
].join('\n'), { encoding: 'utf8' });
chmodSync(stub, 0o755);

const runScan = (overrides = {}) => {
  const runDir = mkdtempSync(join(sandbox, 'run-'));
  const script = join(runDir, 'run-content-rekey.sh');
  copyFileSync(SCRIPT, script);
  copyFileSync(SQL, join(runDir, 'content-rekey-scan.sql'));
  const env = {
    ...process.env,
    PATH: `${sandbox}${delimiter}${process.env.PATH}`,
    WORK_DATABASE_URL: 'postgres://stub/stub',
    WORK_CONTENT_REKEY_ORGS: ORG,
    WORK_CONTENT_REKEY_TARGET_VERSION: '2',
    ...Object.fromEntries(Object.entries(overrides).map(([key, value]) => [key, String(value)])),
  };
  const result = spawnSync('bash', [script], { encoding: 'utf8', env });
  return { status: result.status, text: `${result.stdout}\n${result.stderr}` };
};

test('rekey scanner is opt-in and requires a positive target version', () => {
  const noOrgs = runScan({ WORK_CONTENT_REKEY_ORGS: '' });
  assert.notEqual(noOrgs.status, 0);
  assert.match(noOrgs.text, /WORK_CONTENT_REKEY_ORGS is empty/);
  for (const value of ['', '0', 'abc']) {
    const run = runScan({ WORK_CONTENT_REKEY_TARGET_VERSION: value });
    assert.notEqual(run.status, 0, run.text);
    assert.match(run.text, /positive integer/);
  }
});

test('rekey scanner validates bounds and explicit repair retry', () => {
  for (const [name, value, message] of [
    ['WORK_CONTENT_REKEY_LIMIT', 0, /1\.\.100/],
    ['WORK_CONTENT_REKEY_LIMIT', 101, /1\.\.100/],
    ['WORK_CONTENT_REKEY_LEASE_SECONDS', 4, /5\.\.300/],
    ['WORK_CONTENT_REKEY_LEASE_SECONDS', 301, /5\.\.300/],
    ['WORK_CONTENT_REKEY_RETRY_REPAIRS', 2, /0 or 1/],
  ]) {
    const run = runScan({ [name]: value });
    assert.notEqual(run.status, 0, run.text);
    assert.match(run.text, message);
  }
});

test('rekey scanner prints required claim and repair counts and fails closed', () => {
  const ok = runScan({ FAKE_CLAIMED: 2, FAKE_RETRIED: 1, WORK_CONTENT_REKEY_RETRY_REPAIRS: 1 });
  assert.equal(ok.status, 0, ok.text);
  assert.match(ok.text, /content_rekeys_claimed=2/);
  assert.match(ok.text, /content_repairs_retried=1/);
  const missing = runScan({ FAKE_MISSING_GAUGE: 1 });
  assert.notEqual(missing.status, 0);
  assert.match(missing.text, /no valid claim\/retry count/);
  const failed = runScan({ FAKE_PSQL_FAIL: 1 });
  assert.notEqual(failed.status, 0);
  assert.match(failed.text, /FAILED \(psql rc=1\)/);
});

test('shipped rekey SQL uses fenced domain functions and explicit repair retry', () => {
  const sql = readFileSync(SQL, 'utf8');
  assert.match(sql, /work\.claim_content_rekey\(/);
  assert.match(sql, /work\.retry_content_rekeys\(/);
  assert.match(sql, /WHEN :'retry_repairs' = '1'/);
  assert.match(sql, /^BEGIN;/m);
  assert.match(sql, /^COMMIT;$/m);
  assert.doesNotMatch(sql, /\b(INSERT|UPDATE|DELETE|ALTER|DROP)\b/i);
});
