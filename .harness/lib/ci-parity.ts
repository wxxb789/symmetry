import { isRecord } from "./shape.ts";

const HARNESS_INVOCATION = /^bun run \.harness\/check\.ts --group ([a-z0-9-]+)$/;
const PINNED_ACTION = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)*@[0-9a-f]{40}$/;
const ARTIFACT_UPLOAD_ACTION = /^actions\/upload-artifact@[0-9a-f]{40}$/;
const ARTIFACT_UPLOAD_CONDITION = "failure()";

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
  const groupNames = Object.keys(groups).sort();
  const jobNames = Object.keys(jobs).sort();
  for (const name of groupNames) {
    if (!jobNames.includes(name)) findings.push(`ci.yml is missing job ${name} for harness group ${name}`);
  }
  for (const name of jobNames) {
    if (!groupNames.includes(name)) findings.push(`ci.yml job ${name} has no harness group`);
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
