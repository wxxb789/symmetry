import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { fileURLToPath, pathToFileURL } from "node:url";
import { afterEach, test } from "bun:test";
import {
  assertBatchArgs,
  commandCandidates,
  comspecFromEnv,
  MissingToolError,
  pathExtensions,
  quoteCmdArgument,
  resolveExecutable,
  runProcess,
  splitPathList,
  TimeoutError,
} from "../lib/process.ts";

const PROCESS_MODULE = fileURLToPath(new URL("../lib/process.ts", import.meta.url));

interface ListenerProbe {
  before: number[];
  during: number[];
  after: number[];
}

const tempDirs: string[] = [];
afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop();
    if (dir) {
      try {
        rmSync(dir, { recursive: true, force: true });
      } catch { /* best-effort Windows temp cleanup */ }
    }
  }
});

function tempDirectory(): string {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-process-"));
  tempDirs.push(directory);
  return directory;
}

function canonical(value: string): string {
  try {
    return realpathSync.native(value);
  } catch {
    return path.resolve(value);
  }
}

test("PATH lists split on the platform delimiter and drop quotes", () => {
  assert.deepEqual(splitPathList('"C:\\Program Files\\a";D:\\b', "win32"), ["C:\\Program Files\\a", "D:\\b"]);
  assert.deepEqual(splitPathList("/usr/bin:/bin", "linux"), ["/usr/bin", "/bin"]);
  assert.deepEqual(splitPathList("", "linux"), []);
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
  assert.deepEqual(commandCandidates("python3.12", { platform: "win32", pathext: [".exe", ".cmd"] }), [
    "python3.12.exe",
    "python3.12.cmd",
  ]);
  assert.deepEqual(commandCandidates("my.tool.cmd", { platform: "win32", pathext: [".exe", ".cmd"] }), ["my.tool.cmd"]);
  assert.deepEqual(commandCandidates("tool", { platform: "linux" }), ["tool"]);
});

test("executable resolution follows the host semantics and strips quotes", () => {
  const directory = tempDirectory();
  if (process.platform === "win32") {
    writeFileSync(path.join(directory, "pickme.cmd"), "@echo off\n");
    const found = resolveExecutable("pickme", { env: { Path: `"${directory}"` } });
    assert.equal(path.basename(found), "pickme.cmd");
    writeFileSync(path.join(directory, "python3.12.exe"), "");
    assert.equal(
      path.basename(resolveExecutable("python3.12", { env: { Path: directory, PATHEXT: ".exe;.cmd" } })),
      "python3.12.exe",
    );
  } else {
    const shim = path.join(directory, "pickme");
    writeFileSync(shim, "#!/bin/sh\nexit 0\n");
    chmodSync(shim, 0o755);
    assert.equal(resolveExecutable("pickme", { env: { PATH: `"${directory}"` } }), shim);
  }
  assert.throws(() => resolveExecutable("no-such-symmetry-tool", { env: { PATH: directory } }), MissingToolError);
});

test("a directory named like an executable is never selected", () => {
  const directory = tempDirectory();
  mkdirSync(path.join(directory, process.platform === "win32" ? "not-a-tool.cmd" : "not-a-tool"));
  assert.throws(() => resolveExecutable("not-a-tool", { env: { PATH: directory } }), MissingToolError);
});

test("relative path-qualified commands resolve against the provided cwd", () => {
  const directory = tempDirectory();
  const bin = path.join(directory, "bin");
  mkdirSync(bin);
  const name = process.platform === "win32" ? "tool.cmd" : "tool";
  const file = path.join(bin, name);
  writeFileSync(file, process.platform === "win32" ? "@echo off\n" : "#!/bin/sh\nexit 0\n");
  if (process.platform !== "win32") chmodSync(file, 0o755);
  const command = process.platform === "win32" ? ".\\bin\\tool" : "./bin/tool";
  assert.equal(canonical(resolveExecutable(command, { cwd: directory })), canonical(file));
});

test("batch arguments containing =, , or ; are quoted", () => {
  assert.equal(quoteCmdArgument(""), '""');
  assert.equal(quoteCmdArgument("plain"), "plain");
  assert.equal(quoteCmdArgument("a b"), '"a b"');
  assert.equal(quoteCmdArgument("--flag=1"), '"--flag=1"');
  assert.equal(quoteCmdArgument("a,b"), '"a,b"');
  assert.equal(quoteCmdArgument("a;b"), '"a;b"');
  assert.equal(quoteCmdArgument('a"b'), '"a""b"');
  assert.equal(quoteCmdArgument("a\tb"), '"a\tb"');
});

