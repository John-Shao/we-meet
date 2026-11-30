import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = join(fileURLToPath(new URL('.', import.meta.url)), '..', '..', '..', '..', '..');
const script = readFileSync(join(ROOT, 'src', 'work', 'deploy', 'ecs', 'rollout-r0a-0027.sh'), 'utf8');

test('rollout backs up protocol-changing env before editing it', () => {
  const workerBackup = script.indexOf('cp -p /etc/work/work-worker.env "/etc/work/work-worker.env.bak-$STAMP"');
  const workerEdit = script.indexOf("sed -i 's|^WORK_RUNTIME_MODE=");
  const relayBackup = script.indexOf('cp -p /etc/work/work-relay.env "/etc/work/work-relay.env.bak-$STAMP"');
  const relayEdit = script.indexOf('sed -i \'s#^WORK_TEMPORAL_WORKFLOW_TYPE=');
  assert.ok(workerBackup >= 0 && workerEdit > workerBackup, 'worker env must be backed up before normalization');
  assert.ok(relayBackup >= 0 && relayEdit > relayBackup, 'relay env must be backed up before workflow type changes');
});

test('rollback instructions restore the saved env together with binaries', () => {
  assert.match(script, /rollback: .*work-worker\.env\.bak-\$STAMP.*work-relay\.env\.bak-\$STAMP/);
});
