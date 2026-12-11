import { isRecord } from "./shape.ts";

const HARNESS_INVOCATION = /^bun run \.harness\/check\.ts --group ([a-z0-9-]+)$/;

export const ALLOWED_CI_RUN_COMMANDS = Object.freeze(["pnpm install --frozen-lockfile"]);

interface CiParityOptions {
  groups: Record<string, readonly string[]>;
  allowedRunCommands?: readonly string[];
}

export async function verifyCiParity(
  source: string,
  { groups, allowedRunCommands = ALLOWED_CI_RUN_COMMANDS }: CiParityOptions,
): Promise<string[]> {
  // Dynamic import keeps yaml optional for groups that run without node_modules.
  const { loadYamlParser } = await import("./yaml.ts");
  const parse = await loadYamlParser();
  return verifyParsedCi(parse(source), { groups, allowedRunCommands });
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
      if (stepValue.if !== undefined) findings.push(`${label} is conditional (if: ${JSON.stringify(stepValue.if)})`);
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
