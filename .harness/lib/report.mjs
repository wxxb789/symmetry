import { MissingToolError, TimeoutError } from "./process.mjs";

export const STATUSES = Object.freeze(["PASS", "FAIL", "SKIP", "BOUNDARY"]);
const MAX_FAILURE_LINES = 20;
const MAX_DETAIL_LINE = 500;

export function verdict(results, required = results.map((entry) => entry.id)) {
  const requiredIDs = new Set(required);
  const rewritten = results.map((entry) => {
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
  const ok =
    rewritten.length > 0 &&
    rewritten.every((entry) =>
      requiredIDs.has(entry.id)
        ? entry.status === "PASS"
        : entry.status === "PASS" || entry.status === "SKIP" || entry.status === "BOUNDARY",
    );
  return { results: rewritten, ok, partial };
}

export function normalizeOutcome(outcome) {
  if (typeof outcome === "string" && STATUSES.includes(outcome)) return { status: outcome, detail: "" };
  if (outcome && STATUSES.includes(outcome.status)) return { status: outcome.status, detail: String(outcome.detail ?? "") };
  return { status: "FAIL", detail: "check returned an invalid result" };
}

function classifyError(error) {
  if (error instanceof MissingToolError) return { status: "SKIP", detail: `missing ${error.command}` };
  if (error instanceof TimeoutError) return { status: "FAIL", detail: error.message };
  return { status: "FAIL", detail: error instanceof Error ? error.message : String(error) };
}

export async function executeChecks(checks, context, { required } = {}) {
  const results = [];
  for (const check of checks) {
    const startedAt = performance.now();
    let outcome;
    try {
      outcome = normalizeOutcome(await check.run(context));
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
  return verdict(results, required);
}

function seconds(ms) {
  return `${(ms / 1000).toFixed(1)}s`;
}

function boundedFailureLines(detail) {
  const lines = [];
  for (const raw of String(detail ?? "").split("\n")) {
    const line = raw.length <= MAX_DETAIL_LINE ? raw : `${raw.slice(0, MAX_DETAIL_LINE)}…`;
    lines.push(line);
  }
  if (lines.length <= MAX_FAILURE_LINES) return lines;
  const omitted = lines.length - MAX_FAILURE_LINES;
  return [...lines.slice(0, MAX_FAILURE_LINES), `… ${omitted} more line(s)`];
}

export function renderHuman({ title = "gate", results, ok, partial }) {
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
  if (results.length === 0) lines.push("", "no checks executed");
  const passed = results.filter((entry) => entry.status === "PASS").length;
  const failed = results.filter((entry) => entry.status === "FAIL").length;
  const skipped = results.filter((entry) => entry.status === "SKIP" || entry.status === "BOUNDARY").length;
  lines.push("", `${passed} passed, ${failed} failed, ${skipped} skipped`);
  const gate = !ok ? "GATE: FAIL" : partial.length > 0 ? `GATE: PASS (partial: ${partial.join(", ")})` : "GATE: PASS";
  lines.push(gate);
  return `${lines.join("\n")}\n`;
}

export function renderJSON({ results, ok, partial }) {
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

