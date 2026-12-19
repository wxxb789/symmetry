import path from "node:path";
import process from "node:process";
import { isRecord } from "./shape.ts";

export const ITF_FORMAT_DESCRIPTION = "https://apalache-mc.org/docs/adr/015adr-trace.html";

export type HostPathReason =
  | "host_path_file_uri"
  | "host_path_drive_letter"
  | "host_path_backslash"
  | "host_path_absolute";

export interface CanonicalItf {
  text: string;
  document: Record<string, unknown>;
}

function collectStrings(node: unknown, out: string[]): string[] {
  if (typeof node === "string") {
    out.push(node);
  } else if (Array.isArray(node)) {
    for (const entry of node) collectStrings(entry, out);
  } else if (isRecord(node)) {
    for (const entry of Object.values(node)) collectStrings(entry, out);
  }
  return out;
}

function rawHostPathReasons(text: string): HostPathReason[] {
  const reasons: HostPathReason[] = [];
  if (/\bfile:\/\//i.test(text)) reasons.push("host_path_file_uri");
  if (/(?:^|[^A-Za-z])[A-Za-z]:[\\/]/.test(text)) reasons.push("host_path_drive_letter");
  if (text.includes("\\")) reasons.push("host_path_backslash");
  if (/(?:^|[\s"'(=])\/(?:home|Users|tmp|var|etc|opt|mnt|workspace|runner)\//.test(text)) {
    reasons.push("host_path_absolute");
  }
  return reasons;
}

/**
 * Detect host-specific paths in an ITF trace: a `file:` URI, a Windows drive letter, a
 * backslash separator, or an absolute path. Both parsed string values and the raw JSON text
 * are inspected so escaped separators cannot hide behind JSON encoding.
 */
export function detectHostPathReasons(text: string): HostPathReason[] {
  const reasons = new Set<HostPathReason>();
  let parsed: unknown;
  let parsedOk = false;
  try {
    parsed = JSON.parse(text);
    parsedOk = true;
  } catch {
    parsed = undefined;
  }
  if (parsedOk) {
    const strings = collectStrings(parsed, []);
    if (strings.some((value) => /^\s*file:/i.test(value) || /(?:^|[^A-Za-z0-9_])file:\/\//i.test(value))) {
      reasons.add("host_path_file_uri");
    }
    if (strings.some((value) => /(?:^|[^A-Za-z])[A-Za-z]:[\\/]/.test(value))) {
      reasons.add("host_path_drive_letter");
    }
    if (strings.some((value) => value.includes("\\"))) {
      reasons.add("host_path_backslash");
    }
    if (strings.some((value) => /^\/(?!\/)/.test(value))) {
      reasons.add("host_path_absolute");
    }
  } else {
    for (const reason of rawHostPathReasons(text)) reasons.add(reason);
  }
  // A raw backslash in JSON text also covers escaped separators that duplicate paths.
  if (text.includes("\\")) reasons.add("host_path_backslash");
  const order: HostPathReason[] = [
    "host_path_file_uri",
    "host_path_drive_letter",
    "host_path_backslash",
    "host_path_absolute",
  ];
  return order.filter((reason) => reasons.has(reason));
}

function findVolatileKeys(node: unknown, found: Set<string>): void {
  if (Array.isArray(node)) {
    for (const entry of node) findVolatileKeys(entry, found);
    return;
  }
  if (!isRecord(node)) return;
  for (const [key, value] of Object.entries(node)) {
    if (key === "timestamp" || key === "description") found.add(key);
    findVolatileKeys(value, found);
  }
}

/**
 * Volatile ITF metadata (`description`, `timestamp`) must never be checked in: the gate
 * regenerates traces and compares bytes.
 */
export function hasVolatileMetadata(text: string): boolean {
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return false;
  }
  const found = new Set<string>();
  findVolatileKeys(parsed, found);
  return found.size > 0;
}

function canonicalJson(value: unknown): string {
  const sorted = sortKeys(value);
  return `${JSON.stringify(sorted, null, 2)}\n`;
}

function sortKeys(value: unknown): unknown {
  if (Array.isArray(value)) return value.map((entry) => sortKeys(entry));
  if (!isRecord(value)) return value;
  const out: Record<string, unknown> = {};
  for (const key of Object.keys(value).sort()) out[key] = sortKeys(value[key]);
  return out;
}

function normalizeSourceRel(root: string, source: unknown, sourceRel: string): string {
  const expected = sourceRel.replace(/\\/g, "/").replace(/^\.\//, "");
  if (typeof source !== "string" || source.trim() === "") return expected;
  const cleaned = source.trim().replace(/^file:\/\//i, "").replace(/\\/g, "/");
  const normalized = path.isAbsolute(cleaned) || /^[A-Za-z]:\//.test(cleaned)
    ? cleaned
    : path.resolve(root.replace(/\\/g, "/"), cleaned).replace(/\\/g, "/");
  const comparable = process.platform === "win32" ? normalized.toLowerCase() : normalized;
  const expectedComparable = process.platform === "win32" ? expected.toLowerCase() : expected;
  if (comparable === expectedComparable || comparable.endsWith(`/${expectedComparable}`)) return expected;
  throw new Error(`invalid_itf: source ${sourceRel} does not match generated source ${cleaned}`);
}

/**
 * Normalize a Quint-generated ITF trace: metadata is reduced to format, format description,
 * status, and a repository-relative POSIX source path; keys are sorted and pretty-printed
 * deterministically. Volatile fields never survive into the checked-in trace.
 */
export function canonicalizeItf(rawText: string, root: string, sourceRel: string): CanonicalItf {
  let raw: unknown;
  try {
    raw = JSON.parse(rawText);
  } catch (error) {
    throw new Error(`invalid_itf: ${error instanceof Error ? error.message : String(error)}`);
  }
  if (!isRecord(raw)) throw new Error("invalid_itf: trace is not an object");
  const meta = raw["#meta"];
  if (!isRecord(meta)) throw new Error("invalid_itf: missing #meta object");
  if (!Array.isArray(raw.vars)) throw new Error("invalid_itf: missing vars array");
  if (!Array.isArray(raw.states)) throw new Error("invalid_itf: missing states array");
  const source = normalizeSourceRel(root, meta.source, sourceRel);
  const document: Record<string, unknown> = {
    "#meta": {
      format: typeof meta.format === "string" ? meta.format : "ITF",
      "format-description":
        typeof meta["format-description"] === "string" ? meta["format-description"] : ITF_FORMAT_DESCRIPTION,
      source,
      status: typeof meta.status === "string" ? meta.status : "observed",
    },
    vars: raw.vars,
    states: raw.states,
  };
  const text = canonicalJson(document);
  if (detectHostPathReasons(text).length > 0) throw new Error("invalid_itf: canonical trace contains a host path");
  return { text, document };
}

export function parseItfDocument(text: string): Record<string, unknown> {
  const parsed: unknown = JSON.parse(text);
  if (!isRecord(parsed)) throw new Error("invalid_itf: trace is not an object");
  return parsed;
}

export function firstStateWithCode(document: Record<string, unknown>, code: string): number {
  const states = document.states;
  if (!Array.isArray(states)) return -1;
  for (let index = 1; index < states.length; index += 1) {
    const state = states[index];
    if (isRecord(state) && state.lastCode === code) return index;
  }
  return -1;
}

