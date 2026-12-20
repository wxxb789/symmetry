import { isRecord } from "./shape.ts";

const HARNESS_INVOCATION = /^bun run \.harness\/check\.ts --group ([a-z0-9-]+)$/;
const PINNED_ACTION = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)*@[0-9a-f]{40}$/;
const ARTIFACT_UPLOAD_ACTION = /^actions\/upload-artifact@[0-9a-f]{40}$/;
const ARTIFACT_UPLOAD_CONDITION = "failure()";

export const FORMAL_WORKFLOW = "formal.yml";
export const FORMAL_GROUP = "formal";
export const RELEASE_WORKFLOW = "release.yml";
export const FORMAL_WORKFLOW_CALL = "./.github/workflows/formal.yml";

export const ALLOWED_CI_RUN_COMMANDS = Object.freeze([
  "pnpm install --frozen-lockfile",
  "bun run .github/scripts/install-gitleaks.ts",
]);

interface CiParityOptions {
  groups: Record<string, readonly string[]>;
  allowedRunCommands?: readonly string[];
}

export function verifyWorkflowActionPins(workflowName: string, workflow: unknown): string[] {
  const findings: string[] = [];
  if (!isRecord(workflow) || !isRecord(workflow.jobs)) return findings;
  for (const [jobName, jobValue] of Object.entries(workflow.jobs)) {
    if (!isRecord(jobValue) || !Array.isArray(jobValue.steps)) continue;
    jobValue.steps.forEach((stepValue, index) => {
      if (!isRecord(stepValue) || typeof stepValue.uses !== "string") return;
      const uses = stepValue.uses.trim();
      if (uses.startsWith("./") || uses.startsWith("docker://")) return;
      if (!PINNED_ACTION.test(uses)) {
        findings.push(`${workflowName} ${jobName}/step ${index + 1} uses unpinned action: ${uses}`);
      }
    });
  }
  return findings;
}

export function verifyNoContinueOnError(workflowName: string, workflow: unknown): string[] {
  const findings: string[] = [];
  if (!isRecord(workflow) || !isRecord(workflow.jobs)) return findings;
  for (const [jobName, jobValue] of Object.entries(workflow.jobs)) {
    if (!isRecord(jobValue)) continue;
    if (jobValue["continue-on-error"] !== undefined) {
      findings.push(`${workflowName} job ${jobName} sets continue-on-error`);
    }
    const steps = Array.isArray(jobValue.steps) ? jobValue.steps : [];
    steps.forEach((stepValue, index) => {
      if (isRecord(stepValue) && stepValue["continue-on-error"] !== undefined) {
        findings.push(`${workflowName} ${jobName}/step ${index + 1} sets continue-on-error`);
      }
    });
  }
  return findings;
}

export function verifyCiParity(
  source: string,
  { groups, allowedRunCommands = ALLOWED_CI_RUN_COMMANDS }: CiParityOptions,
): string[] {
  return verifyParsedCi(Bun.YAML.parse(source), { groups, allowedRunCommands });
}

