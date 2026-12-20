import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { GROUPS } from "../check.ts";
import {
  verifyCiParity,
  verifyFormalWorkflow,
  verifyParsedCi,
  verifyWorkflowActionPins,
  verifyWorkflowSet,
} from "../lib/ci-parity.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const CI = readFileSync(path.join(ROOT, ".github", "workflows", "ci.yml"), "utf8");
const FORMAL = readFileSync(path.join(ROOT, ".github", "workflows", "formal.yml"), "utf8");
const RELEASE = readFileSync(path.join(ROOT, ".github", "workflows", "release.yml"), "utf8");
const CHECKOUT_PIN = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1";
const UPLOAD_PIN = "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9";

interface CiJob {
  steps: Array<Record<string, unknown>>;
}

interface CiWorkflow {
  jobs: Record<string, CiJob>;
}

test("real ci.yml and formal.yml own every harness group exactly once and SHA-pin all actions", () => {
  assert.deepEqual(verifyCiParity(CI, { groups: GROUPS }), []);
  assert.deepEqual(verifyFormalWorkflow(FORMAL, { groups: GROUPS }), []);
  assert.deepEqual(
    verifyWorkflowSet(
      {
        "ci.yml": Bun.YAML.parse(CI),
        "formal.yml": Bun.YAML.parse(FORMAL),
        "release.yml": Bun.YAML.parse(RELEASE),
      },
      { groups: GROUPS },
    ),
    [],
  );
  assert.deepEqual(verifyWorkflowActionPins("release.yml", Bun.YAML.parse(RELEASE)), []);
  const workflow = Bun.YAML.parse(CI) as CiWorkflow;
  assert.deepEqual(
    Object.keys(workflow.jobs).sort(),
    Object.keys(GROUPS).filter((group) => group !== "formal").sort(),
  );
  const formalWorkflow = Bun.YAML.parse(FORMAL) as CiWorkflow;
  assert.deepEqual(Object.keys(formalWorkflow.jobs).sort(), ["formal"]);
  for (const [group, ids] of Object.entries(GROUPS)) {
    assert.ok(ids.length > 0, `group ${group} has no checks`);
  }
});

test("must-fail: ci-parity rejects a formal job added to ci.yml", () => {
  const withFormal = Bun.YAML.parse(CI) as CiWorkflow;
  const hygiene = withFormal.jobs.hygiene;
  assert.ok(hygiene);
  withFormal.jobs.formal = {
    steps: [
      { uses: CHECKOUT_PIN },
      { run: "bun run .harness/check.ts --group formal" },
    ],
  };
  const findings = verifyParsedCi(withFormal, { groups: GROUPS });
  assert.ok(findings.some((finding) => finding.includes("ci.yml job formal belongs in formal.yml")));
  const setFindings = verifyWorkflowSet(
    { "ci.yml": withFormal, "formal.yml": Bun.YAML.parse(FORMAL), "release.yml": Bun.YAML.parse(RELEASE) },
    { groups: GROUPS },
  );
  assert.ok(setFindings.some((finding) => finding.includes("ci.yml job formal belongs in formal.yml")));
});

test("must-fail: formal.yml must invoke the formal group and stay manual-only", () => {
  const missingInvocation = FORMAL.replace("      - run: bun run .harness/check.ts --group formal\n", "");
  assert.ok(
    verifyFormalWorkflow(missingInvocation, { groups: GROUPS }).some((finding) =>
      finding.includes("does not invoke bun run .harness/check.ts --group formal"),
    ),
  );
  const withPush = FORMAL.replace("  workflow_call:\n", "  workflow_call:\n  push:\n");
  assert.ok(
    verifyFormalWorkflow(withPush, { groups: GROUPS }).some((finding) => finding.includes("forbidden trigger push")),
  );
  const withPullRequest = FORMAL.replace("  workflow_call:\n", "  workflow_call:\n  pull_request:\n");
  assert.ok(
    verifyFormalWorkflow(withPullRequest, { groups: GROUPS }).some((finding) =>
      finding.includes("forbidden trigger pull_request"),
    ),
  );
  const restated = FORMAL.replace(
    "      - run: bun run .harness/check.ts --group formal\n",
    "      - run: bun run .harness/check.ts --group formal\n      - run: go test ./...\n",
  );
  assert.ok(
    verifyFormalWorkflow(restated, { groups: GROUPS }).some((finding) =>
      finding.includes("restates an individual command: go test ./..."),
    ),
  );
  const unpinnedJava = FORMAL.replace("actions/setup-java@d1374f8ac74474200d16ef8ecee22c7ae7a51880", "actions/setup-java@v6");
  assert.ok(
    verifyFormalWorkflow(unpinnedJava, { groups: GROUPS }).some((finding) =>
      finding.includes("uses unpinned action: actions/setup-java@v6"),
    ),
  );
  const continueOnError = FORMAL.replace("    timeout-minutes: 45\n", "    timeout-minutes: 45\n    continue-on-error: true\n");
  assert.ok(
    verifyFormalWorkflow(continueOnError, { groups: GROUPS }).some((finding) =>
      finding.includes("sets continue-on-error"),
    ),
  );
});

