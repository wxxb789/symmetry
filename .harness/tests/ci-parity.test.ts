import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { parse } from "yaml";
import { GROUPS } from "../check.ts";
import { verifyCiParity, verifyParsedCi } from "../lib/ci-parity.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const CI = readFileSync(path.join(ROOT, ".github", "workflows", "ci.yml"), "utf8");

interface CiJob {
  steps: Array<Record<string, unknown>>;
}

interface CiWorkflow {
  jobs: Record<string, CiJob>;
}

test("real ci.yml maps every job to exactly one harness group", async () => {
  assert.deepEqual(await verifyCiParity(CI, { groups: GROUPS }), []);
  const workflow = parse(CI) as CiWorkflow;
  assert.deepEqual(Object.keys(workflow.jobs).sort(), Object.keys(GROUPS).sort());
  for (const [group, ids] of Object.entries(GROUPS)) {
    assert.ok(ids.length > 0, `group ${group} has no checks`);
  }
});

test("mutations that weaken CI wiring fail the parity proof", async () => {
  const wrongGroup = CI.replace("--group hygiene", "--group release");
  assert.ok((await verifyCiParity(wrongGroup, { groups: GROUPS })).some((finding) => finding.includes("invokes group release")));

  const disabledJob = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: false\n");
  assert.ok((await verifyCiParity(disabledJob, { groups: GROUPS })).some((finding) => finding.includes("job daemon is conditional")));

  const numericIf = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: 0\n");
  assert.ok((await verifyCiParity(numericIf, { groups: GROUPS })).some((finding) => finding.includes("job daemon is conditional")));

  const upperFalse = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: FALSE\n");
  assert.ok((await verifyCiParity(upperFalse, { groups: GROUPS })).some((finding) => finding.includes("job daemon is conditional")));

  const disabledStep = CI.replace(
    "      - uses: actions/checkout@v4\n",
    "      - uses: actions/checkout@v4\n        if: ${{ false }}\n",
  );
  assert.ok((await verifyCiParity(disabledStep, { groups: GROUPS })).some((finding) => finding.includes("is conditional")));

  const failureGatedCheckout = CI.replace(
    "      - uses: actions/checkout@v4\n",
    "      - uses: actions/checkout@v4\n        if: failure()\n",
  );
  assert.ok(
    (await verifyCiParity(failureGatedCheckout, { groups: GROUPS })).some((finding) => finding.includes("is conditional")),
  );

  const uploadAlwaysRuns = CI.replace("        if: failure()\n", "        if: ${{ success() }}\n");
  assert.ok(
    (await verifyCiParity(uploadAlwaysRuns, { groups: GROUPS })).some((finding) =>
      finding.includes("artifact upload must gate only on failure()"),
    ),
  );

  const uploadWithRun = CI.replace(
    "        uses: actions/upload-artifact@v4\n",
    "        uses: actions/upload-artifact@v4\n        run: echo restated\n",
  );
  assert.ok(
    (await verifyCiParity(uploadWithRun, { groups: GROUPS })).some((finding) =>
      finding.includes("artifact upload declares a run command"),
    ),
  );

  const jobContinueOnError = CI.replace("\n  hygiene:\n", "\n  hygiene:\n    continue-on-error: true\n");
  assert.ok(
    (await verifyCiParity(jobContinueOnError, { groups: GROUPS })).some((finding) =>
      finding.includes("job hygiene sets continue-on-error"),
    ),
  );

  const restated = CI.replace(
    "      - run: bun run .harness/check.ts --group daemon-windows\n",
    "      - run: bun run .harness/check.ts --group daemon-windows\n      - run: go test ./internal/proc\n",
  );
  assert.ok((await verifyCiParity(restated, { groups: GROUPS })).some((finding) => finding.includes("restates an individual command")));

  const stepContinueOnError = CI.replace(
    "      - run: bun run .harness/check.ts --group daemon-windows\n",
    "      - run: bun run .harness/check.ts --group daemon-windows\n        continue-on-error: '${{ TRUE }}'\n",
  );
  assert.ok(
    (await verifyCiParity(stepContinueOnError, { groups: GROUPS })).some((finding) =>
      finding.includes("sets continue-on-error"),
    ),
  );

  const missingInvocation = CI.replace("      - run: bun run .harness/check.ts --group hygiene\n", "");
  assert.ok(
    (await verifyCiParity(missingInvocation, { groups: GROUPS })).some((finding) =>
      finding.includes("job hygiene does not invoke"),
    ),
  );

  const missingJob = parse(CI) as CiWorkflow;
  delete missingJob.jobs.daemon;
  assert.ok(
    verifyParsedCi(missingJob, { groups: GROUPS }).some((finding) => finding.includes("missing job daemon")),
  );
});

test("a job restating a harness check through the allowed install step alone still fails", async () => {
  const workflow = parse(CI) as CiWorkflow;
  const contracts = workflow.jobs.contracts;
  assert.ok(contracts);
  contracts.steps.push({ run: "pnpm contracts:check" });
  assert.ok(
    verifyParsedCi(workflow, { groups: GROUPS }).some((finding) =>
      finding.includes("restates an individual command: pnpm contracts:check"),
    ),
  );
});
