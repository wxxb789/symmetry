import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import eolChecks, { findEolViolations } from "../checks/eol.mjs";
import { makeContext, runProcess } from "../lib/process.mjs";

function tempRepository(t) {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-eol-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  return directory;
}

async function git(directory, args) {
  const result = await runProcess("git", args, { cwd: directory });
  assert.equal(result.code, 0, `git ${args.join(" ")}: ${result.stderr}`);
  return result;
}

async function repositoryWith(t, files) {
  const directory = tempRepository(t);
  await git(directory, ["init", "-q"]);
  await git(directory, ["config", "core.autocrlf", "false"]);
  await git(directory, ["config", "core.safecrlf", "false"]);
  for (const [name, content] of Object.entries(files)) writeFileSync(path.join(directory, name), content);
  await git(directory, ["add", "."]);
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

test("the eol check passes an LF index and fails a CRLF index", async (t) => {
  const clean = await repositoryWith(t, { "lf.txt": "one\ntwo\n" });
  const cleanResult = await eolChecks[0].run(makeContext(clean));
  assert.equal(cleanResult.status, "PASS");

  const dirty = await repositoryWith(t, { "lf.txt": "one\ntwo\n", "crlf.txt": "one\r\ntwo\r\n" });
  await assert.rejects(eolChecks[0].run(makeContext(dirty)), /crlf\.txt \(i\/crlf\)/);
});

test("the eol check fails a mixed-ending index", async (t) => {
  const mixed = await repositoryWith(t, { "mixed.txt": "one\r\ntwo\n" });
  await assert.rejects(eolChecks[0].run(makeContext(mixed)), /mixed\.txt \(i\/mixed\)/);
});
