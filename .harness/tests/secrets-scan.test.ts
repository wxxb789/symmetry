import assert from "node:assert/strict";
import { existsSync, mkdirSync, readdirSync, symlinkSync } from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import hygieneChecks from "../checks/hygiene.ts";
import { fakeContext, processResult, tempDirs } from "./support.ts";

const tempDir = tempDirs();
const secrets = hygieneChecks.find((check) => check.id === "hygiene.secrets");
assert.ok(secrets);

function repository(files: Record<string, string>, listed: readonly string[], gitleaksExit = 0) {
  const root = tempDir(files);
  const seen: { gitArgs?: readonly string[]; scanArgs?: readonly string[]; stage?: string; staged?: string[] } = {};
  const context = fakeContext(async (command, args = [], options = {}) => {
    if (command === "git") {
      seen.gitArgs = args;
      return processResult({ stdout: listed.map((entry) => `${entry}\u0000`).join("") });
    }
    assert.ok(options.cwd);
    seen.scanArgs = args;
    seen.stage = options.cwd;
    seen.staged = (readdirSync(options.cwd, { recursive: true }) as string[]).map((entry) => entry.replaceAll("\\", "/")).sort();
    return processResult({ code: gitleaksExit, stderr: gitleaksExit === 0 ? "" : "leak found" });
  }, { root });
  return { root, context, seen };
}

test("gitleaks scans a redacted stage of exactly the listed regular files, removed afterwards", async () => {
  for (const [exit, status] of [[0, "PASS"], [1, "FAIL"]] as const) {
    const files = { ".gitleaks.toml": "", "src/a.ts": "a", "ignored.env": "secret", "elsewhere/b.ts": "b" };
    const { root, context, seen } = repository(files, ["src/a.ts", "link", "directory", "deleted.ts"], exit);
    mkdirSync(path.join(root, "directory"));
    symlinkSync(path.join(root, "elsewhere"), path.join(root, "link"), "junction");

    assert.equal((await secrets.run(context)).status, status);
    // Ignored files never reach git's listing, so the listing is the whole scan input.
    assert.deepEqual(seen.gitArgs, ["ls-files", "-z", "--cached", "--others", "--exclude-standard"]);
    assert.deepEqual(seen.staged, ["src", "src/a.ts"]);
    assert.deepEqual(seen.scanArgs, ["dir", ".", "--no-banner", "--redact", "--config", path.join(root, ".gitleaks.toml")]);
    assert.equal(existsSync(seen.stage ?? ""), false);
  }
});

test("a scan without its configuration or without any file fails before running gitleaks", async () => {
  const cases: Array<[Record<string, string>, string[], RegExp]> = [
    [{}, ["a"], /missing \.gitleaks\.toml/],
    [{ ".gitleaks.toml": "" }, [], /returned 0 files/],
  ];
  for (const [files, listed, detail] of cases) {
    const { context, seen } = repository(files, listed);
    const outcome = await secrets.run(context);
    assert.equal(outcome.status, "FAIL");
    assert.match(outcome.detail ?? "", detail);
    assert.equal(seen.stage, undefined);
  }
});