test("must-fail: ci-parity rejects release.yml whose publish or containers no longer needs the formal call", () => {
  const workflows = {
    "ci.yml": Bun.YAML.parse(CI),
    "formal.yml": Bun.YAML.parse(FORMAL),
    "release.yml": Bun.YAML.parse(RELEASE),
  };
  assert.deepEqual(verifyWorkflowSet(workflows, { groups: GROUPS }), []);
  const missingNeed = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { needs?: unknown }>;
  };
  const publish = missingNeed.jobs.publish;
  assert.ok(publish);
  publish.needs = ["binaries", "containers"];
  const needFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": missingNeed },
    { groups: GROUPS },
  );
  assert.ok(
    needFindings.some((finding) => finding.includes("publish job must need the formal workflow call")),
    `expected a missing formal need finding, got ${JSON.stringify(needFindings)}`,
  );
  const missingContainerNeed = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { needs?: unknown }>;
  };
  const containers = missingContainerNeed.jobs.containers;
  assert.ok(containers);
  containers.needs = [];
  const containerFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": missingContainerNeed },
    { groups: GROUPS },
  );
  assert.ok(
    containerFindings.some((finding) => finding.includes("containers job must need the formal workflow call")),
    `expected a missing formal need finding for containers, got ${JSON.stringify(containerFindings)}`,
  );
  const missingCall = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, unknown>;
  };
  delete missingCall.jobs.formal;
  const callFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": missingCall },
    { groups: GROUPS },
  );
  assert.ok(
    callFindings.some((finding) => finding.includes("must call ./.github/workflows/formal.yml through workflow_call")),
    `expected a missing formal workflow call finding, got ${JSON.stringify(callFindings)}`,
  );
  const bypassedPublish = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { if?: unknown }>;
  };
  assert.ok(bypassedPublish.jobs.publish);
  bypassedPublish.jobs.publish.if = "ALWAYS() && github.event_name == 'push' && github.ref_type == 'tag'";
  const bypassFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": bypassedPublish },
    { groups: GROUPS },
  );
  assert.ok(
    bypassFindings.some((finding) => finding.includes("publish job must not override implicit success()")),
    `expected a bypass-via-always() finding, got ${JSON.stringify(bypassFindings)}`,
  );
  const negatedSuccessPublish = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { if?: unknown }>;
  };
  assert.ok(negatedSuccessPublish.jobs.publish);
  negatedSuccessPublish.jobs.publish.if = "!success() || github.event_name == 'push'";
  const negatedFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": negatedSuccessPublish },
    { groups: GROUPS },
  );
  assert.ok(
    negatedFindings.some((finding) => finding.includes("publish job must not override implicit success()")),
    `expected a negated-success() finding, got ${JSON.stringify(negatedFindings)}`,
  );
  const conditionalContainers = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { if?: unknown }>;
  };
  assert.ok(conditionalContainers.jobs.containers);
  conditionalContainers.jobs.containers.if = "always()";
  const conditionalContainerFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": conditionalContainers },
    { groups: GROUPS },
  );
  assert.ok(
    conditionalContainerFindings.some((finding) => finding.includes("containers job must not set a job-level if")),
    `expected a conditional-containers finding, got ${JSON.stringify(conditionalContainerFindings)}`,
  );
  const extraImagePushJob = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { needs?: unknown; steps?: Array<Record<string, unknown>> }>;
  };
  extraImagePushJob.jobs.push_extra = {
    needs: [],
    steps: [{ uses: "docker/build-push-action@c3c9e263c25d99ce0380d002d59b67737d91b0dc" }],
  };
  const extraPushFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": extraImagePushJob },
    { groups: GROUPS },
  );
  assert.ok(
    extraPushFindings.some((finding) => finding.includes("push_extra job must need the formal workflow call")),
    `expected a missing formal need finding for extra image push job, got ${JSON.stringify(extraPushFindings)}`,
  );
  const extraShellPushJob = Bun.YAML.parse(RELEASE) as {
    jobs: Record<string, { needs?: unknown; steps?: Array<Record<string, unknown>> }>;
  };
  extraShellPushJob.jobs.push_shell = {
    needs: [],
    steps: [{ run: "docker image push ghcr.io/wxxb789/symmetry-control:latest" }],
  };
  const extraShellPushFindings = verifyWorkflowSet(
    { ...workflows, "release.yml": extraShellPushJob },
    { groups: GROUPS },
  );
  assert.ok(
    extraShellPushFindings.some((finding) => finding.includes("push_shell job must need the formal workflow call")),
    `expected a missing formal need finding for shell docker push job, got ${JSON.stringify(extraShellPushFindings)}`,
  );
});

