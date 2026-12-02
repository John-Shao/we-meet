import test from 'node:test';
import assert from 'node:assert/strict';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ROOT = join(HERE, '..', '..', '..', '..', '..');
const ECS = join(ROOT, 'src', 'work', 'deploy', 'ecs');
const rollout = readFileSync(join(ECS, 'rollout-r0a-0027.sh'), 'utf8');
const verify = readFileSync(join(ECS, 'verify-r0a-0027.sh'), 'utf8');
const extract = (source, startMarker, endMarker) => {
  const start = source.indexOf(startMarker);
  const end = source.indexOf(endMarker, start);
  assert.ok(start >= 0 && end > start, `missing ${startMarker}`);
  return source.slice(start, end);
};
const rolloutGuard = extract(rollout, 'verify_governance_host_inventory() {', '\nverify_governance_consumer() {');
const verifyGuards = extract(verify, 'read_env_exact() {', '\npsql_ro() {');
const HOST_A = '11111111-1111-4111-8111-111111111111';
const HOST_B = '22222222-2222-4222-8222-222222222222';
const baseProbe = () => ({
  complete: true, org_count: 2, binding_count: 2, mapped_count: 1, unmapped_count: 1,
  duplicate_host_count: 0, missing_binding_count: 0, invalid_shape_count: 0,
  bindings: [
    { work_org_id: 'org-a', host_org_id: HOST_A },
    { work_org_id: 'org-b', host_org_id: null },
  ],
});

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'work-host-bindings-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const bin = join(root, 'bin');
  mkdirSync(bin);
  // The Windows python3 Store alias can exit without running Python; use a working Python 3.
  writeFileSync(join(bin, 'python3'), `#!/usr/bin/env bash
if command -v python >/dev/null 2>&1 && python -c 'import sys; sys.exit(sys.version_info[0] != 3)' >/dev/null 2>&1; then
  exec python "$@"
fi
exec python3 "$@"
`);
  chmodSync(join(bin, 'python3'), 0o755);
  writeFileSync(join(bin, 'runuser'), `#!/usr/bin/env bash
sql="\${@: -1}"
if [[ "$sql" != *"work.verify_host_org_bindings("* ]]; then exit 1; fi
printf '%s' "\${BINDING_PROBE:-}"
exit "\${BINDING_RC:-0}"
`);
  chmodSync(join(bin, 'runuser'), 0o755);
  const env = {
    ...process.env,
    PATH: `${bin}${delimiter}${process.env.PATH}`,
    BINDING_PROBE: JSON.stringify(baseProbe()),
  };
  const run = (kind, hosts = HOST_A, overrides = {}) => {
    const script = kind === 'rollout'
      ? `set -euo pipefail\n${rolloutGuard}\nverify_governance_bindings WORK_GOVERNANCE_HOST_ORGS "$HOSTS"\n`
      : `set -uo pipefail\nFAILURES=0\n${verifyGuards}\nverify_governance_bindings /unused "$WORK_ORGS" "$HOSTS"\nprintf 'failures=%s\\n' "$FAILURES"\n[[ "$FAILURES" == "$EXPECTED_FAILURES" ]]\n`;
    return spawnSync('bash', ['-c', script], {
      encoding: 'utf8',
      env: {
        ...env, HOSTS: hosts, WORK_ORGS: 'org-a org-b', EXPECTED_FAILURES: overrides.expectedFailures || '0',
        ...overrides,
      },
    });
  };
  return { run };
}

for (const kind of ['rollout', 'verifier']) {
  test(`${kind} accepts explicit mappings and reports an unmapped Work org`, (t) => {
    const result = fixture(t).run(kind);
    assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
    assert.match(result.stdout, /mapped=1 unmapped=1 exact match/);
    if (kind === 'verifier') assert.match(result.stdout, /^work_governance_host_bindings=true$/m);
  });

  const failures = [
    ['empty Host inventory', '', {}, /non-empty list of distinct Host organization UUIDs/],
    ['non-UUID Work id sent as Host id', 'org-a', {}, /not UUIDs/],
    ['duplicate Host UUID', `${HOST_A} ${HOST_A.toUpperCase()}`, {}, /duplicate configured Host UUIDs/],
    ['incomplete binding function', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), complete: false }) }, /complete=true/],
    ['binding count differs from org count', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), binding_count: 1 }) }, /binding_count must equal org_count/],
    ['duplicate database Host ids', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), duplicate_host_count: 1 }) }, /duplicate_host_count=1/],
    ['missing binding rows', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), missing_binding_count: 1 }) }, /missing_binding_count=1/],
    ['invalid binding shape', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), invalid_shape_count: 1 }) }, /invalid_shape_count=1/],
    ['mapped Host inventory mismatch', HOST_B, {}, /mapped Host UUIDs must exactly match/],
    ['database probe failure', HOST_A, { BINDING_RC: '1' }, /could not verify/],
    ['malformed JSON', HOST_A, { BINDING_PROBE: '{' }, /did not return valid JSON/],
    ['invalid count type', HOST_A, { BINDING_PROBE: JSON.stringify({ ...baseProbe(), org_count: '2' }) }, /count is invalid: org_count/],
  ];
  for (const [name, hosts, overrides, message] of failures) {
    test(`${kind} fails closed: ${name}`, (t) => {
      const result = fixture(t).run(kind, hosts, { ...overrides, expectedFailures: kind === 'verifier' ? '1' : '0' });
      if (kind === 'rollout') assert.notEqual(result.status, 0, `${result.stdout}\n${result.stderr}`);
      else assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
      assert.match(result.stderr, message);
      if (kind === 'verifier') {
        assert.match(result.stdout, /^work_governance_host_bindings=FALSE$/m);
        assert.match(result.stdout, /^failures=1$/m);
      }
    });
  }
}

