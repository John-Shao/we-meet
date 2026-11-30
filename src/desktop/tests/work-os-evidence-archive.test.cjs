const assert = require("node:assert/strict");
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");

const root = path.resolve(__dirname, "../../..");
const evidence = path.join(
  root,
  "docs/plan/assets/work-r0a-design-2026-10-25/os-evidence-2026-11-30",
);

function readJson(file) {
  return JSON.parse(fs.readFileSync(file, "utf8"));
}

function verifyArchivedManifest(name) {
  const directory = path.join(evidence, name);
  const manifest = readJson(path.join(directory, "collection.json"));
  const rawOnly = new Set(["net.xml", "dns.xml", "file.xml", "pipe.xml"]);
  assert.equal(manifest.status, "stopped");
  for (const entry of manifest.files) {
    const file = path.join(directory, entry.name);
    if (rawOnly.has(entry.name)) {
      assert.equal(
        fs.existsSync(file),
        false,
        `${name}/${entry.name} stays in raw evidence`,
      );
      continue;
    }
    const bytes = fs.readFileSync(file);
    assert.equal(bytes.length, entry.bytes, `${name}/${entry.name} size`);
    assert.equal(
      crypto.createHash("sha256").update(bytes).digest("hex"),
      entry.sha256,
      `${name}/${entry.name} hash`,
    );
  }
}

test("archived OS evidence preserves a passing negative and positive control", () => {
  const analysis = readJson(path.join(evidence, "analysis.json"));
  const provenance = readJson(path.join(evidence, "provenance.json"));
  assert.equal(analysis.passed, true);
  assert.equal(analysis.negative.passed, true);
  assert.deepEqual(analysis.negative.violations, []);
  assert.equal(analysis.negative.observed.pipeRequests, 0);
  assert.equal(analysis.positive.passed, true);
  assert.ok(analysis.positive.acceptanceRestCount > 0);
  assert.ok(analysis.positive.prepareLocalAcceptancePipeFrameCount > 0);
  assert.ok(analysis.positive.networkEvents > 0);
  assert.ok(analysis.positive.fileEvents > 0);
  assert.equal(provenance.analysis.passed, true);
  assert.equal(
    provenance.negative.pipeProvider,
    "Microsoft-Windows-Kernel-File",
  );
  assert.equal(
    provenance.positive.pipeProvider,
    "Microsoft-Windows-Kernel-File",
  );
});

test("archived filtered manifests match every copied evidence file", () => {
  verifyArchivedManifest("negative");
  verifyArchivedManifest("positive");
});

test("raw OS evidence manifests retain complete hashed inventories", () => {
  for (const name of [
    "negative-raw-collection.json",
    "positive-raw-collection.json",
  ]) {
    const manifest = readJson(path.join(evidence, name));
    assert.equal(manifest.status, "stopped");
    assert.ok(manifest.files.length >= 8);
    for (const entry of manifest.files) {
      assert.match(entry.sha256, /^[0-9a-f]{64}$/);
      assert.ok(entry.bytes > 0);
    }
  }
});
