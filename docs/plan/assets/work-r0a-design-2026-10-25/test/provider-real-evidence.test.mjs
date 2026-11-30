import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

const directory = new URL('../provider-real-2026-11-30/', import.meta.url);
const readJson = (name) => JSON.parse(readFileSync(new URL(name, directory), 'utf8'));

test('archived DeepSeek real E2E preserves the sanitized success evidence', () => {
  const evidence = readJson('evidence.json');
  const provenance = readJson('provenance.json');
  assert.equal(evidence.mode, 'real');
  assert.equal(evidence.provider, 'deepseek');
  assert.equal(evidence.model, 'deepseek-chat');
  assert.equal(evidence.run_state, 'succeeded');
  assert.equal(evidence.operation_state, 'succeeded');
  assert.equal(evidence.receipt_count, 1);
  assert.equal(evidence.usage_fact_count, 1);
  assert.equal(evidence.artifact_count, 1);
  assert.equal(evidence.artifact_version_count, 1);
  assert.equal(evidence.reconciled, false);
  assert.equal(evidence.provider_hits, 0);
  assert.equal(provenance.result.runState, 'succeeded');
  assert.equal(provenance.result.operationState, 'succeeded');
  assert.equal(provenance.metrics.providerRequestsTotal, 1);
  assert.equal(provenance.metrics.providerHttpStatus, 200);
  assert.equal(provenance.metrics.modelTtftSecondsCount, 1);
  assert.equal(provenance.database.usageFacts, 1);
  assert.equal(provenance.database.artifacts, 1);
  assert.equal(provenance.database.artifactVersions, 1);
  assert.match(provenance.limitations.join('\n'), /nonproduction/);
});
