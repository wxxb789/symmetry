import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { PassThrough } from "node:stream";
import { test } from "bun:test";
import { CHECKS, GROUPS, main, parseArgs } from "../check.ts";
import { runProcess } from "../lib/process.ts";
import { renderJSON } from "../lib/report.ts";
import { ROOT } from "./support.ts";

async function invoke(argv: readonly string[]): Promise<{ code: number; stdout: string; stderr: string }> {
  const streams = { stdout: new PassThrough(), stderr: new PassThrough() };
  const text = { stdout: "", stderr: "" };
  for (const name of ["stdout", "stderr"] as const) streams[name].on("data", (chunk: Buffer) => (text[name] += chunk.toString()));
  const code = await main(argv, streams);
  return { code, ...text };
}

test("the gate resolves the repository from any working directory and lists every group and check", async () => {
  const outside = await runProcess(process.execPath, [path.join(ROOT, ".harness", "check.ts"), "--list"], { cwd: tmpdir() });
  assert.equal(outside.code, 0, outside.stderr);
  for (const group of Object.keys(GROUPS)) assert.match(outside.stdout, new RegExp(`^  ${group} `, "m"));
  for (const check of CHECKS) assert.ok(outside.stdout.includes(check.id), check.id);
});

test("usage errors exit 2 with usage on stderr and nothing on stdout", async () => {
  const invalid = [
    ["--bogus"],
    ["--group"],
    ["--group="],
    ["--group", "--json"],
    ["--group", "no-such-group"],
    ["--group", "hygiene", "--group", "release"],
    ["--json", "--json"],
    ["--list", "--json"],
    ["--list", "--group", "hygiene"],
    ["--help", "--list"],
  ];
  for (const argv of invalid) {
    const { code, stdout, stderr } = await invoke(argv);
    assert.equal(code, 2, argv.join(" "));
    assert.equal(stdout, "", argv.join(" "));
    assert.match(stderr, /^usage: /m, argv.join(" "));
  }
});

test("--help alone prints usage, and --group also takes an inline value", async () => {
  const { code, stdout } = await invoke(["--help"]);
  assert.equal(code, 0);
  assert.match(stdout, /^usage: /);
  assert.equal(parseArgs(["--group=release"]).group, "release");
});

test("--json prints only the versioned machine result, in group order", async () => {
  // Without a PATH, the release group's Helm check skips at once and only its file audit runs.
  const saved = process.env.PATH;
  process.env.PATH = "";
  const { code, stdout } = await invoke(["--group", "release", "--json"]).finally(() => (process.env.PATH = saved));
  const report = JSON.parse(stdout) as { schema_version: number; ok: boolean; partial: string[]; checks: Array<Record<string, unknown>> };
  assert.deepEqual(Object.keys(report), ["schema_version", "ok", "partial", "checks"]);
  assert.equal(report.schema_version, 1);
  assert.equal(code, report.ok ? 0 : 1);
  assert.deepEqual(report.checks.map((check) => check.id), GROUPS.release);
  assert.doesNotMatch(stdout, /GATE:/);
  // Each record carries exactly these fields, whatever the check object held.
  const record = { id: "a", title: "dropped", status: "PASS" as const, detail: "", ms: 1.26 };
  assert.deepEqual(JSON.parse(renderJSON({ ok: true, partial: [], results: [record] })).checks, [
    { id: "a", status: "PASS", detail: "", ms: 1.3 },
  ]);
});

test("check ids are unique, well formed, and every one belongs to a non-empty group", () => {
  const ids = CHECKS.map((check) => check.id);
  assert.equal(new Set(ids).size, ids.length);
  for (const id of ids) assert.match(id, /^[a-z0-9]+(?:[.-][a-z0-9]+)*$/);
  assert.deepEqual(Object.values(GROUPS).flat().sort(), [...ids].sort());
  for (const [group, members] of Object.entries(GROUPS)) assert.ok(members.length > 0, group);
  assert.ok(GROUPS.containers?.includes("containers.pg18-tls"));
});

test("no check, E2E journey or release smoke expects anything of a removed route", () => {
  const sources = [".harness/checks", ".harness/lib", "e2e", "scripts/release"].flatMap((directory) =>
    (readdirSync(path.join(ROOT, directory), { recursive: true }) as string[])
      .filter((file) => /\.(ts|exs|ya?ml)$/.test(file) && !file.includes("node_modules"))
      .map((file) => path.join(directory, file)),
  );
  assert.ok(sources.length > 30);
  const stale = [...sources, "contracts/generated/errors.json"].filter((file) =>
    /\/api\/v1\b|protocol_retired/.test(readFileSync(path.join(ROOT, file), "utf8")),
  );
  assert.deepEqual(stale, []);
});
