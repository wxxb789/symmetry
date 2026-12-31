import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { GROUPS } from "../check.ts";
import { verifyParsedReleaseFormalGate, verifyWorkflowSet } from "../lib/ci-parity.ts";
import { ROOT } from "./support.ts";

type Workflow = any;
const load = (name: string): Workflow => Bun.YAML.parse(readFileSync(path.join(ROOT, ".github", "workflows", name), "utf8"));
const real = { "ci.yml": load("ci.yml"), "formal.yml": load("formal.yml"), "release.yml": load("release.yml") };

/** Applies each mutation to a copy of the real workflows and expects a finding that matches. */
function assertFindings(name: keyof typeof real, cases: Array<[string, (workflow: Workflow) => void, RegExp]>): void {
  for (const [label, mutate, finding] of cases) {
    const workflows = structuredClone(real);
    mutate(workflows[name]);
    const findings = verifyWorkflowSet(workflows, { groups: GROUPS });
    assert.ok(findings.some((entry) => finding.test(entry)), `${label}: ${JSON.stringify(findings)}`);
  }
}

const invocation = (job: Workflow): Workflow => job.steps.find((step: Workflow) => String(step.run).startsWith("bun run .harness/check.ts"));
const action = (job: Workflow): Workflow => job.steps.find((step: Workflow) => step.uses);
const upload = (workflow: Workflow): Workflow =>
  Object.values(workflow.jobs as Record<string, Workflow>)
    .flatMap((job) => job.steps)
    .find((step) => String(step.uses).startsWith("actions/upload-artifact@"));

test("the committed workflows own every harness group exactly once", () => {
  assert.deepEqual(verifyWorkflowSet(structuredClone(real), { groups: GROUPS }), []);
});

test("ci.yml has one job per non-formal group, each invoking its own group", () => {
  assertFindings("ci.yml", [
    ["missing job", (w) => delete w.jobs.hygiene, /missing job hygiene/],
    ["job without a group", (w) => (w.jobs.extra = w.jobs.hygiene), /job extra has no harness group/],
    ["formal job", (w) => (w.jobs.formal = w.jobs.hygiene), /job formal belongs in formal\.yml/],
    ["wrong group", (w) => (invocation(w.jobs.hygiene).run = "bun run .harness/check.ts --group release"), /invokes group release but the job is hygiene/],
    ["no invocation", (w) => (w.jobs.hygiene.steps = w.jobs.hygiene.steps.filter((s: Workflow) => s !== invocation(w.jobs.hygiene))), /does not invoke/],
    ["two invocations", (w) => w.jobs.hygiene.steps.push(invocation(w.jobs.hygiene)), /invokes the harness 2 times/],
  ]);
});

test("ci.yml cannot skip, tolerate or restate a check", () => {
  assertFindings("ci.yml", [
    ...[false, "FALSE", 0, "failure()"].map((condition): [string, (w: Workflow) => void, RegExp] => [
      `job if ${String(condition)}`, (w) => (w.jobs.hygiene.if = condition), /job hygiene is conditional/,
    ]),
    ["step if", (w) => (invocation(w.jobs.hygiene).if = "${{ false }}"), /is conditional/],
    ["failure-only step that is not an upload", (w) => (invocation(w.jobs.hygiene).if = "failure()"), /is conditional/],
    ["job continue-on-error", (w) => (w.jobs.hygiene["continue-on-error"] = false), /sets continue-on-error/],
    ["step continue-on-error", (w) => (invocation(w.jobs.hygiene)["continue-on-error"] = "${{ TRUE }}"), /sets continue-on-error/],
    ["restated command", (w) => w.jobs.hygiene.steps.push({ run: "gofmt -l ." }), /restates an individual command: gofmt/],
    ["restated through the install step", (w) => w.jobs.hygiene.steps.push({ run: "pnpm install --frozen-lockfile\ngofmt -l ." }), /restates an individual command/],
    ["upload that always runs", (w) => (upload(w).if = "always()"), /must gate only on failure\(\)/],
    ["upload with a command", (w) => (upload(w).run = "true"), /upload declares a run command/],
  ]);
});

test("every action in every workflow is SHA-pinned", () => {
  for (const [name, job] of [["ci.yml", "hygiene"], ["formal.yml", "formal"], ["release.yml", "publish"]] as const) {
    assertFindings(name, [[name, (w) => (action(w.jobs[job]).uses = action(w.jobs[job]).uses.replace(/@.*/, "@v1")), /unpinned action: .+@v1$/]]);
  }
});

test("formal.yml is manual or called, and only invokes the formal group", () => {
  assertFindings("formal.yml", [
    ...["push", "pull_request"].map((trigger): [string, (w: Workflow) => void, RegExp] => [
      trigger, (w) => (w.on[trigger] = null), new RegExp(`forbidden trigger ${trigger}`),
    ]),
    ["restated command", (w) => w.jobs.formal.steps.push({ run: "quint test" }), /restates an individual command/],
    ["wrong group", (w) => (invocation(w.jobs.formal).run = "bun run .harness/check.ts --group hygiene"), /invokes group hygiene/],
    ["continue-on-error", (w) => (w.jobs.formal["continue-on-error"] = true), /sets continue-on-error/],
  ]);
});

test("release.yml cannot publish or push an image without a successful formal run", () => {
  assertFindings("release.yml", [
    ["no formal call", (w) => delete w.jobs[formalCall(w)], /must call \.\/\.github\/workflows\/formal\.yml/],
    ["conditional formal call", (w) => (w.jobs[formalCall(w)].if = "false"), /is conditional/],
    ["publish not needing formal", (w) => (w.jobs.publish.needs = []), /publish job must need the formal/],
    ["containers not needing formal", (w) => (w.jobs.containers.needs = []), /containers job must need the formal/],
    ["shell push job", (w) => (w.jobs.side = { steps: [{ run: "docker image push x" }] }), /side job must need the formal/],
    ["action push job", (w) => (w.jobs.side = { steps: [{ uses: "docker/build-push-action@v1" }] }), /side job must need the formal/],
    ["conditional containers", (w) => (w.jobs.containers.if = "true"), /containers job must not set a job-level if/],
    ...["${{ always() }}", "ALWAYS() && true", "!success() || failure()"].map((condition): [string, (w: Workflow) => void, RegExp] => [
      condition, (w) => (w.jobs.publish.if = condition), /publish job must not override implicit success\(\)/,
    ]),
  ]);
  assert.deepEqual(verifyParsedReleaseFormalGate(real["release.yml"]), []);
});

function formalCall(workflow: Workflow): string {
  return Object.keys(workflow.jobs).find((name) => workflow.jobs[name].uses === "./.github/workflows/formal.yml")!;
}
