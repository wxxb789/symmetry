import { createReadStream, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { createInterface } from "node:readline";
import { commandCheck } from "../lib/command-check.ts";
import { assertOk, ProcessFailure, TimeoutError } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";
import { GO_ENV } from "./shared.ts";

const daemonRoot = (context: HarnessContext): string => path.join(context.root, "daemon");

const maxFailureLines = 20;

async function runGoTests(context: HarnessContext, args: string[], timeoutMs: number): Promise<void> {
  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-go-test-"));
  const outputFile = path.join(dir, "go-test.log");
  try {
    assertOk(await context.run("go", ["test", "-count=1", ...args], {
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
    title: "go vet ./... (host, windows, darwin)",
    group: "daemon",
    // Build-tagged Windows and macOS files are invisible to a Linux-only vet.
    steps: [
      { label: "go vet", command: "go", args: ["vet", "./..."], cwd: "daemon", env: GO_ENV, timeoutMs: 600000 },
      ...[["windows", "amd64"], ["darwin", "arm64"]].map(([goos, goarch]) => ({
        label: `go vet ${goos}/${goarch}`, command: "go", args: ["vet", "./..."], cwd: "daemon",
        env: { ...GO_ENV, GOOS: goos, GOARCH: goarch }, timeoutMs: 600000,
      })),
    ],
  }),
  {
    id: "daemon.test",
    title: "go test -race ./...",
    group: "daemon",
    async run(context) {
      await runGoTests(context, ["-race", "./..."], 900000);
      return { status: "PASS" };
    },
  },
  {
    id: "daemon.windows-test",
    title: "go test ./... on Windows (Job Object, named pipe, ACL witnesses)",
    group: "daemon-windows",
    async run(context) {
      if (context.platform !== "win32") {
        return { status: "BOUNDARY", detail: "the Windows daemon suite requires Windows" };
      }
      // Race coverage comes from the Linux daemon group; this job proves Windows-specific behaviour.
      await runGoTests(context, ["./..."], 1200000);
      return { status: "PASS" };
    },
  },
];

export default checks;
