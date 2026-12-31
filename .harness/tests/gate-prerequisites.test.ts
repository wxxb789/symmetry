import assert from "node:assert/strict";
import { test } from "bun:test";
import { CHECKS } from "../check.ts";
import { dockerProblem } from "../lib/docker.ts";
import { MissingToolError } from "../lib/process.ts";
import { executeChecks } from "../lib/report.ts";
import type { Check, HarnessContext } from "../lib/types.ts";
import { fakeContext, processResult, ROOT } from "./support.ts";

const byId = (id: string): Check => {
  const found = CHECKS.find((check) => check.id === id);
  assert.ok(found, id);
  return found;
};
const missing: HarnessContext["run"] = async (command) => {
  throw new MissingToolError(command);
};

test("a missing tool skips an optional-local check on a workstation and fails it under CI", async () => {
  // git answers so that hygiene.secrets reaches the missing gitleaks.
  const run: HarnessContext["run"] = async (command, args = []) =>
    command === "git" ? processResult({ stdout: "README.md\u0000" }) : missing(command, args);
  for (const [id, tool] of [["hygiene.secrets", "gitleaks"], ["release.helm", "helm"]] as const) {
    for (const [env, status] of [[{}, "SKIP"], [{ CI: "true" }, "FAIL"], [{ CI: "1" }, "FAIL"]] as const) {
      const { results } = await executeChecks([byId(id)], fakeContext(run, { env }));
      assert.equal(results[0]?.status, status, `${id} ${JSON.stringify(env)}`);
      assert.match(results[0]?.detail ?? "", new RegExp(`^${tool} not installed`));
    }
  }
  const alwaysOptional: Check = { id: "x", title: "x", group: "g", optional: true, run: () => { throw new MissingToolError("x"); } };
  assert.equal((await executeChecks([alwaysOptional], fakeContext(run, { env: { CI: "true" } }))).results[0]?.status, "SKIP");
});

test("only Docker-dependent checks declare the Docker prerequisite", () => {
  assert.deepEqual(CHECKS.filter((check) => check.requires === "docker").map((check) => check.id).sort(), [
    "containers.byo-proxy",
    "containers.control-image",
    "containers.daemon-image",
    "containers.e2e-full-stack",
    "containers.images-toolchain-free",
    "containers.pg18-tls",
    "containers.release-smoke",
    "containers.solo-image",
    "containers.solo-lifecycle",
    "containers.traefik-compose",
    "containers.traefik-edge",
    "containers.traefik-tls-modes",
  ]);
});

test("an unusable Docker daemon skips the check with the probe's reason without running it", async () => {
  const cases: Array<[HarnessContext["run"], string]> = [
    [missing, "docker CLI not found"],
    [async () => processResult({ code: 1 }), "docker daemon unavailable"],
    [async () => processResult({ code: null, timedOut: true }), "docker daemon did not answer docker info"],
  ];
  for (const [run, reason] of cases) {
    let ran = false;
    const gated: Check = { id: "x", title: "x", group: "g", optional: true, requires: "docker", run: () => ((ran = true), { status: "PASS" }) };
    const { results } = await executeChecks([gated], fakeContext(run));
    assert.deepEqual([results[0]?.status, results[0]?.detail, ran], ["SKIP", reason, false]);
  }
});

test("concurrent Docker probes of one context share a single docker info", async () => {
  let probes = 0;
  const context = fakeContext(async () => ((probes += 1), processResult()));
  assert.deepEqual(await Promise.all([dockerProblem(context), dockerProblem(context)]), [null, null]);
  await dockerProblem(context);
  assert.equal(probes, 1);
});

test("the Windows process-tree witness reports a platform boundary elsewhere", async () => {
  const context = fakeContext(missing, { platform: "linux", root: ROOT });
  assert.equal((await byId("daemon.process-tree").run(context)).status, "BOUNDARY");
});
