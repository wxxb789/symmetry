import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, test } from "bun:test";
import eolChecks, { findEolViolations } from "../checks/eol.ts";
import { makeContext, runProcess } from "../lib/process.ts";
import type { ProcessResult } from "../lib/types.ts";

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

function tempRepository(): string {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-eol-"));
  tempDirs.push(directory);
  return directory;
}

async function git(directory: string, args: readonly string[]): Promise<ProcessResult> {
  const result = await runProcess("git", args, { cwd: directory });
  assert.equal(result.code, 0, `git ${args.join(" ")}: ${result.stderr}`);
  return result;
}

async function repositoryWith(files: Record<string, string>): Promise<string> {
  const directory = tempRepository();
  await git(directory, ["init", "-q"]);
  await git(directory, ["config", "core.autocrlf", "false"]);
  await git(directory, ["config", "core.safecrlf", "false"]);
  for (const [name, content] of Object.entries(files)) writeFileSync(path.join(directory, name), content);
  if (Object.keys(files).length > 0) await git(directory, ["add", "."]);
  return directory;
}

test("findEolViolations accepts LF and binary markers only", () => {
  const { violations, malformed } = findEolViolations(
    [
      "i/lf    w/lf    attr/text=auto \tgood.txt",
      "i/-text w/-text attr/-text       \tblob.bin",
      "i/crlf  w/crlf  attr/text=auto \tbad.txt",
      "i/mixed w/mixed attr/text=auto \tmixed.txt",
    ].join("\n"),
  );
  assert.deepEqual(malformed, []);
  assert.deepEqual(violations, [
    { file: "bad.txt", marker: "i/crlf" },
    { file: "mixed.txt", marker: "i/mixed" },
  ]);
});

test("the eol check passes an LF index and fails a CRLF index", async () => {
  const eolCheck = eolChecks[0];
  assert.ok(eolCheck);
  const clean = await repositoryWith({ "lf.txt": "one\ntwo\n" });
  const cleanResult = await eolCheck.run(makeContext(clean));
  assert.equal(cleanResult.status, "PASS");

  const dirty = await repositoryWith({ "lf.txt": "one\ntwo\n", "crlf.txt": "one\r\ntwo\r\n" });
  await assert.rejects(async () => { await eolCheck.run(makeContext(dirty)); }, /crlf\.txt \(i\/crlf\)/);
}, 15000);

test("the eol check fails a mixed-ending index", async () => {
  const eolCheck = eolChecks[0];
  assert.ok(eolCheck);
  const mixed = await repositoryWith({ "mixed.txt": "one\r\ntwo\n" });
  await assert.rejects(async () => { await eolCheck.run(makeContext(mixed)); }, /mixed\.txt \(i\/mixed\)/);
}, 15000);

test("the eol check fails closed when git ls-files returns 0 tracked files", async () => {
  const eolCheck = eolChecks[0];
  assert.ok(eolCheck);
  const empty = await repositoryWith({});
  await assert.rejects(async () => { await eolCheck.run(makeContext(empty)); }, /0 tracked files/);
}, 15000);
