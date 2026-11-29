import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ROOT = join(HERE, '..', '..', '..', '..', '..');
const METRICS = join(ROOT, 'src', 'work', 'internal', 'api', 'metrics.go');
const RULES = join(ROOT, 'deploy', 'observability', 'prometheus-rules.yaml');
const ALERTMANAGER = join(ROOT, 'deploy', 'observability', 'alertmanager', 'alertmanager.yml');
const PROBE = join(ROOT, 'deploy', 'observability', 'c17-observation-probe.sh');
const DEMO_RULES = join(ROOT, 'deploy', 'observability', 'demo-rules.yaml');

test('API metric labels stay bounded and never include raw request targets', () => {
  const source = readFileSync(METRICS, 'utf8');
  for (const labels of [
    '[]string{"route", "method", "status_class", "org_id"}',
    '[]string{"route", "method", "org_id"}',
    '[]string{"kind", "org_id"}',
  ]) {
    assert.ok(source.includes(labels), `missing bounded label set ${labels}`);
  }
  assert.doesNotMatch(source, /r\.URL\.(Path|RawQuery)|r\.RequestURI/);
  assert.match(source, /orgID = "unknown"/);
});

test('control API availability recording rules exclude health checks and aggregate only by org', () => {
  const rules = readFileSync(RULES, 'utf8');
  const blocks = [...rules.matchAll(/record: "work:slo_control_api_availability:ratio_[^"]+"[\s\S]*?(?=\n      - record:|\n  - name:)/g)];
  assert.equal(blocks.length, 4, `availability recording rules=${blocks.length}`);
  for (const block of blocks) {
    assert.match(block[0], /sum by \(org_id\)/);
    assert.equal((block[0].match(/route!="\/healthz"/g) ?? []).length, 2,
      'both numerator and denominator must exclude healthz');
    assert.doesNotMatch(block[0], /sum by \([^)]*route/);
  }
});

test('the observation probe produces synthetic unknown-org 401 samples', () => {
  const probe = readFileSync(PROBE, 'utf8');
  assert.match(probe, /http:\/\/127\.0\.0\.1:8080\/work\/v1\/bootstrap/);
  assert.match(probe, /expected 401, got/);
  assert.match(probe, /\[\[ "\$status" != "401" \]\]/);
});

test('demo alerts cannot reach a real pager and default to discard', () => {
  const alertmanager = readFileSync(ALERTMANAGER, 'utf8');
  assert.match(alertmanager, /receiver: demo-discard/);
  assert.match(alertmanager, /alertname="WorkObservabilityDemoFailure"/);
  assert.match(alertmanager, /alert_class="demo"/);
  assert.match(alertmanager, /org_id="demo"/);
  assert.match(alertmanager, /receiver: demo-webhook/);
  assert.match(alertmanager, /continue: false/);
  assert.doesNotMatch(alertmanager, /email_configs|slack_configs|pagerduty_configs|opsgenie_configs/);
  const demo = readFileSync(DEMO_RULES, 'utf8');
  assert.match(demo, /org_id: demo/);
  assert.match(demo, /alert_class: demo/);
});
