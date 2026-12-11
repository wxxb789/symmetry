import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import test from "node:test";
import {
  assertBatchArgs,
  commandCandidates,
  MissingToolError,
  pathExtensions,
  resolveExecutable,
  runProcess,
  splitPathList,
  TimeoutError,
} from "../lib/process.mjs";

function tempDirectory(t) {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-process-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  return directory;
}

test("PATH lists split on the platform delimiter and drop quotes", () => {
  assert.deepEqual(splitPathList('"C:\\Program Files\\a";D:\\b', "win32"), ["C:\\Program Files\\a", "D:\\b"]);
  assert.deepEqual(splitPathList("/usr/bin:/bin", "posix"), ["/usr/bin", "/bin"]);
  assert.deepEqual(splitPathList("", "posix"), []);
});

test("PATHEXT is read case-insensitively and defaults on Windows", () => {
  assert.deepEqual(pathExtensions({ Path: "ignored", pathext: ".CMD;.EXE" }, "win32"), [".CMD", ".EXE"]);
  assert.deepEqual(pathExtensions({ PATHEXT: ".A", pathext: ".B" }, "win32"), [".A"]);
  assert.deepEqual(pathExtensions({ pathext: ".B" }, "win32"), [".B"]);
  assert.deepEqual(pathExtensions({ PATHEXT: ".COM;.EXE;.BAT;.CMD" }, "win32"), [".COM", ".EXE", ".BAT", ".CMD"]);
  assert.deepEqual(pathExtensions({}, "linux"), []);
});

test("Windows candidates never return a bare extensionless shim", () => {
  assert.deepEqual(commandCandidates("tool", { platform: "win32", pathext: [".EXE", ".CMD"] }), ["tool.EXE", "tool.CMD"]);
  assert.deepEqual(commandCandidates("pnpm.cmd", { platform: "win32", pathext: [".EXE", ".CMD"] }), ["pnpm.cmd"]);
  assert.deepEqual(commandCandidates("tool", { platform: "linux" }), ["tool"]);
});

test("executable resolution follows the host semantics and strips quotes", (t) => {
  const directory = tempDirectory(t);
  if (process.platform === "win32") {
    writeFileSync(path.join(directory, "pickme.cmd"), "@echo off\n");
    const found = resolveExecutable("pickme", { env: { Path: `"${directory}"` } });
    assert.equal(path.basename(found), "pickme.cmd");
  } else {
    const shim = path.join(directory, "pickme");
    writeFileSync(shim, "#!/bin/sh\nexit 0\n");
    chmodSync(shim, 0o755);
    assert.equal(resolveExecutable("pickme", { env: { PATH: `"${directory}"` } }), shim);
  }
  assert.throws(() => resolveExecutable("no-such-symmetry-tool", { env: { PATH: directory } }), MissingToolError);
});

test(".cmd arguments reject shell metacharacters", () => {
  for (const argument of ["a&b", "a|b", "a>b", "a<b", "a^b", "a%PATH%b", "a!b", "a(b)", "a\nb"]) {
    assert.throws(() => assertBatchArgs("tool.cmd", [argument]), /metacharacter/, argument);
  }
  assertBatchArgs("tool.cmd", ["safe", "a b", "C:\\x\\y", "--flag=1"]);
});

test("child output is normalized from CRLF to LF", async () => {
  const result = await runProcess(process.execPath, ["-e", "process.stdout.write('a\\r\\nb\\r\\n')"]);
  assert.equal(result.code, 0);
  assert.equal(result.stdout, "a\nb\n");
});

test("a hung child is killed at the deadline", async () => {
  const started = Date.now();
  await assert.rejects(
    runProcess(process.execPath, ["-e", "setTimeout(() => {}, 15000)"], { timeoutMs: 400 }),
    TimeoutError,
  );
  assert.ok(Date.now() - started < 5000, "timeout must not wait for the child to finish");
});

test("a missing executable is reported as MissingToolError", async () => {
  await assert.rejects(runProcess("no-such-symmetry-tool", []), MissingToolError);
});

test(
  "batch fixtures run through cmd.exe and reject metacharacters before spawning",
  { skip: process.platform !== "win32" },
  async (t) => {
    const directory = tempDirectory(t);
    const hello = path.join(directory, "hello.cmd");
    writeFileSync(hello, "@echo off\r\necho batch-ok %~1\r\n");
    const result = await runProcess(hello, ["a b"], { cwd: directory });
    assert.equal(result.code, 0, result.stderr);
    assert.match(result.stdout, /batch-ok a b/);
    assert.ok(!result.stdout.includes("\r"));

    const marker = path.join(directory, "marker.txt");
    const unsafe = path.join(directory, "unsafe.cmd");
    writeFileSync(unsafe, `@echo off\r\necho x > "${marker}"\r\n`);
    await assert.rejects(runProcess(unsafe, ["a&b"], { cwd: directory }), /metacharacter/);
    assert.equal(existsSync(marker), false);
  },
);
