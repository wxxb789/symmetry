import { createReadStream, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { createInterface } from "node:readline";
import { commandCheck } from "../lib/command-check.ts";
import { assertOk, ProcessFailure, TimeoutError } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

const daemonRoot = (context: HarnessContext): string => path.join(context.root, "daemon");

// A mise-managed toolchain exports GOROOT for its own Go install while `go` resolves from PATH;
// an empty GOROOT makes the compiler use the resolved binary's stdlib instead of that stale tree.
export const GO_ENV: NodeJS.ProcessEnv = { GOROOT: "" };
const maxFailureLines = 20;

async function runGoTests(context: HarnessContext, target: string, timeoutMs: number): Promise<void> {
  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-go-test-"));
  const outputFile = path.join(dir, "go-test.log");
  try {
    assertOk(await context.run("go", ["test", "-race", "-count=1", target], {
      cwd: daemonRoot(context), env: GO_ENV, timeoutMs, outputFile,
    }));
  } catch (error) {
    if (!(error instanceof ProcessFailure || error instanceof TimeoutError)) throw error;
    // Go prints failed tests before the package summary. Preserve their names even
    // when subsequent output pushes the failure out of the process tail.
    const failures: string[] = [];
    const timeouts: string[] = [];
    let omitted = 0;
    const lines = createInterface({ input: createReadStream(outputFile), crlfDelay: Infinity });
    for await (const line of lines) {
      const group = /^panic: test timed out|^\s+(?:Test|Example|Fuzz)\S+ \([\d.hmsµn]+\)$/.test(line) ? timeouts
        : /^\s*--- FAIL:/.test(line) ? failures : null;
      if (group === null) continue;
      if (group.length < maxFailureLines) group.push(line.trim());
      else omitted++;
    }
    if (failures.length === 0 && timeouts.length === 0) throw error;
    if (omitted > 0) failures.push(`… ${omitted} more Go failure lines omitted`);
    const [summary, ...detail] = error.message.split("\n");
    throw new Error([summary, ...timeouts, ...failures, ...detail].join("\n"), { cause: error });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

const checks: Check[] = [
  commandCheck({
    id: "daemon.vet",
    title: "go vet ./...",
    group: "daemon",
    steps: [{ label: "go vet", command: "go", args: ["vet", "./..."], cwd: "daemon", env: GO_ENV, timeoutMs: 600000 }],
  }),
  {
    id: "daemon.test",
    title: "go test -race ./...",
    group: "daemon",
    async run(context) {
      await runGoTests(context, "./...", 900000);
      return { status: "PASS" };
    },
  },
  {
    id: "daemon.process-tree",
    title: "Windows Job Object process tree witness",
    group: "daemon-windows",
    async run(context) {
      if (context.platform !== "win32") {
        return { status: "BOUNDARY", detail: "the Windows Job Object witness requires Windows" };
      }
      await runGoTests(context, "./internal/proc", 600000);
      return { status: "PASS" };
    },
  },
];

export default checks;
