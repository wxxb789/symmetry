import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { pathToFileURL } from "node:url";
import { test } from "bun:test";
import { runProcess, TimeoutError } from "../lib/process.ts";
import { isAlive, ROOT, tempDirs, until, writeFiles } from "./support.ts";

const tempDir = tempDirs();
// Every test spawns processes, and tree kills take seconds on a loaded Windows host.
const SPAWNS = 30_000;
const PROCESS_MODULE = JSON.stringify(pathToFileURL(path.join(ROOT, ".harness", "lib", "process.ts")).href);
const listeners = (): number[] => [process.listenerCount("SIGINT"), process.listenerCount("SIGTERM")];
/** A child that reports its pid and then never exits on its own. */
const hang = (pidFile: string): string[] => ["-e", `require("node:fs").writeFileSync(${JSON.stringify(pidFile)}, String(process.pid)); setInterval(() => {}, 1000)`];
const pidIn = (file: string): number => Number(readFileSync(file, "utf8"));
const started = (file: string): Promise<void> => until(() => existsSync(file) && pidIn(file) > 0, `the child behind ${file}`);

/** Runs `source` in its own Bun process, for behaviour that depends on process-wide state. */
async function probe(source: string, env: NodeJS.ProcessEnv = {}) {
  const directory = tempDir({ "probe.ts": `import { runProcess } from ${PROCESS_MODULE};\n${source}` });
  const result = await runProcess(process.execPath, [path.join(directory, "probe.ts"), directory], { env, timeoutMs: 30_000 });
  assert.equal(result.code, 0, result.stderr);
  return result;
}

test("a hung child is tree-killed at the deadline and leaves no signal listener", async () => {
  const before = listeners();
  const pidFile = path.join(tempDir(), "pid");
  // Long enough for the child to start, short next to its endless sleep.
  const run = runProcess(process.execPath, hang(pidFile), { timeoutMs: 1_000 });
  assert.deepEqual(listeners(), before.map((count) => count + 1), "listening while the child runs");
  await assert.rejects(run, (error) => error instanceof TimeoutError && error.result.timedOut && error.result.code === null);
  assert.deepEqual(listeners(), before);
  // A loaded host can reach the deadline before the child reports its pid; then nothing is left to outlive it.
  await until(() => !existsSync(pidFile) || !isAlive(pidIn(pidFile)), "the child to die");
}, SPAWNS);

test("aborting, before or during the run, kills the tree and resolves without a timeout", async () => {
  const before = listeners();
  const pidFile = path.join(tempDir(), "pid");
  const controller = new AbortController();
  const running = runProcess(process.execPath, hang(pidFile), { signal: controller.signal });
  await started(pidFile);
  controller.abort();
  const preAborted = runProcess(process.execPath, hang(path.join(tempDir(), "pid")), { signal: AbortSignal.abort() });
  for (const result of await Promise.all([running, preAborted])) {
    assert.deepEqual([result.code, result.timedOut], [null, false]);
  }
  assert.deepEqual(listeners(), before);
  await until(() => !isAlive(pidIn(pidFile)), "the child to die");
}, SPAWNS);

test("a signal kills every concurrent tree and is re-raised only when nothing else handles it", async () => {
  const result = await probe(`
    const directory = process.argv[2];
    const { existsSync } = await import("node:fs");
    const raised = [];
    const kill = process.kill.bind(process);
    // Record the re-raise instead of dying from it.
    process.kill = (pid, signal) => (pid === process.pid ? raised.push(signal) > 0 : kill(pid, signal));
    const children = async (names) => {
      const runs = names.map((name) => runProcess(process.execPath,
        ["-e", "require('node:fs').writeFileSync(process.argv[1], 'up'); setInterval(() => {}, 1000)", directory + "/" + name]));
      while (!names.every((name) => existsSync(directory + "/" + name))) await Bun.sleep(10);
      return runs;
    };
    const alone = await children(["a", "b"]);
    process.emit("SIGINT");
    await Promise.all(alone);
    const afterAlone = [...raised];
    process.on("SIGINT", () => {});
    const owned = await children(["c"]);
    process.emit("SIGINT");
    await Promise.all(owned);
    console.log(JSON.stringify({ afterAlone, raised, left: process.listenerCount("SIGINT") + process.listenerCount("SIGTERM") }));
  `);
  assert.deepEqual(JSON.parse(result.stdout), { afterAlone: ["SIGINT"], raised: ["SIGINT"], left: 1 });
}, SPAWNS);

test("output is LF-normalised and stdin is exactly the input, or closed", async () => {
  const echo = "process.stdout.write(JSON.stringify(await Bun.stdin.text()) + '\\r\\n'); process.stderr.write('a\\r\\nb')";
  const fed = await runProcess(process.execPath, ["-e", echo], { input: "x\r\ny" });
  assert.deepEqual([fed.stdout, fed.stderr], ['"x\\r\\ny"\n', "a\nb"]);
  assert.equal((await runProcess(process.execPath, ["-e", echo])).stdout, '""\n');
}, SPAWNS);

test("echo copies all output while the result keeps only the tail", async () => {
  const result = await probe(`
    const run = await runProcess(process.execPath, ["-e", "process.stdout.write('head-' + 'x'.repeat(100) + '-tail')"], { echo: true, maxOutputBytes: 5 });
    process.stdout.write("\\n" + run.stdout);
  `);
  assert.equal(result.stdout, `head-${"x".repeat(100)}-tail\n-tail`);
}, SPAWNS);

test("temporary stdio directories are removed after a run and after a synchronous spawn failure", async () => {
  const temp = tempDir();
  writeFiles(temp, { keep: "" });
  await probe(
    `
    await runProcess(process.execPath, ["-e", ""]);
    await runProcess(process.execPath, ["-e", ""], { cwd: process.argv[2] + "/absent" }).then(() => process.exit(3), () => {});
  `,
    { TEMP: temp, TMP: temp, TMPDIR: temp },
  );
  assert.deepEqual(readdirSync(temp).filter((entry) => entry.startsWith("symmetry-proc-")), []);
}, SPAWNS);

test.skipIf(process.platform === "win32")("abort signals each nested process group exactly once", async () => {
  const directory = tempDir();
  const pidFile = path.join(directory, "pid");
  writeFiles(directory, {
    "outer.ts": `import { runProcess } from ${PROCESS_MODULE};\nawait runProcess(process.execPath, ${JSON.stringify(hang(pidFile))});\n`,
  });
  const controller = new AbortController();
  const running = runProcess(process.execPath, [path.join(directory, "outer.ts")], { signal: controller.signal });
  await started(pidFile);
  const kill = process.kill;
  const groups: number[] = [];
  process.kill = ((pid: number, signal?: NodeJS.Signals) => (pid < 0 && groups.push(pid), kill.call(process, pid, signal))) as typeof kill;
  try {
    controller.abort();
  } finally {
    process.kill = kill;
  }
  await running;
  // The child's group and the one its own run created for the grandchild.
  assert.deepEqual([groups.length, new Set(groups).size], [2, 2]);
  await until(() => !isAlive(pidIn(pidFile)), "the grandchild to die");
}, SPAWNS);