export function verifyParsedCi(
  workflow: unknown,
  { groups, allowedRunCommands = ALLOWED_CI_RUN_COMMANDS }: CiParityOptions,
): string[] {
  const findings: string[] = [];
  if (!isRecord(workflow)) {
    return ["ci.yml is not a YAML mapping"];
  }
  const jobs = workflow.jobs;
  if (!isRecord(jobs)) return ["ci.yml declares no jobs"];
  const formalOwned = Object.hasOwn(groups, FORMAL_GROUP);
  const groupNames = Object.keys(groups).filter((name) => !(formalOwned && name === FORMAL_GROUP)).sort();
  const jobNames = Object.keys(jobs).sort();
  for (const name of groupNames) {
    if (!jobNames.includes(name)) findings.push(`ci.yml is missing job ${name} for harness group ${name}`);
  }
  for (const name of jobNames) {
    if (formalOwned && name === FORMAL_GROUP) findings.push(`ci.yml job ${name} belongs in ${FORMAL_WORKFLOW}`);
    else if (!groupNames.includes(name)) findings.push(`ci.yml job ${name} has no harness group`);
  }
  const allowed = new Set(allowedRunCommands);
  for (const [jobName, jobValue] of Object.entries(jobs)) {
    if (!isRecord(jobValue)) {
      findings.push(`ci.yml job ${jobName} is not a mapping`);
      continue;
    }
    if (jobValue.if !== undefined) findings.push(`ci.yml job ${jobName} is conditional (if: ${JSON.stringify(jobValue.if)})`);
    if (jobValue["continue-on-error"] !== undefined) findings.push(`ci.yml job ${jobName} sets continue-on-error`);
    const steps = Array.isArray(jobValue.steps) ? jobValue.steps : [];
    if (steps.length === 0) findings.push(`ci.yml job ${jobName} declares no steps`);
    let invocations = 0;
    steps.forEach((stepValue, index) => {
      const label = `ci.yml ${jobName}/step ${index + 1}`;
      if (!isRecord(stepValue)) {
        findings.push(`${label} is not a mapping`);
        return;
      }
      const uses = typeof stepValue.uses === "string" ? stepValue.uses.trim() : "";
      if (uses && !uses.startsWith("./") && !uses.startsWith("docker://") && !PINNED_ACTION.test(uses)) {
        findings.push(`${label} uses unpinned action: ${uses}`);
      }
      if (uses.toLowerCase().includes("setup-java")) findings.push(`${label} installs Java in ci.yml`);
      // Uploading failure artifacts is the one permitted `if:`: it declares no run command and
      // therefore cannot restate or weaken a harness check, but it must stay failure-only.
      const artifactUpload = ARTIFACT_UPLOAD_ACTION.test(uses);
      if (stepValue.if !== undefined) {
        if (!artifactUpload) findings.push(`${label} is conditional (if: ${JSON.stringify(stepValue.if)})`);
        else if (stepValue.if !== ARTIFACT_UPLOAD_CONDITION) {
          findings.push(`${label} artifact upload must gate only on ${ARTIFACT_UPLOAD_CONDITION} (if: ${JSON.stringify(stepValue.if)})`);
        }
      }
      if (artifactUpload && stepValue.run !== undefined) {
        findings.push(`${label} artifact upload declares a run command`);
      }
      if (stepValue["continue-on-error"] !== undefined) findings.push(`${label} sets continue-on-error`);
      if (typeof stepValue.run !== "string") return;
      const command = stepValue.run.trim();
      if (/\b(?:quint|formal)\b/i.test(command)) findings.push(`${label} references Quint or the formal gate in ci.yml`);
      const match = HARNESS_INVOCATION.exec(command);
      if (match) {
        invocations += 1;
        if (match[1] !== jobName) findings.push(`${label} invokes group ${match[1]} but the job is ${jobName}`);
        return;
      }
      if (allowed.has(command)) return;
      findings.push(`${label} restates an individual command: ${command.split("\n")[0]}`);
    });
    if (invocations === 0) findings.push(`ci.yml job ${jobName} does not invoke bun run .harness/check.ts --group ${jobName}`);
    if (invocations > 1) findings.push(`ci.yml job ${jobName} invokes the harness ${invocations} times`);
  }
  return findings;
}

export function verifyFormalWorkflow(source: string, { groups }: { groups: Record<string, readonly string[]> }): string[] {
  return verifyParsedFormalWorkflow(Bun.YAML.parse(source), { groups });
}

