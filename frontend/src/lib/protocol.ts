import * as v from "valibot";
import {
  ERROR_RETRY,
  PROTOCOL_VERSION,
  PROTOCOL_VERSION_HEADER,
  protocolValidators,
  type ErrorCode,
  type RetryDisposition,
} from "@symmetry/contracts/browser";

export { PROTOCOL_VERSION, PROTOCOL_VERSION_HEADER };
export type { ErrorCode, RetryDisposition };

/** The closed `HarnessKind` union compiled from `contracts/spec/primitives.tsp`. */
export type HarnessKind = v.InferOutput<(typeof protocolValidators)["harness-kind"]>;

/** Display label per contract HarnessKind; an unknown kind fails compilation instead of drifting. */
const HARNESS_LABEL: Record<HarnessKind, string> = {
  claude_code: "Claude Code",
  codex: "Codex",
  omp: "OMP",
  pi: "Pi",
  omo: "OMO",
  opencode: "OpenCode",
  dsh: "DSH",
  antigravity: "Antigravity",
  copilot: "Copilot",
};

const KNOWN_KINDS = new Set<string>(Object.keys(HARNESS_LABEL));

/** A label for any reported kind; historical or unknown values render verbatim. */
export function harnessLabel(kind: string | null | undefined): string {
  if (kind == null || kind === "") return "Agent";
  return KNOWN_KINDS.has(kind) ? HARNESS_LABEL[kind as HarnessKind] : kind;
}

const knownErrorCode = (value: unknown): value is ErrorCode => typeof value === "string" && Object.hasOwn(ERROR_RETRY, value);

/**
 * The server-owned retry disposition of a `{error, retry, detail?, context?}` wire error.
 * Returns `null` when the error is not part of the closed catalog, so callers never invent
 * a retry policy for an unknown code.
 */
export function retryDisposition(body: unknown): RetryDisposition | null {
  if (typeof body !== "object" || body === null || Array.isArray(body) || !("error" in body)) return null;
  const code = body.error;
  return knownErrorCode(code) ? ERROR_RETRY[code] : null;
}
