import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ASSET_DIR = join(HERE, '..', '..', '..');
const WORK_ROOT = join(ASSET_DIR, '..', '..', 'src', 'work');
const SCRIPT = join(WORK_ROOT, 'scripts', 'run-content-reconcile.sh');
const SQL = join(WORK_ROOT, 'scripts', 'content-reconcile.sql');
const ORG = '4a2d3f28-38b9-4d6c-8614-70ef9a83960d';
const ID_A = 'a'.repeat(32);
const ID_B = 'b'.repeat(32);
const ID_C = 'c'.repeat(32);
const ID_D = 'd'.repeat(32);

const sandbox = mkdtempSync(join(tmpdir(), 'work-content-reconcile-'));
test.after(() => rmSync(sandbox, { recursive: true, force: true }));
const stub = join(sandbox, 'psql');
writeFileSync(stub, [
  '#!/usr/bin/env bash',
  'if [ "${FAKE_PSQL_RC:-0}" != "0" ]; then echo "fixture psql failure" >&2; exit "$FAKE_PSQL_RC"; fi',
  'IFS=, read -r -a ids <<< "${FAKE_REF_IDS:-}"',
  'for id in "${ids[@]}"; do [ -n "$id" ] && printf \'refid=%s\\n\' "$id"; done',
  'printf \'gauge=content_refs value=%s\\n\' "${FAKE_REFS:-0}"',
  'printf \'gauge=content_ref_ids value=%s\\n\' "${FAKE_REF_IDS_COUNT:-0}"',
  'printf \'gauge=content_shared_refs value=%s\\n\' "${FAKE_SHARED:-0}"',
  'printf \'gauge=shred_stuck value=%s\\n\' "${FAKE_STUCK:-0}"',
  '',
].join('\n'), { encoding: 'utf8' });
chmodSync(stub, 0o755);

function runReconcile({
  files = [], referencedIds = [], refs = referencedIds.length,
  refIds = new Set(referencedIds).size, shared = 0, stuck = 0,
  failOnDrift = false, psqlRC = 0, withContentDir = true,
  omitGauge = false, withOrgs = true,
} = {}) {
  const runDir = mkdtempSync(join(sandbox, 'run-'));
  const script = join(runDir, 'run-content-reconcile.sh');
  copyFileSync(SCRIPT, script);
  copyFileSync(SQL, join(runDir, 'content-reconcile.sql'));
  const contentDir = join(runDir, 'content');
  mkdirSync(contentDir, { recursive: true });
  const hash = createHash('sha256').update(ORG).digest('hex').slice(0, 32);
  const orgDir = join(contentDir, hash);
  mkdirSync(orgDir, { recursive: true });
  for (const file of files) writeFileSync(join(orgDir, file), 'x', { encoding: 'utf8' });
  const env = {
    ...process.env,
    PATH: `${sandbox}${delimiter}${process.env.PATH}`,
    WORK_DATABASE_URL: 'postgres://stub/stub',
    WORK_CONTENT_RECONCILE_ORGS: withOrgs ? ORG : '',
    WORK_CONTENT_RECONCILE_FAIL_ON_DRIFT: failOnDrift ? '1' : '0',
    WORK_CONTENT_RECONCILE_GRACE_MINUTES: '15',
    FAKE_REF_IDS: referencedIds.join(','),
    FAKE_REFS: String(refs),
    FAKE_REF_IDS_COUNT: String(refIds),
    FAKE_SHARED: String(shared),
    FAKE_STUCK: String(stuck),
    FAKE_PSQL_RC: String(psqlRC),
  };
  if (withContentDir) env.WORK_CONTENT_DIR = contentDir;
  else delete env.WORK_CONTENT_DIR;
  if (omitGauge) {
    writeFileSync(stub, [
      '#!/usr/bin/env bash',
      'printf \'gauge=content_refs value=0\\n\'',
      'printf \'gauge=content_ref_ids value=0\\n\'',
      'printf \'gauge=shred_stuck value=0\\n\'',
      '',
    ].join('\n'), { encoding: 'utf8' });
    chmodSync(stub, 0o755);
  }
  const result = spawnSync('bash', [script], { encoding: 'utf8', env });
  if (omitGauge) {
    writeFileSync(stub, [
      '#!/usr/bin/env bash',
      'if [ "${FAKE_PSQL_RC:-0}" != "0" ]; then echo "fixture psql failure" >&2; exit "$FAKE_PSQL_RC"; fi',
      'IFS=, read -r -a ids <<< "${FAKE_REF_IDS:-}"',
      'for id in "${ids[@]}"; do [ -n "$id" ] && printf \'refid=%s\\n\' "$id"; done',
      'printf \'gauge=content_refs value=%s\\n\' "${FAKE_REFS:-0}"',
      'printf \'gauge=content_ref_ids value=%s\\n\' "${FAKE_REF_IDS_COUNT:-0}"',
      'printf \'gauge=content_shared_refs value=%s\\n\' "${FAKE_SHARED:-0}"',
      'printf \'gauge=shred_stuck value=%s\\n\' "${FAKE_STUCK:-0}"',
      '',
    ].join('\n'), { encoding: 'utf8' });
    chmodSync(stub, 0o755);
  }
  return { status: result.status, text: `${result.stdout}\n${result.stderr}` };
}

