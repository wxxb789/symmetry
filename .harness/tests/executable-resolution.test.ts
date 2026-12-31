import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, realpathSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { test } from "bun:test";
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
} from "../lib/process.ts";
import { tempDirs, writeFiles } from "./support.ts";

const tempDir = tempDirs();
const windows = process.platform === "win32";

test("PATH and PATHEXT follow the platform's syntax", () => {
  assert.deepEqual(splitPathList('/a:"/b c"::', "linux"), ["/a", "/b c"]);
  assert.deepEqual(splitPathList('C:\\a;"C:\\b;";', "win32").slice(0, 1), ["C:\\a"]);
  assert.deepEqual(pathExtensions({ PathExt: ".EXE;CMD;.EXE" }, "win32"), [".EXE", ".CMD"]);
  assert.deepEqual(pathExtensions({}, "win32"), [".COM", ".EXE", ".BAT", ".CMD"]);
  assert.deepEqual(pathExtensions({ PATHEXT: "" }, "win32"), [".COM", ".EXE", ".BAT", ".CMD"]);
  assert.deepEqual(pathExtensions({ PATHEXT: ".EXE" }, "linux"), []);
});

test("Windows candidates never include a bare extensionless shim", () => {
  const pathext = [".exe", ".cmd"];
  assert.deepEqual(commandCandidates("tool", { platform: "win32", pathext }), ["tool.exe", "tool.cmd"]);
  assert.deepEqual(commandCandidates("tool.CMD", { platform: "win32", pathext }), ["tool.CMD"]);
  assert.deepEqual(commandCandidates("tool.v2", { platform: "win32", pathext }), ["tool.v2.exe", "tool.v2.cmd"]);
  assert.deepEqual(commandCandidates("tool", { platform: "linux" }), ["tool"]);
});

test("resolution uses the given env and cwd, skips directories and reports a missing tool", async () => {
  const name = windows ? "tool.cmd" : "tool";
  const directory = tempDir({ [`bin/${name}`]: "" });
  const tool = path.join(directory, "bin", name);
  if (!windows) chmodSync(tool, 0o755);
  const decoy = tempDir();
  mkdirSync(path.join(decoy, name));
  const env = { PATH: [decoy, path.join(directory, "bin")].join(path.delimiter), PATHEXT: ".CMD" };
  const resolved = (command: string, cwd?: string) =>
    realpathSync.native(resolveExecutable(command, { env, ...(cwd ? { cwd } : {}) })).toLowerCase();
  const expected = realpathSync.native(tool).toLowerCase();
  assert.equal(resolved("tool"), expected);
  assert.equal(resolved("./bin/tool", directory), expected);
  assert.throws(() => resolveExecutable("tool", { env: { PATH: decoy } }), MissingToolError);
  // A one-directory PATH: walking a workstation's whole PATH for a miss takes seconds on Windows.
  await assert.rejects(runProcess("no-such-symmetry-tool", [], { env: { PATH: decoy } }), MissingToolError);
});

test("batch invocations refuse shell metacharacters and quote what cmd.exe would split", () => {
  for (const unsafe of ["a&b", "a|b", "a>b", "%PATH%", "a^b", 'a"b', "a!", "(a)", "a\nb"]) {
    assert.throws(() => assertBatchArgs("x.cmd", [unsafe]), /metacharacter in argument/, unsafe);
    assert.throws(() => assertBatchArgs("x.cmd", [], unsafe), /metacharacter in executable path/, unsafe);
  }
  assert.doesNotThrow(() => assertBatchArgs("x.cmd", ["a b", "k=v,w;z"], "C:\\dir\\x.cmd"));
  for (const value of ["", "a b", "k=v", "a,b", "a;b"]) assert.equal(quoteCmdArgument(value), `"${value}"`);
  assert.equal(quoteCmdArgument('say "hi"'), '"say ""hi"""');
  assert.equal(quoteCmdArgument("C:\\dir\\a-b.cmd"), "C:\\dir\\a-b.cmd");
  assert.equal(comspecFromEnv({ COMSPEC: "x.exe" }, "win32"), "x.exe");
  assert.equal(comspecFromEnv({}, "win32"), "cmd.exe");
});

test.skipIf(!windows)("a .cmd runs through cmd.exe and an unsafe argument spawns nothing", async () => {
  const directory = tempDir();
  writeFiles(directory, { "echo.cmd": "@echo off\r\necho got %~1\r\n", "mark.cmd": "@echo off\r\necho x > marker\r\n" });
  const result = await runProcess(path.join(directory, "echo.cmd"), ["a b"], { cwd: directory });
  assert.equal(result.stdout.trim(), "got a b", result.stderr);
  await assert.rejects(runProcess(path.join(directory, "mark.cmd"), ["a&b"], { cwd: directory }), /metacharacter/);
  assert.equal(existsSync(path.join(directory, "marker")), false);
});
