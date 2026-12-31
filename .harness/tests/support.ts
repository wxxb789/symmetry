// Helpers shared by the harness self-tests. Not a test file.
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { afterAll } from "bun:test";
import type { HarnessContext, ProcessResult } from "../lib/types.ts";

export const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

/** A temp-directory factory whose directories are removed when the calling file finishes. */
export function tempDirs(): (files?: Record<string, string | Uint8Array>) => string {
  const created: string[] = [];
  afterAll(() => {
    for (const directory of created) rmSync(directory, { recursive: true, force: true });
  });
  return (files = {}) => {
    const directory = mkdtempSync(path.join(tmpdir(), "symmetry-test-"));
    created.push(directory);
    writeFiles(directory, files);
    return directory;
  };
}

export function writeFiles(directory: string, files: Record<string, string | Uint8Array>): void {
  for (const [relative, content] of Object.entries(files)) {
    const file = path.join(directory, relative);
    mkdirSync(path.dirname(file), { recursive: true });
    writeFileSync(file, content);
  }
}

export function processResult(overrides: Partial<ProcessResult> = {}): ProcessResult {
  return { command: "fake", args: [], code: 0, signal: null, stdout: "", stderr: "", timedOut: false, durationMs: 0, ...overrides };
}

/** A context whose commands never spawn anything unless `run` does. */
export function fakeContext(
  run: HarnessContext["run"] = async (command, args = []) => processResult({ command, args: [...args] }),
  overrides: Partial<HarnessContext> = {},
): HarnessContext {
  return { root: ROOT, env: {}, platform: process.platform, groups: {}, node: "node", run, ...overrides };
}

/** An executable named `name` in `directory` that runs `source` with Bun. */
export function fakeCommand(directory: string, name: string, source: string): string {
  const script = path.join(directory, `${name}.ts`);
  writeFileSync(script, source);
  if (process.platform === "win32") {
    const wrapper = path.join(directory, `${name}.cmd`);
    writeFileSync(wrapper, `@"${process.execPath}" "${script}" %*\r\n`);
    return wrapper;
  }
  const wrapper = path.join(directory, name);
  writeFileSync(wrapper, `#!/bin/sh\nexec "${process.execPath}" "${script}" "$@"\n`);
  chmodSync(wrapper, 0o755);
  return wrapper;
}

export function isAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

/** Polls an OS-level condition that has no event to await (a file appearing, a process exiting). */
export async function until(condition: () => boolean, what: string, timeoutMs = 10_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!condition()) {
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await Bun.sleep(10);
  }
}
