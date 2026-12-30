import { dockerProblem } from "./docker.ts";
import { MissingToolError, TimeoutError } from "./process.ts";
import { STATUSES } from "./types.ts";
import type { Check, CheckOutcome, CheckRecord, HarnessContext, Status, Verdict } from "./types.ts";

const MAX_FAILURE_CHARS = 10_000;
const MAX_DETAIL_LINE = 500;

function isStatus(value: unknown): value is Status {
  return typeof value === "string" && (STATUSES as readonly string[]).includes(value);
}

export function verdict(results: CheckRecord[], required: readonly string[] = results.map((entry) => entry.id)): Verdict {
  const requiredIDs = new Set(required);
  const rewritten = results.map((entry): CheckRecord => {
    const isRequired = requiredIDs.has(entry.id);
    if (isRequired && entry.status !== "PASS") {
      return {
        ...entry,
        status: "FAIL",
        detail: entry.detail ? `${entry.detail} [required check reported ${entry.status}]` : `required check reported ${entry.status}`,
      };
    }
    return { ...entry, detail: entry.detail ?? "" };
  });
  const partial = rewritten.filter((entry) => !requiredIDs.has(entry.id) && entry.status !== "PASS").map((entry) => entry.id);
  const executed = rewritten.filter((entry) => entry.status === "PASS" || entry.status === "FAIL").length;
  const ok =
    executed > 0 &&
    rewritten.every((entry) =>
      requiredIDs.has(entry.id)
        ? entry.status === "PASS"
        : entry.status === "PASS" || entry.status === "SKIP" || entry.status === "BOUNDARY",
    );
  return { results: rewritten, ok, partial };
}

export function normalizeOutcome(outcome: unknown): CheckOutcome {
  if (isStatus(outcome)) return { status: outcome, detail: "" };
  if (typeof outcome === "object" && outcome !== null) {
    const candidate = outcome as { status?: unknown; detail?: unknown };
    if (isStatus(candidate.status)) return { status: candidate.status, detail: String(candidate.detail ?? "") };
  }
  return { status: "FAIL", detail: "check returned an invalid result" };
}

function classifyError(error: unknown): CheckOutcome {
  if (error instanceof MissingToolError) return { status: "SKIP", detail: `${error.command} not installed` };
  if (error instanceof TimeoutError) return { status: "FAIL", detail: error.message };
  return { status: "FAIL", detail: error instanceof Error ? error.message : String(error) };
}

export async function executeChecks(
  checks: readonly Check[],
  context: HarnessContext,
  { required }: { required?: readonly string[] } = {},
): Promise<Verdict> {
  const ci = context.env.CI === "true" || context.env.CI === "1";
  const requiredIDs =
    required ?? checks.filter((check) => !check.optional || (ci && check.optional === "local")).map((check) => check.id);
  const results: CheckRecord[] = [];
  for (const check of checks) {
    const startedAt = performance.now();
    let outcome: CheckOutcome;
    try {
      const problem = check.requires === "docker" ? await dockerProblem(context) : null;
      outcome = problem ? { status: "SKIP", detail: problem } : normalizeOutcome(await check.run(context));
    } catch (error) {
      outcome = classifyError(error);
    }
    results.push({
      id: check.id,
      title: check.title,
      status: outcome.status,
      detail: outcome.detail ?? "",
      ms: performance.now() - startedAt,
    });
  }
  return verdict(results, requiredIDs);
}

function seconds(ms: number): string {
  return `${(ms / 1000).toFixed(1)}s`;
}

function boundedFailureLines(detail: string): string[] {
  const half = MAX_FAILURE_CHARS / 2;
  const excerpt = detail.length <= MAX_FAILURE_CHARS
    ? detail
    : `${detail.slice(0, half)}\n…\n${detail.slice(-half)}`;
  return excerpt.split("\n").map((line) => line.length <= MAX_DETAIL_LINE ? line : `${line.slice(0, MAX_DETAIL_LINE)}…`);
}

export function renderHuman({ title = "gate", results, ok, partial }: { title?: string } & Verdict): string {
  const lines = [`== ${title}`];
  for (const entry of results) {
    const detail = entry.detail ? ` (${String(entry.detail).split("\n")[0]})` : "";
    lines.push(`${entry.status.padEnd(4)} ${entry.title}${detail} [${seconds(entry.ms)}]`);
    if (entry.status !== "PASS" && entry.detail) {
      for (const line of boundedFailureLines(entry.detail)) lines.push(`  ${line}`);
    }
  }
  if (partial.length > 0) {
    lines.push("", `partial: ${partial.join(", ")}`);
  }
  const timed = [...results].sort((left, right) => right.ms - left.ms);
  if (timed.length > 0) {
    lines.push("", "Timing (slowest first):");
    for (const entry of timed) lines.push(`  ${seconds(entry.ms).padStart(5)}  ${entry.id}`);
  }
  const passed = results.filter((entry) => entry.status === "PASS").length;
  const failed = results.filter((entry) => entry.status === "FAIL").length;
  const skipped = results.filter((entry) => entry.status === "SKIP" || entry.status === "BOUNDARY").length;
  if (passed + failed === 0) lines.push("", "no checks executed");
  lines.push("", `${passed} passed, ${failed} failed, ${skipped} skipped`);
  const gate = !ok ? "GATE: FAIL" : partial.length > 0 ? `GATE: PASS (partial: ${partial.join(", ")})` : "GATE: PASS";
  lines.push(gate);
  return `${lines.join("\n")}\n`;
}

export function renderJSON({ results, ok, partial }: Verdict): string {
  return JSON.stringify({
    schema_version: 1,
    ok,
    partial,
    checks: results.map((entry) => ({
      id: entry.id,
      status: entry.status,
      detail: entry.detail ?? "",
      ms: Number(entry.ms.toFixed(1)),
    })),
  });
}