test('read-only reconciliation reports live, orphan, dangling, shared, temporary and invalid objects together', () => {
  const run = runReconcile({
    files: [`${ID_A}.enc`, `${ID_B}.enc`, 'bad.enc', `${ID_D}.enc.tmp`],
    referencedIds: [ID_A, ID_C, ID_A], refs: 3, refIds: 2, shared: 1,
  });
  assert.equal(run.status, 0, run.text);
  assert.match(run.text, /content_refs=3/);
  assert.match(run.text, /content_ref_ids=2/);
  assert.match(run.text, /content_objects=2/);
  assert.match(run.text, /content_live=1/);
  assert.match(run.text, /content_orphans=1/);
  assert.match(run.text, /content_dangling=1/);
  assert.match(run.text, /content_shared_refs=1/);
  assert.match(run.text, /content_tmp=1/);
  assert.match(run.text, /content_invalid_objects=1/);
  assert.match(run.text, /DRIFT /);
});

test('fail-on-drift is opt-in and a clean reading stays successful', () => {
  const drifted = runReconcile({
    files: [`${ID_B}.enc`], referencedIds: [ID_A], refs: 1, refIds: 1,
    failOnDrift: true,
  });
  assert.equal(drifted.status, 2, drifted.text);
  const clean = runReconcile({
    files: [`${ID_A}.enc`], referencedIds: [ID_A], refs: 1, refIds: 1,
    failOnDrift: true,
  });
  assert.equal(clean.status, 0, clean.text);
  assert.doesNotMatch(clean.text, /DRIFT /);
});

test('database, gauge and configuration failures fail closed', () => {
  const database = runReconcile({ psqlRC: 1 });
  assert.equal(database.status, 1, database.text);
  const gauge = runReconcile({ omitGauge: true });
  assert.equal(gauge.status, 1, gauge.text);
  assert.match(gauge.text, /content_shared_refs/);
  const directory = runReconcile({ withContentDir: false });
  assert.equal(directory.status, 1, directory.text);
  const orgs = runReconcile({ withOrgs: false });
  assert.equal(orgs.status, 1, orgs.text);
});

test('the reconciliation SQL is read-only and uses the privileged reference reader', () => {
  const sql = readFileSync(SQL, 'utf8');
  assert.match(sql, /work\.list_content_refs/);
  assert.doesNotMatch(sql, /\b(INSERT|UPDATE|DELETE|TRUNCATE|BEGIN|COMMIT|ROLLBACK)\b/i);
  assert.doesNotMatch(sql, /expire_due_|shred_due_/);
});