test("ComSpec is read case-insensitively from the provided environment", () => {
  assert.equal(comspecFromEnv({ comspec: "C:\\tools\\cmd.exe" }), "C:\\tools\\cmd.exe");
  assert.equal(comspecFromEnv({ COMSPEC: "D:\\cmd.exe" }), "D:\\cmd.exe");
  assert.equal(comspecFromEnv({ ComSpec: "E:\\cmd.exe", comspec: "F:\\cmd.exe" }), "E:\\cmd.exe");
  assert.equal(comspecFromEnv({}), "cmd.exe");
});

test(".cmd arguments and executable paths reject shell metacharacters", () => {
  for (const argument of ["a&b", "a|b", "a>b", "a<b", "a^b", "a%PATH%b", "a!b", "a(b)", "a\nb"]) {
    assert.throws(() => assertBatchArgs("tool.cmd", [argument]), /metacharacter/, argument);
    assert.throws(() => assertBatchArgs("tool.cmd", [], `C:\\dir\\${argument}\\tool.cmd`), /metacharacter/, argument);
  }
  assertBatchArgs("tool.cmd", ["safe", "a b", "C:\\x\\y", "--flag=1"], "C:\\tools\\tool.cmd");
});

test("child output is normalized from CRLF to LF", async () => {
  const result = await runProcess(process.execPath, ["-e", "process.stdout.write('a\\r\\nb\\r\\n')"]);
  assert.equal(result.code, 0);
  assert.equal(result.stdout, "a\nb\n");
});

test("a hung child is killed at the deadline", async () => {
  const started = Date.now();
  const before = [process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")];
  await assert.rejects(
    runProcess(process.execPath, ["-e", "setTimeout(() => {}, 15000)"], { timeoutMs: 400 }),
    TimeoutError,
  );
  assert.ok(Date.now() - started < 5000, "timeout must not wait for the child to finish");
  assert.deepEqual([process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")], before);
}, 15000);

test("signal-forwarding listeners are installed while a child runs and never leak", async () => {
  const directory = tempDirectory();
  const script = path.join(directory, "listener-probe.ts");
  writeFileSync(
    script,
    `import { runProcess } from ${JSON.stringify(pathToFileURL(PROCESS_MODULE).href)};
const before = [process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")];
const pending: Promise<unknown> = runProcess(process.execPath, ["-e", "setTimeout(() => {}, 600)"], { timeoutMs: 10000 });
await new Promise((resolve) => setTimeout(resolve, 200));
const during = [process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")];
await pending;
const after = [process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")];
console.log(JSON.stringify({ before, during, after }));
`,
  );
  const result = await runProcess(process.execPath, [script], { timeoutMs: 20000 });
  assert.equal(result.code, 0, result.stderr);
  const probe = JSON.parse(result.stdout.trim().split("\n").at(-1) ?? "{}") as ListenerProbe;
  const [beforeSigint = 0, beforeSigterm = 0] = probe.before;
  assert.deepEqual(probe.during, [beforeSigint + 1, beforeSigterm + 1]);
  assert.deepEqual(probe.after, probe.before);
}, 25000);

test("a missing executable is reported as MissingToolError", async () => {
  await assert.rejects(runProcess("no-such-symmetry-tool", []), MissingToolError);
});

test("synchronous spawn failures clean up temporary stdio directories", async () => {
  const missingCwd = path.join(tempDirectory(), "does-not-exist");
  const before = new Set(readdirSync(tmpdir()).filter((name) => name.startsWith("symmetry-proc-")));
  await assert.rejects(
    runProcess(process.execPath, ["-e", "process.exit(0)"], { cwd: missingCwd }),
  );
  const leaked = readdirSync(tmpdir()).filter((name) => name.startsWith("symmetry-proc-") && !before.has(name));
  assert.deepEqual(leaked, []);
});

test.skipIf(process.platform !== "win32")(
  "batch fixtures run through cmd.exe and reject metacharacters before spawning",
  async () => {
    const directory = tempDirectory();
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

    const unsafeDir = path.join(directory, "bad%PATH%dir");
    mkdirSync(unsafeDir);
    const unsafeExec = path.join(unsafeDir, "tool.cmd");
    writeFileSync(unsafeExec, `@echo off\r\necho x > "${marker}"\r\n`);
    await assert.rejects(runProcess(unsafeExec, ["safe"], { cwd: directory }), /metacharacter/);
    assert.equal(existsSync(marker), false);
  },
  15000,
);