export function verifyParsedFormalWorkflow(workflow: unknown, { groups }: { groups: Record<string, readonly string[]> }): string[] {
  const findings: string[] = [];
  if (!isRecord(workflow)) return [`${FORMAL_WORKFLOW} is not a YAML mapping`];
  if (!Object.hasOwn(groups, FORMAL_GROUP)) findings.push(`workspace declares no ${FORMAL_GROUP} harness group`);
  const triggers = workflow.on;
  if (!isRecord(triggers)) {
    findings.push(`${FORMAL_WORKFLOW} must declare on:`);
  } else {
    const names = Object.keys(triggers).sort();
    for (const name of names) {
      if (name !== "workflow_dispatch" && name !== "workflow_call") {
        findings.push(`${FORMAL_WORKFLOW} has forbidden trigger ${name}`);
      }
    }
    if (!names.includes("workflow_dispatch")) findings.push(`${FORMAL_WORKFLOW} is missing workflow_dispatch`);
    if (!names.includes("workflow_call")) findings.push(`${FORMAL_WORKFLOW} is missing workflow_call`);
  }
  const permissions = workflow.permissions;
  if (!isRecord(permissions) || permissions.contents !== "read" || Object.keys(permissions).join(",") !== "contents") {
    findings.push(`${FORMAL_WORKFLOW} top-level permissions must be contents: read only`);
  }
  const jobs = workflow.jobs;
  if (!isRecord(jobs)) return [...findings, `${FORMAL_WORKFLOW} declares no jobs`];
  const jobNames = Object.keys(jobs).sort();
  if (jobNames.length !== 1 || jobNames[0] !== FORMAL_GROUP) {
    findings.push(`${FORMAL_WORKFLOW} jobs must be exactly ${FORMAL_GROUP}, found ${jobNames.join(",") || "none"}`);
  }
  const job = jobs[FORMAL_GROUP];
  if (!isRecord(job)) return [...findings, `${FORMAL_WORKFLOW} job ${FORMAL_GROUP} is missing or not a mapping`];
  if (job.if !== undefined) findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} is conditional`);
  if (job["continue-on-error"] !== undefined) findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} sets continue-on-error`);
  const timeout = job["timeout-minutes"];
  if (typeof timeout !== "number" || !Number.isFinite(timeout) || timeout <= 0) {
    findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} must declare a positive timeout-minutes`);
  }
  const steps = Array.isArray(job.steps) ? job.steps : [];
  if (steps.length === 0) findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} declares no steps`);
  let invocations = 0;
  let installIndex = -1;
  let invocationIndex = -1;
  let setupJavaCount = 0;
  const requiredActions = ["actions/checkout", "pnpm/action-setup", "actions/setup-node", "oven-sh/setup-bun", "actions/setup-java"];
  const seenActions = new Set<string>();
  steps.forEach((stepValue, index) => {
    const label = `${FORMAL_WORKFLOW} ${FORMAL_GROUP}/step ${index + 1}`;
    if (!isRecord(stepValue)) {
      findings.push(`${label} is not a mapping`);
      return;
    }
    if (stepValue.if !== undefined) findings.push(`${label} is conditional`);
    if (stepValue["continue-on-error"] !== undefined) findings.push(`${label} sets continue-on-error`);
    const uses = typeof stepValue.uses === "string" ? stepValue.uses.trim() : "";
    if (uses) {
      if (uses.startsWith("docker://") || (!uses.startsWith("./") && !PINNED_ACTION.test(uses))) {
        findings.push(`${label} uses unpinned action: ${uses}`);
      }
      const action = uses.split("@")[0] ?? "";
      if (requiredActions.includes(action)) seenActions.add(action);
      if (action === "actions/setup-java") {
        setupJavaCount += 1;
        const withBlock = isRecord(stepValue.with) ? stepValue.with : {};
        if (String(withBlock.distribution ?? "").toLowerCase() !== "temurin") {
          findings.push(`${label} setup-java must use distribution temurin`);
        }
        if (String(withBlock["java-version"] ?? "") !== "25") {
          findings.push(`${label} setup-java must use java-version 25`);
        }
      }
    }
    if (typeof stepValue.run !== "string") return;
    const command = stepValue.run.trim();
    const match = HARNESS_INVOCATION.exec(command);
    if (match) {
      invocations += 1;
      invocationIndex = index;
      if (match[1] !== FORMAL_GROUP) findings.push(`${label} invokes group ${match[1]} but the job is ${FORMAL_GROUP}`);
      return;
    }
    if (command === "pnpm install --frozen-lockfile") {
      installIndex = index;
      return;
    }
    findings.push(`${label} restates an individual command: ${command.split("\n")[0]}`);
  });
  if (invocations === 0) findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} does not invoke bun run .harness/check.ts --group ${FORMAL_GROUP}`);
  if (invocations > 1) findings.push(`${FORMAL_WORKFLOW} job ${FORMAL_GROUP} invokes the harness ${invocations} times`);
  if (installIndex < 0) findings.push(`${FORMAL_WORKFLOW} never runs pnpm install --frozen-lockfile`);
  if (installIndex >= 0 && invocationIndex >= 0 && installIndex > invocationIndex) {
    findings.push(`${FORMAL_WORKFLOW} must install dependencies before running the formal gate`);
  }
  if (setupJavaCount !== 1) findings.push(`${FORMAL_WORKFLOW} must use actions/setup-java exactly once`);
  for (const action of requiredActions) {
    if (!seenActions.has(action)) findings.push(`${FORMAL_WORKFLOW} is missing ${action}`);
  }
  return findings;
}

export function verifyWorkflowSet(
  workflows: Record<string, unknown>,
  { groups }: { groups: Record<string, readonly string[]> },
): string[] {
  const findings: string[] = [];
  const entries = Object.entries(workflows).sort(([a], [b]) => a.localeCompare(b));
  if (!workflows["ci.yml"]) findings.push("missing ci.yml workflow");
  else findings.push(...verifyParsedCi(workflows["ci.yml"], { groups }));
  if (!workflows[FORMAL_WORKFLOW]) findings.push(`missing ${FORMAL_WORKFLOW} workflow`);
  else findings.push(...verifyParsedFormalWorkflow(workflows[FORMAL_WORKFLOW], { groups }));
  for (const [name, workflow] of entries) {
    if (name === "ci.yml" || name === FORMAL_WORKFLOW) continue;
    findings.push(...verifyWorkflowActionPins(name, workflow));
    findings.push(...verifyNoContinueOnError(name, workflow));
    if (name === RELEASE_WORKFLOW) findings.push(...verifyParsedReleaseFormalGate(workflow));
    if (!isRecord(workflow) || !isRecord(workflow.jobs)) continue;
    for (const [jobName, jobValue] of Object.entries(workflow.jobs)) {
      if (!isRecord(jobValue) || !Array.isArray(jobValue.steps)) continue;
      jobValue.steps.forEach((stepValue, index) => {
        if (!isRecord(stepValue) || typeof stepValue.run !== "string") return;
        const commands = stepValue.run.split("\n").map((line) => line.trim());
        for (const command of commands) {
          if (HARNESS_INVOCATION.test(command)) {
            findings.push(`${name} ${jobName}/step ${index + 1} invokes a harness group outside ci.yml/${FORMAL_WORKFLOW}`);
          }
        }
      });
    }
  }
  return findings;
}

export function verifyParsedReleaseFormalGate(workflow: unknown): string[] {
  const findings: string[] = [];
  if (!isRecord(workflow)) return [`${RELEASE_WORKFLOW} is not a YAML mapping`];
  const jobs = workflow.jobs;
  if (!isRecord(jobs)) return [`${RELEASE_WORKFLOW} declares no jobs`];
  const formalCallJobs: string[] = [];
  for (const [jobName, jobValue] of Object.entries(jobs)) {
    if (!isRecord(jobValue)) continue;
    const uses = typeof jobValue.uses === "string" ? jobValue.uses.trim() : "";
    if (uses !== FORMAL_WORKFLOW_CALL) continue;
    if (jobValue.if !== undefined) {
      findings.push(`${RELEASE_WORKFLOW} job ${jobName} is conditional`);
      continue;
    }
    formalCallJobs.push(jobName);
  }
  if (formalCallJobs.length === 0) {
    findings.push(`${RELEASE_WORKFLOW} must call ${FORMAL_WORKFLOW_CALL} through workflow_call`);
    return findings;
  }
  const imagePushJobs: string[] = [];
  for (const [jobName, jobValue] of Object.entries(jobs)) {
    if (!isRecord(jobValue) || !Array.isArray(jobValue.steps)) continue;
    const pushesImage = jobValue.steps.some(
      (step) =>
        isRecord(step) &&
        ((typeof step.uses === "string" && step.uses.startsWith("docker/build-push-action")) ||
          (typeof step.run === "string" && /\bdocker\s+(?:image\s+)?push\b/.test(step.run))),
    );
    if (pushesImage) imagePushJobs.push(jobName);
  }
  const dependents = Array.from(new Set(["publish", "containers", ...imagePushJobs]));
  for (const dependent of dependents) {
    const job = jobs[dependent];
    if (!isRecord(job)) {
      findings.push(`${RELEASE_WORKFLOW} declares no ${dependent} job`);
      continue;
    }
    const rawNeeds = job.needs;
    const needs =
      typeof rawNeeds === "string"
        ? [rawNeeds]
        : Array.isArray(rawNeeds)
          ? rawNeeds.filter((entry): entry is string => typeof entry === "string")
          : [];
    if (!formalCallJobs.some((jobName) => needs.includes(jobName))) {
      findings.push(
        `${RELEASE_WORKFLOW} ${dependent} job must need the formal workflow call (${formalCallJobs.join(", ")})`,
      );
    }
    if (typeof job.if === "string" && /\b(?:always|failure|cancelled|success)\s*\(/i.test(job.if)) {
      findings.push(
        `${RELEASE_WORKFLOW} ${dependent} job must not override implicit success() via status function in if: ${job.if}`,
      );
    }
    if ((dependent === "containers" || imagePushJobs.includes(dependent)) && job.if !== undefined) {
      findings.push(`${RELEASE_WORKFLOW} ${dependent} job must not set a job-level if condition`);
    }
  }
  return findings;
}