test("mutations that weaken CI wiring or unpin actions fail the parity proof", () => {
  const wrongGroup = CI.replace("--group hygiene", "--group release");
  assert.ok(verifyCiParity(wrongGroup, { groups: GROUPS }).some((finding) => finding.includes("invokes group release")));

  const unpinnedCheckout = CI.replace(`${CHECKOUT_PIN} # v7.0.1`, "actions/checkout@v4");
  assert.ok(verifyCiParity(unpinnedCheckout, { groups: GROUPS }).some((finding) => finding.includes("uses unpinned action: actions/checkout@v4")));

  const unpinnedRelease = RELEASE.replace(`${CHECKOUT_PIN} # v7.0.1`, "actions/checkout@v4");
  assert.ok(
    verifyWorkflowActionPins("release.yml", Bun.YAML.parse(unpinnedRelease)).some((finding) =>
      finding.includes("uses unpinned action: actions/checkout@v4"),
    ),
  );

  const disabledJob = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: false\n");
  assert.ok(verifyCiParity(disabledJob, { groups: GROUPS }).some((finding) => finding.includes("job daemon is conditional")));

  const numericIf = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: 0\n");
  assert.ok(verifyCiParity(numericIf, { groups: GROUPS }).some((finding) => finding.includes("job daemon is conditional")));

  const upperFalse = CI.replace("\n  daemon:\n", "\n  daemon:\n    if: FALSE\n");
  assert.ok(verifyCiParity(upperFalse, { groups: GROUPS }).some((finding) => finding.includes("job daemon is conditional")));

  const disabledStep = CI.replace(
    `      - uses: ${CHECKOUT_PIN} # v7.0.1\n`,
    `      - uses: ${CHECKOUT_PIN} # v7.0.1\n        if: \${{ false }}\n`,
  );
  assert.ok(verifyCiParity(disabledStep, { groups: GROUPS }).some((finding) => finding.includes("is conditional")));

  const failureGatedCheckout = CI.replace(
    `      - uses: ${CHECKOUT_PIN} # v7.0.1\n`,
    `      - uses: ${CHECKOUT_PIN} # v7.0.1\n        if: failure()\n`,
  );
  assert.ok(verifyCiParity(failureGatedCheckout, { groups: GROUPS }).some((finding) => finding.includes("is conditional")));

  const uploadAlwaysRuns = CI.replace("        if: failure()\n", "        if: ${{ success() }}\n");
  assert.ok(
    verifyCiParity(uploadAlwaysRuns, { groups: GROUPS }).some((finding) =>
      finding.includes("artifact upload must gate only on failure()"),
    ),
  );

  const uploadWithRun = CI.replace(
    `        uses: ${UPLOAD_PIN} # v7.0.2\n`,
    `        uses: ${UPLOAD_PIN} # v7.0.2\n        run: echo restated\n`,
  );
  assert.ok(
    verifyCiParity(uploadWithRun, { groups: GROUPS }).some((finding) =>
      finding.includes("artifact upload declares a run command"),
    ),
  );

  const jobContinueOnError = CI.replace("\n  hygiene:\n", "\n  hygiene:\n    continue-on-error: true\n");
  assert.ok(
    verifyCiParity(jobContinueOnError, { groups: GROUPS }).some((finding) =>
      finding.includes("job hygiene sets continue-on-error"),
    ),
  );

  const restated = CI.replace(
    "      - run: bun run .harness/check.ts --group daemon-windows\n",
    "      - run: bun run .harness/check.ts --group daemon-windows\n      - run: go test ./internal/proc\n",
  );
  assert.ok(verifyCiParity(restated, { groups: GROUPS }).some((finding) => finding.includes("restates an individual command")));

  const stepContinueOnError = CI.replace(
    "      - run: bun run .harness/check.ts --group daemon-windows\n",
    "      - run: bun run .harness/check.ts --group daemon-windows\n        continue-on-error: '${{ TRUE }}'\n",
  );
  assert.ok(verifyCiParity(stepContinueOnError, { groups: GROUPS }).some((finding) => finding.includes("sets continue-on-error")));

  const missingInvocation = CI.replace("      - run: bun run .harness/check.ts --group hygiene\n", "");
  assert.ok(verifyCiParity(missingInvocation, { groups: GROUPS }).some((finding) => finding.includes("job hygiene does not invoke")));

  const missingJob = Bun.YAML.parse(CI) as CiWorkflow;
  delete missingJob.jobs.daemon;
  assert.ok(verifyParsedCi(missingJob, { groups: GROUPS }).some((finding) => finding.includes("missing job daemon")));
});

test("a job restating a harness check through the allowed install step alone still fails", () => {
  const workflow = Bun.YAML.parse(CI) as CiWorkflow;
  const contracts = workflow.jobs.contracts;
  assert.ok(contracts);
  contracts.steps.push({ run: "pnpm contracts:check" });
  assert.ok(
    verifyParsedCi(workflow, { groups: GROUPS }).some((finding) =>
      finding.includes("restates an individual command: pnpm contracts:check"),
    ),
  );
});