test('verifier binding projection must cover the configured Work org inventory', (t) => {
  const probe = baseProbe();
  probe.bindings[0].work_org_id = 'unknown-work-org';
  const result = fixture(t).run('verifier', HOST_A, {
    BINDING_PROBE: JSON.stringify(probe), expectedFailures: '1',
  });
  assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
  assert.match(result.stdout, /^failures=1$/m);
  assert.match(result.stderr, /binding Work org ids must exactly match WORK_GOVERNANCE_ORGS/);
});

test('verifier requires the Host UUID env key exactly once', () => {
  assert.match(verify, /read_env_exact "\$governance_env" WORK_GOVERNANCE_HOST_ORGS/);
  assert.match(verify, /must appear exactly once/);
});

test('operator role provisioner creates the optional work_ops login', () => {
  const provisioner = readFileSync(join(ECS, 'provision-r0b-roles.sh'), 'utf8');
  assert.match(provisioner, /WORK_OPS_PASSWORD/);
  assert.match(provisioner, /ensure_pair work_ops work_ops_login/);
  assert.match(provisioner, /psql .* -f -/);
  assert.doesNotMatch(provisioner, /psql .* -Atc "\$1"/);
});

test('role provisioning dry-run redacts SQL-escaped passwords', (t) => {
  const source = readFileSync(join(ECS, 'provision-r0b-roles.sh'), 'utf8');
  const runFunction = extract(source, 'run() {', '\nexists() {');
  const secret = "fi'xture-password";
  const escaped = secret.replaceAll("'", "''");
  const result = spawnSync('bash', ['-c', `set -euo pipefail\nDRY_RUN=1\nPASSWORD="${secret}"\n${runFunction}\nrun "CREATE ROLE fixture LOGIN PASSWORD '${escaped}'"\n`], {
    encoding: 'utf8',
  });
  assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
  assert.ok(!result.stdout.includes(secret), 'dry-run printed the raw password');
  assert.ok(!result.stdout.includes(escaped), 'dry-run printed the SQL-escaped password');
  assert.match(result.stdout, /__redacted__/);
});

test('role provisioning keeps SQL passwords out of process argv', (t) => {
  const source = readFileSync(join(ECS, 'provision-r0b-roles.sh'), 'utf8');
  const runFunction = extract(source, 'run() {', '\nexists() {');
  const root = mkdtempSync(join(tmpdir(), 'work-role-argv-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const bin = join(root, 'bin');
  mkdirSync(bin);
  const argvFile = join(root, 'argv.txt');
  const stdinFile = join(root, 'stdin.txt');
  writeFileSync(join(bin, 'runuser'), `#!/usr/bin/env bash
printf '%s\\n' "$@" > "$ARGV_FILE"
cat > "$STDIN_FILE"
`);
  chmodSync(join(bin, 'runuser'), 0o755);
  const secret = 'fixture-password-not-for-argv';
  const result = spawnSync('bash', ['-c', `set -euo pipefail\nDRY_RUN=0\nDB=work\n${runFunction}\nrun "SELECT '${secret}'"\n`], {
    encoding: 'utf8',
    env: { ...process.env, PATH: `${bin}${delimiter}${process.env.PATH}`, ARGV_FILE: argvFile, STDIN_FILE: stdinFile },
  });
  assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
  const argv = readFileSync(argvFile, 'utf8');
  const stdin = readFileSync(stdinFile, 'utf8');
  assert.ok(!argv.includes(secret), 'password-bearing SQL reached process argv');
  assert.ok(stdin.includes(secret), 'psql did not receive the SQL on stdin');
});
