const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { spawnSync } = require("node:child_process");
const { test } = require("node:test");

const script = path.resolve(__dirname, "../scripts/work-os-capture.ps1");

function preflight(t, kernelPipeAvailable) {
  if (process.platform !== "win32") {
    t.skip("PowerShell capture preflight requires Windows");
    return;
  }
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "work-os-capture-"));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const bin = path.join(root, "bin");
  const evidence = path.join(root, "evidence");
  fs.mkdirSync(bin);
  fs.mkdirSync(evidence);
  fs.writeFileSync(
    path.join(bin, "logman.cmd"),
    [
      "@echo off",
      `if /I "%1 %2 %3"=="query providers Microsoft-Windows-Kernel-Pipe" exit /b ${kernelPipeAvailable ? 0 : 1}`,
      'if /I "%1 %2 %3"=="query providers Microsoft-Windows-Kernel-File" exit /b 0',
      "exit /b 1",
      "",
    ].join("\r\n"),
  );
  fs.writeFileSync(
    path.join(bin, "pktmon.cmd"),
    "@echo off\r\necho Packet Monitor is not running.\r\nexit /b 0\r\n",
  );
  fs.writeFileSync(
    path.join(bin, "tracerpt.cmd"),
    "@echo off\r\nexit /b 0\r\n",
  );
  const result = spawnSync(
    "powershell.exe",
    [
      "-NoProfile",
      "-ExecutionPolicy",
      "Bypass",
      "-File",
      script,
      "-Mode",
      "Preflight",
      "-EvidenceDir",
      evidence,
    ],
    {
      encoding: "utf8",
      env: { ...process.env, PATH: `${bin};${process.env.PATH}` },
      timeout: 30000,
      windowsHide: true,
    },
  );
  assert.ok([0, 2].includes(result.status), result.stderr || result.stdout);
  return JSON.parse(
    fs.readFileSync(path.join(evidence, "preflight.json"), "utf8"),
  );
}

test("preflight records Kernel-File fallback when Kernel-Pipe is absent", (t) => {
  const result = preflight(t, false);
  if (!result) return;
  assert.equal(result.pipeProvider, "Microsoft-Windows-Kernel-File");
});

test("preflight prefers Kernel-Pipe when it is registered", (t) => {
  const result = preflight(t, true);
  if (!result) return;
  assert.equal(result.pipeProvider, "Microsoft-Windows-Kernel-Pipe");
});

test("stop skips copying an in-place idle marker onto itself", () => {
  const source = fs.readFileSync(script, "utf8");
  assert.match(
    source,
    /\[string\]::Equals\(\[IO\.Path\]::GetFullPath\(\$session\.markerPath\), \$markerDestination, \[StringComparison\]::OrdinalIgnoreCase\)/,
  );
});

test("Kernel-File traces use the write-focused keyword mask", () => {
  const source = fs.readFileSync(script, "utf8");
  assert.match(source, /Microsoft-Windows-Kernel-File'\) \{ '0x1EF0' \}/);
});

test("E2E clears persisted pipe logs before each run", () => {
  const source = fs.readFileSync(
    path.resolve(__dirname, "../scripts/work-e2e-smoke.cjs"),
    "utf8",
  );
  assert.match(
    source,
    /for \(const name of \["acceptance-pipe\.jsonl", "approval-pipe\.jsonl"\]\)[\s\S]*?fs\.writeFileSync\(path\.join\(output, name\), ""\)/,
  );
});

test("stop writes stoppedAt through the ordered session indexer", () => {
  const source = fs.readFileSync(script, "utf8");
  assert.match(source, /\$session\['stoppedAt'\] = \$collection\.stoppedAt/);
});
