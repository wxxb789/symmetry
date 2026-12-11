const HARNESS_INVOCATION = /^node\s+\.harness\/check\.mjs\s+--group\s+([a-z0-9-]+)$/;

export const ALLOWED_CI_RUN_COMMANDS = Object.freeze(["pnpm install --frozen-lockfile"]);

export async function verifyCiParity(source, { groups, allowedRunCommands = ALLOWED_CI_RUN_COMMANDS } = {}) {
  const { loadYamlParser } = await import("./yaml.mjs");
  const parse = await loadYamlParser();
  return verifyParsedCi(parse(source), { groups, allowedRunCommands });
}

export function verifyParsedCi(workflow, { groups, allowedRunCommands = ALLOWED_CI_RUN_COMMANDS } = {}) {
  const findings = [];
  if (!workflow || typeof workflow !== "object" || Array.isArray(workflow)) {
    return ["ci.yml is not a YAML mapping"];
  }
  const jobs = workflow.jobs;
  if (!jobs || typeof jobs !== "object" || Array.isArray(jobs)) return ["ci.yml declares no jobs"];
  const groupNames = Object.keys(groups).sort();
  const jobNames = Object.keys(jobs).sort();
  for (const name of groupNames) {
    if (!jobNames.includes(name)) findings.push(`ci.yml is missing job ${name} for harness group ${name}`);
  }
  for (const name of jobNames) {
    if (!groupNames.includes(name)) findings.push(`ci.yml job ${name} has no harness group`);
  }
  const allowed = new Set(allowedRunCommands);
  for (const [jobName, job] of Object.entries(jobs)) {
    if (!job || typeof job !== "object" || Array.isArray(job)) {
      findings.push(`ci.yml job ${jobName} is not a mapping`);
      continue;
    }
    if (job.if !== undefined) findings.push(`ci.yml job ${jobName} is conditional (if: ${JSON.stringify(job.if)})`);
    if (job["continue-on-error"] !== undefined) findings.push(`ci.yml job ${jobName} sets continue-on-error`);
    const steps = Array.isArray(job.steps) ? job.steps : [];
    if (steps.length === 0) findings.push(`ci.yml job ${jobName} declares no steps`);
    let invocations = 0;
    steps.forEach((step, index) => {
      const label = `ci.yml ${jobName}/step ${index + 1}`;
      if (!step || typeof step !== "object" || Array.isArray(step)) {
        findings.push(`${label} is not a mapping`);
        return;
      }
      if (step.if !== undefined) findings.push(`${label} is conditional (if: ${JSON.stringify(step.if)})`);
      if (step["continue-on-error"] !== undefined) findings.push(`${label} sets continue-on-error`);
      if (typeof step.run !== "string") return;
      const command = step.run.trim();
      const match = HARNESS_INVOCATION.exec(command);
      if (match) {
        invocations += 1;
        if (match[1] !== jobName) findings.push(`${label} invokes group ${match[1]} but the job is ${jobName}`);
        return;
      }
      if (allowed.has(command)) return;
      findings.push(`${label} restates an individual command: ${command.split("\n")[0]}`);
    });
    if (invocations === 0) findings.push(`ci.yml job ${jobName} does not invoke node .harness/check.mjs --group ${jobName}`);
    if (invocations > 1) findings.push(`ci.yml job ${jobName} invokes the harness ${invocations} times`);
  }
  return findings;
}
