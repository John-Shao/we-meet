import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { join } from 'node:path';

const HERE = fileURLToPath(new URL('.', import.meta.url));
const ROOT = join(HERE, '..', '..', '..', '..', '..');
const SCRIPT = join(ROOT, 'scripts', 'work-provider-fixture-e2e.py');
const COMPOSE = join(ROOT, 'src', 'work', 'fixture', 'compose.yaml');

test('local provider fixture orchestrator passes its Docker-free safety self-tests', () => {
  const result = spawnSync('python', [SCRIPT, '--self-test'], {
    cwd: ROOT,
    encoding: 'utf8',
    timeout: 30_000,
  });
  assert.equal(result.status, 0, `${result.stdout}\n${result.stderr}`);
  assert.match(result.stderr, /Ran 10 tests/);
  assert.match(result.stderr, /^OK$/m);
});

test('fixture Compose publishes no ports and uses only an internal network', () => {
  const compose = readFileSync(COMPOSE, 'utf8');
  assert.doesNotMatch(compose, /^\s+ports:/m);
  assert.doesNotMatch(compose, /^\s+external:/m);
  assert.match(compose, /fixture:\s*\n\s+driver: bridge\s*\n\s+internal: true/);
  assert.match(compose, /context: \.\./);
  assert.match(compose, /dockerfile: fixture\/Dockerfile/);
  assert.match(compose, /network_mode: service:runner/);
  assert.match(compose, /content-data:\/var\/lib\/work\/content/);

  const script = readFileSync(SCRIPT, 'utf8');
  assert.match(script, /env\["DOCKER_CONTEXT"\] = docker_context/);
  const dockerignore = readFileSync(join(ROOT, 'src', 'work', '.dockerignore'), 'utf8');
  assert.match(dockerignore, /\*\*\/node_modules/);
  assert.match(dockerignore, /\*\*\/\*\.key/);
  assert.match(dockerignore, /\*\*\/\*\.pem/);
});
