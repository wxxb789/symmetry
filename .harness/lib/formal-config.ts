import { existsSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { isRecord } from "./shape.ts";

export interface FormalToolchain {
  quintVersion: string;
  javaMajor: number;
  javaDistribution: string;
  apalacheVersion: string;
}

export interface FormalBounds {
  Instances: number;
  RunIds: number;
  MaxGeneration: number;
  LeaseTtl: number;
  TerminalGrace: number;
  MaxClock: number;
  MaxMailbox: number;
  TerminalIds: number;
  BodyStates: number;
  CredentialKinds: number;
  FenceFaults: number;
  Worktrees?: number;
  WriterRuns?: number;
  ReadonlyRuns?: number;
  SwitchIds?: number;
}

export interface MutantLimits {
  timeLimitSeconds: number;
  memoryLimitMb: number;
}

export interface MutantFallback {
  seed: number;
  maxSteps: number;
}

export interface MutantConfig {
  id: string;
  invariant: string;
  anchor: string;
  find: string;
  replace: string;
  limits: MutantLimits;
  fallback: MutantFallback;
}

export interface WitnessConfig {
  name: string;
  seed: number;
  maxSteps: number;
  code: string;
  trace: string;
}

export interface FormalConfig {
  toolchain: FormalToolchain;
  specsDir: string;
  configurations: FormalConfiguration[];
}

export interface FormalConfiguration {
  id: string;
  safetySpec: string;
  witnessSpec: string;
  witnessInit: string;
  witnessStep: string;
  bounds: FormalBounds;
  invariants: string[];
  witnesses: WitnessConfig[];
  mutants: MutantConfig[];
}

export interface FixtureWitness {
  name: string;
  seed: number;
  maxSteps: number;
  init: string;
  step: string;
}

export interface FixtureCase {
  id: string;
  kind: string;
  expectedReason: string;
  spec?: string;
  invariant?: string;
  invariants?: string[];
  requireQuintVerify?: boolean;
  anchor?: string;
  find?: string;
  replace?: string;
  limits?: MutantLimits;
  witness?: FixtureWitness;
  trace?: string;
}

export interface FixtureConfig {
  specsDir: string;
  cases: FixtureCase[];
}

function expectRecord(value: unknown, label: string): Record<string, unknown> {
  if (!isRecord(value)) throw new Error(`${label} must be an object`);
  return value;
}

function expectString(record: Record<string, unknown>, key: string, label: string): string {
  const value = record[key];
  if (typeof value !== "string" || value.length === 0) throw new Error(`${label}.${key} must be a non-empty string`);
  return value;
}

function expectNumber(record: Record<string, unknown>, key: string, label: string): number {
  const value = record[key];
  if (typeof value !== "number" || !Number.isInteger(value)) throw new Error(`${label}.${key} must be an integer`);
  return value;
}

function expectArray(record: Record<string, unknown>, key: string, label: string): unknown[] {
  const value = record[key];
  if (!Array.isArray(value)) throw new Error(`${label}.${key} must be an array`);
  return value;
}

function parseLimits(value: unknown, label: string): MutantLimits {
  const record = expectRecord(value, label);
  const timeLimitSeconds = expectNumber(record, "timeLimitSeconds", label);
  const memoryLimitMb = expectNumber(record, "memoryLimitMb", label);
  if (timeLimitSeconds <= 0) throw new Error(`${label}.timeLimitSeconds must be positive`);
  if (memoryLimitMb <= 0) throw new Error(`${label}.memoryLimitMb must be positive`);
  return {
    timeLimitSeconds,
    memoryLimitMb,
  };
}

function parseBounds(value: unknown, label: string): FormalBounds {
  const boundsRecord = expectRecord(value, label);
  const boundKeys: Array<keyof FormalBounds> = [
    "Instances",
    "RunIds",
    "MaxGeneration",
    "LeaseTtl",
    "TerminalGrace",
    "MaxClock",
    "MaxMailbox",
    "TerminalIds",
    "BodyStates",
    "CredentialKinds",
    "FenceFaults",
  ];
  const bounds = {} as FormalBounds;
  for (const key of boundKeys) bounds[key] = expectNumber(boundsRecord, key, label);
  const composedKeys = ["Worktrees", "WriterRuns", "ReadonlyRuns", "SwitchIds"] as const;
  const presentComposed = composedKeys.filter((key) => boundsRecord[key] !== undefined);
  if (presentComposed.length > 0 && presentComposed.length < composedKeys.length) {
    const missing = composedKeys.filter((key) => boundsRecord[key] === undefined);
    throw new Error(`${label} missing composed bounds: ${missing.join(", ")}`);
  }
  for (const key of ["Worktrees", "WriterRuns", "ReadonlyRuns", "SwitchIds"] as const) {
    if (boundsRecord[key] !== undefined) bounds[key] = expectNumber(boundsRecord, key, label);
  }
  return bounds;
}

function parseWitnesses(record: Record<string, unknown>, label: string): WitnessConfig[] {
  return expectArray(record, "witnesses", label).map((entry, index) => {
    const item = expectRecord(entry, `${label}.witnesses[${String(index)}]`);
    return {
      name: expectString(item, "name", "witness"),
      seed: expectNumber(item, "seed", "witness"),
      maxSteps: expectNumber(item, "maxSteps", "witness"),
      code: expectString(item, "code", "witness"),
      trace: expectString(item, "trace", "witness"),
    };
  });
}

function parseMutants(record: Record<string, unknown>, label: string): MutantConfig[] {
  return expectArray(record, "mutants", label).map((entry, index) => {
    const item = expectRecord(entry, `${label}.mutants[${String(index)}]`);
    const fallbackRecord = expectRecord(item.fallback, "mutant.fallback");
    const replace = item.replace;
    if (typeof replace !== "string") throw new Error("mutant.replace must be a string");
    return {
      id: expectString(item, "id", "mutant"),
      invariant: expectString(item, "invariant", "mutant"),
      anchor: expectString(item, "anchor", "mutant"),
      find: expectString(item, "find", "mutant"),
      replace,
      limits: parseLimits(item.limits, "mutant.limits"),
      fallback: {
        seed: expectNumber(fallbackRecord, "seed", "mutant.fallback"),
        maxSteps: expectNumber(fallbackRecord, "maxSteps", "mutant.fallback"),
      },
    };
  });
}

function parseConfiguration(record: Record<string, unknown>, defaultId: string): FormalConfiguration {
  const label = `formal config.${defaultId}`;
  const id = record.id === undefined ? defaultId : expectString(record, "id", label);
  const invariants = expectArray(record, "invariants", label).map((entry, index) => {
    if (typeof entry !== "string" || entry.length === 0) {
      throw new Error(`${label}.invariants[${String(index)}] must be a string`);
    }
    return entry;
  });
  return {
    id,
    safetySpec: expectString(record, "safetySpec", label),
    witnessSpec: expectString(record, "witnessSpec", label),
    witnessInit: expectString(record, "witnessInit", label),
    witnessStep: expectString(record, "witnessStep", label),
    bounds: parseBounds(record.bounds, `${label}.bounds`),
    invariants,
    witnesses: parseWitnesses(record, label),
    mutants: parseMutants(record, label),
  };
}

export function loadFormalConfig(root: string): FormalConfig {
  const raw: unknown = JSON.parse(readFileSync(path.join(root, "specs/quint/gate.json"), "utf8"));
  const record = expectRecord(raw, "formal config");
  const toolchain = expectRecord(record.toolchain, "formal config.toolchain");
  const configurations = Array.isArray(record.configs)
    ? expectArray(record, "configs", "formal config").map((entry, index) =>
        parseConfiguration(expectRecord(entry, `formal config.configs[${String(index)}]`), `config-${String(index)}`),
      )
    : [parseConfiguration(record, "default")];
  if (configurations.length === 0) throw new Error("formal config.configs must be non-empty");
  const ids = new Set<string>();
  const witnessNames = new Set<string>();
  const mutantIds = new Set<string>();
  const tracePaths = new Set<string>();
  for (const configuration of configurations) {
    if (ids.has(configuration.id)) throw new Error(`formal config.configs duplicate id ${configuration.id}`);
    ids.add(configuration.id);
    for (const witness of configuration.witnesses) {
      const scoped = `${configuration.id}:${witness.name}`;
      if (witnessNames.has(scoped)) throw new Error(`formal config duplicate witness ${scoped}`);
      witnessNames.add(scoped);
      if (tracePaths.has(witness.trace)) throw new Error(`formal config duplicate witness trace ${witness.trace}`);
      tracePaths.add(witness.trace);
    }
    for (const mutant of configuration.mutants) {
      const scoped = `${configuration.id}:${mutant.id}`;
      if (mutantIds.has(scoped)) throw new Error(`formal config duplicate mutant ${scoped}`);
      mutantIds.add(scoped);
    }
  }
  return {
    toolchain: {
      quintVersion: expectString(toolchain, "quintVersion", "toolchain"),
      javaMajor: expectNumber(toolchain, "javaMajor", "toolchain"),
      javaDistribution: expectString(toolchain, "javaDistribution", "toolchain"),
      apalacheVersion: expectString(toolchain, "apalacheVersion", "toolchain"),
    },
    specsDir: expectString(record, "specsDir", "formal config"),
    configurations,
  };
}

export function loadFixtureConfig(root: string): FixtureConfig {
  const raw: unknown = JSON.parse(readFileSync(path.join(root, "specs/quint-must-fail/gate.json"), "utf8"));
  const record = expectRecord(raw, "fixture config");
  const cases = expectArray(record, "cases", "fixture config").map((entry, index) => {
    const item = expectRecord(entry, `fixture config.cases[${String(index)}]`);
    const fixtureCase: FixtureCase = {
      id: expectString(item, "id", "fixture case"),
      kind: expectString(item, "kind", "fixture case"),
      expectedReason: expectString(item, "expectedReason", "fixture case"),
    };
    if (typeof item.spec === "string") fixtureCase.spec = item.spec;
    if (typeof item.invariant === "string") fixtureCase.invariant = item.invariant;
    if (typeof item.anchor === "string") fixtureCase.anchor = item.anchor;
    if (typeof item.find === "string") fixtureCase.find = item.find;
    if (typeof item.replace === "string") fixtureCase.replace = item.replace;
    if (typeof item.trace === "string") fixtureCase.trace = item.trace;
    if (Array.isArray(item.invariants)) {
      fixtureCase.invariants = item.invariants.filter((value): value is string => typeof value === "string");
    }
    if (typeof item.requireQuintVerify === "boolean") {
      fixtureCase.requireQuintVerify = item.requireQuintVerify;
    }
    if (isRecord(item.limits)) fixtureCase.limits = parseLimits(item.limits, "fixture limits");
    if (isRecord(item.witness)) {
      const witness = item.witness;
      fixtureCase.witness = {
        name: expectString(witness, "name", "fixture witness"),
        seed: expectNumber(witness, "seed", "fixture witness"),
        maxSteps: expectNumber(witness, "maxSteps", "fixture witness"),
        init: expectString(witness, "init", "fixture witness"),
        step: expectString(witness, "step", "fixture witness"),
      };
    }
    return fixtureCase;
  });
  return { specsDir: expectString(record, "specsDir", "fixture config"), cases };
}

export function listQuintSpecs(root: string, specsDirRel: string): string[] {
  const dir = path.join(root, specsDirRel);
  const specs: string[] = [];
  const walk = (current: string): void => {
    let entries;
    try {
      entries = readdirSync(current, { withFileTypes: true });
    } catch {
      return;
    }
    for (const entry of entries.sort((a, b) => a.name.localeCompare(b.name))) {
      const full = path.join(current, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.isFile() && entry.name.endsWith(".qnt")) {
        specs.push(path.relative(root, full).replace(/\\/g, "/"));
      }
    }
  };
  walk(dir);
  return specs.sort();
}

export function extractInvariants(specText: string): string[] {
  const names: string[] = [];
  for (const match of specText.matchAll(/^\s*invariant\s+([A-Za-z_][A-Za-z0-9_]*)\s*=/gm)) {
    const name = match[1];
    if (name !== undefined) names.push(name);
  }
  return names;
}

function parseStringSet(specText: string, name: string): string[] {
  const match = new RegExp(`pure val ${name}: Set\\[str\\] = Set\\(([^)]*)\\)`).exec(specText);
  if (!match || match[1] === undefined) return [];
  return [...match[1].matchAll(/"([^"]*)"/g)].map((m) => m[1] ?? "");
}

function parseIntSet(specText: string, name: string): number[] {
  const match = new RegExp(`pure val ${name}: Set\\[int\\] = Set\\(([^)]*)\\)`).exec(specText);
  if (!match || match[1] === undefined) return [];
  return [...match[1].matchAll(/-?\d+/g)].map((m) => Number(m[0]));
}

function parseIntConst(specText: string, name: string): number | null {
  const match = new RegExp(`pure val ${name}: int = (-?\\d+)`).exec(specText);
  return match && match[1] !== undefined ? Number(match[1]) : null;
}

export function auditBounds(specText: string, bounds: FormalBounds): string[] {
  const problems: string[] = [];
  const checkSetCount = (name: string, expected: number): void => {
    const actual = parseStringSet(specText, name).length;
    if (actual !== expected) problems.push(`bound_mismatch:${name}:${String(actual)}!=${String(expected)}`);
  };
  const checkInt = (name: string, expected: number): void => {
    const actual = parseIntConst(specText, name);
    if (actual !== expected) problems.push(`bound_mismatch:${name}:${String(actual)}!=${String(expected)}`);
  };
  checkSetCount("Instances", bounds.Instances);
  checkSetCount("RunIds", bounds.RunIds);
  checkSetCount("TerminalIds", bounds.TerminalIds);
  checkSetCount("BodyStates", bounds.BodyStates);
  checkSetCount("CredentialKinds", bounds.CredentialKinds);
  checkSetCount("FenceFaults", bounds.FenceFaults);
  checkInt("MaxGeneration", bounds.MaxGeneration);
  checkInt("LeaseTtl", bounds.LeaseTtl);
  checkInt("TerminalGrace", bounds.TerminalGrace);
  checkInt("MaxClock", bounds.MaxClock);
  checkInt("MaxMailbox", bounds.MaxMailbox);
  const maxEpoch = parseIntConst(specText, "MaxEpoch");
  if (maxEpoch === null) problems.push("bound_invalid:MaxEpoch");
  else if (maxEpoch < 1) problems.push("bound_too_small:MaxEpoch");
  if (bounds.Instances < 2) problems.push("bound_too_small:Instances");
  if (bounds.RunIds < 2) problems.push("bound_too_small:RunIds");
  if (bounds.MaxGeneration !== 2) problems.push("bound_mismatch:MaxGeneration_limit");
  if (bounds.LeaseTtl <= 0) problems.push("bound_invalid:LeaseTtl");
  if (bounds.TerminalGrace !== 8) problems.push("bound_mismatch:TerminalGrace_limit");
  if (bounds.MaxMailbox < 2) problems.push("bound_too_small:MaxMailbox");
  const clockTicks = parseIntSet(specText, "ClockTicks");
  const retryAdmit = bounds.LeaseTtl + 1;
  const baseDeadline = bounds.LeaseTtl + bounds.TerminalGrace;
  const retryExpiry = retryAdmit + bounds.LeaseTtl;
  const retryDeadline = retryExpiry + bounds.TerminalGrace;
  const requiredTicks = [
    bounds.LeaseTtl,
    bounds.LeaseTtl + 1,
    baseDeadline,
    baseDeadline + 1,
    retryExpiry,
    retryExpiry + 1,
    retryDeadline,
    retryDeadline + 1,
  ];
  for (const tick of requiredTicks) {
    if (!clockTicks.includes(tick)) problems.push(`bound_invalid:ClockTicks_${String(tick)}`);
  }
  if (clockTicks.some((tick) => tick <= 0 || tick > bounds.MaxClock)) {
    problems.push("bound_invalid:ClockTicks_out_of_range");
  }
  if (!clockTicks.includes(bounds.MaxClock)) {
    problems.push("bound_invalid:ClockTicks_missing_MaxClock");
  }
  const nextClockMatch = /pure def nextClockTick\s*\([^)]*\)\s*:\s*int\s*=\s*([^\n]+(?:\n[ \t]+[^\n]+)*)/.exec(specText);
  const nextClockBody = nextClockMatch?.[1] ?? "";
  if (!nextClockMatch) {
    problems.push("bound_invalid:nextClockTick_missing");
  } else if (!/\bClockTicks\b/.test(nextClockBody)) {
    problems.push("bound_invalid:nextClockTick_not_derived_from_ClockTicks");
  } else if (/\bif\s*\(\s*now\s*</.test(nextClockBody)) {
    problems.push("bound_invalid:nextClockTick_hardcoded");
  }
  if (!/action advance_clock\b[^\n]*\bnextClockTick\s*\(\s*clock\s*\)/.test(specText) &&
      !/action advance_clock\s*:\s*bool\s*=\s*\{\s*advance_clock_for\s*\(\s*nextClockTick\s*\(\s*clock\s*\)\s*\)\s*\}/.test(specText)) {
    problems.push("bound_invalid:advance_clock_not_using_nextClockTick");
  }
  const admissionTicks = parseIntSet(specText, "AdmissionTicks");
  if (
    admissionTicks.length !== 2 ||
    !admissionTicks.includes(0) ||
    !admissionTicks.includes(retryAdmit)
  ) {
    problems.push("bound_invalid:AdmissionTicks");
  }
  if (bounds.MaxClock < retryDeadline + 1) problems.push("bound_invalid:MaxClock");
  const instances = parseStringSet(specText, "Instances");
  if (!instances.includes("inst1") || !instances.includes("inst2")) problems.push("bound_invalid:Instances");
  const runIds = parseStringSet(specText, "RunIds");
  if (!runIds.includes("r1") || !runIds.includes("r2")) problems.push("bound_invalid:RunIds");
  const creds = parseStringSet(specText, "CredentialKinds");
  if (!creds.includes("run_token") || !creds.includes("instance_token")) problems.push("bound_invalid:CredentialKinds");
  const messageKinds = parseStringSet(specText, "MessageKinds");
  if (!messageKinds.includes("progress") || !messageKinds.includes("terminal")) problems.push("bound_invalid:MessageKinds");
  for (const action of [
    "send_message",
    "duplicate_message",
    "drop_message",
    "deliver_message",
    "daemon_restart",
    "revoke_instance",
  ]) {
    if (!new RegExp(`action ${action}\\b`).test(specText)) problems.push(`missing_race_action:${action}`);
  }
  const composedBoundKeys = ["Worktrees", "WriterRuns", "ReadonlyRuns", "SwitchIds"] as const;
  const configHasComposed = composedBoundKeys.some((key) => bounds[key] !== undefined);
  const specHasComposed =
    composedBoundKeys.some((key) => parseStringSet(specText, key).length > 0) ||
    /\b(?:action\s+(?:admit_writer|initiate_switch|record_stop_proof|complete_switch)|invariant\s+Inv(?:WriterMutualExclusion|TargetNeedsStopReceipt|OneActiveSwitch))\b/.test(specText);
  if (configHasComposed || specHasComposed) {
    for (const key of composedBoundKeys) {
      if (bounds[key] === undefined) {
        problems.push(`bound_missing:${key}`);
      } else {
        checkSetCount(key, bounds[key]);
      }
    }
    const worktrees = parseStringSet(specText, "Worktrees");
    const writerRuns = parseStringSet(specText, "WriterRuns");
    const readonlyRuns = parseStringSet(specText, "ReadonlyRuns");
    const switchIds = parseStringSet(specText, "SwitchIds");
    if (worktrees.length < 1) problems.push("bound_too_small:Worktrees");
    if (writerRuns.length < 2) problems.push("bound_too_small:WriterRuns");
    if (readonlyRuns.length < 1) problems.push("bound_invalid:ReadonlyRuns");
    if (switchIds.length < 2) problems.push("bound_too_small:SwitchIds");
    if (!worktrees.includes("wt1")) problems.push("bound_invalid:Worktrees");
    if (!writerRuns.includes("r1") || !writerRuns.includes("r2")) problems.push("bound_invalid:WriterRuns");
    if (!readonlyRuns.includes("r3")) problems.push("bound_invalid:ReadonlyRuns");
    if (!switchIds.includes("s1") || !switchIds.includes("s2")) problems.push("bound_invalid:SwitchIds");
    if (!messageKinds.includes("stop_proof")) problems.push("bound_invalid:MessageKinds_stop_proof");
    for (const action of [
      "admit_writer",
      "admit_reader",
      "publish_reply",
      "hold_stale_reply",
      "release_claim",
      "pause_take_over",
      "relay_reserve",
      "relay_release",
      "initiate_switch",
      "record_stop_proof",
      "complete_switch",
      "switch_disconnect",
      "switch_timeout",
    ]) {
      if (!new RegExp(`action ${action}\\b`).test(specText)) problems.push(`missing_race_action:${action}`);
    }
  }
  return problems;
}

export function auditMutantSource(
  source: string,
  invariants: readonly string[],
  mutants: readonly Pick<MutantConfig, "id" | "invariant" | "anchor" | "find">[],
  options?: { readonly checkUnreferencedAnchors?: boolean },
): Array<{ reason: string; detail: string }> {
  const findings: Array<{ reason: string; detail: string }> = [];
  for (const invariant of invariants) {
    if (!new RegExp(`^\\s*invariant\\s+${invariant}\\s*=`, "m").test(source)) {
      findings.push({ reason: "invariant_missing", detail: invariant });
    }
    if (!mutants.some((mutant) => mutant.invariant === invariant)) {
      findings.push({ reason: "invariant_anchor_missing", detail: invariant });
    }
  }
  for (const mutant of mutants) {
    if (!invariants.includes(mutant.invariant)) {
      findings.push({ reason: "mutant_target_unknown", detail: `${mutant.id}:${mutant.invariant}` });
    }
    const lines = source.split(/\r?\n/);
    const anchors = lines
      .map((line, index) => ({ line: line.trim(), index }))
      .filter((entry) => entry.line === mutant.anchor.trim());
    const anchor = anchors.length === 1 ? anchors[0] : undefined;
    if (!anchor) {
      findings.push({ reason: "mutant_anchor_missing", detail: mutant.id });
      continue;
    }
    const first = source.indexOf(mutant.find);
    const last = source.lastIndexOf(mutant.find);
    if (first < 0 || first !== last) {
      findings.push({ reason: "mutant_find_not_unique", detail: mutant.id });
      continue;
    }
    const anchorIndex = anchor.index;
    let definitionIndex = -1;
    for (let index = anchorIndex + 1; index < lines.length; index += 1) {
      const line = lines[index] ?? "";
      const trimmed = line.trim();
      if (trimmed === "" || trimmed.startsWith("//")) continue;
      if (/^\s*(?:pure def|action|invariant|val|def)\b/.test(line)) definitionIndex = index;
      break;
    }
    const findLine = source.slice(0, first).split(/\r?\n/).length - 1;
    const findEndLine = findLine + mutant.find.split(/\r?\n/).length - 1;
    if (definitionIndex < 0 || findLine < definitionIndex) {
      findings.push({ reason: "mutant_anchor_misplaced", detail: mutant.id });
      continue;
    }
    const definitionIndent = lines[definitionIndex]?.search(/\S/) ?? 0;
    let nextDefinition = lines.length;
    for (let index = definitionIndex + 1; index < lines.length; index += 1) {
      const line = lines[index] ?? "";
      const indent = line.search(/\S/);
      if (indent < 0) continue;
      if (indent <= definitionIndent && /^\s*(?:pure def|action|invariant|val|def)\b/.test(line)) {
        nextDefinition = index;
        break;
      }
    }
    if (findLine >= nextDefinition || findEndLine >= nextDefinition) {
      findings.push({ reason: "mutant_anchor_misplaced", detail: mutant.id });
    }
  }
  if (options?.checkUnreferencedAnchors ?? true) {
    const configuredAnchors = new Set(mutants.map((mutant) => mutant.anchor.trim()));
    for (const line of source.split(/\r?\n/)) {
      const trimmed = line.trim();
      if (/^\/\/\s*mutant:[A-Za-z0-9_-]+$/.test(trimmed) && !configuredAnchors.has(trimmed)) {
        findings.push({ reason: "mutant_anchor_unreferenced", detail: trimmed });
      }
    }
  }
  return findings;
}

export function auditMutantLimits(
  mutants: readonly Pick<MutantConfig, "id" | "limits">[],
  wallMs: number,
): Array<{ reason: string; detail: string }> {
  const baselineSeconds = Math.ceil(wallMs / 1000);
  const findings: Array<{ reason: string; detail: string }> = [];
  for (const mutant of mutants) {
    if (mutant.limits.timeLimitSeconds < baselineSeconds) {
      findings.push({
        reason: "mutant_limit_below_baseline",
        detail: `${mutant.id} limit=${String(mutant.limits.timeLimitSeconds)}s baseline=${String(baselineSeconds)}s`,
      });
    }
  }
  return findings;
}

export function auditProductionGate(input: {
  specFiles: readonly string[];
  invariantNames: readonly string[];
  witnessCount: number;
}): string[] {
  const reasons: string[] = [];
  if (input.specFiles.length === 0) reasons.push("no_production_spec");
  if (input.invariantNames.length === 0) reasons.push("no_production_invariant");
  if (input.witnessCount === 0) reasons.push("no_production_witness");
  return reasons;
}

export function auditProductionNonVacuity(
  root: string,
  config: FormalConfig,
): { ok: boolean; reason: string; detail: string } {
  const specFiles = listQuintSpecs(root, config.specsDir);
  const invariantNames = config.configurations.flatMap((configuration) => configuration.invariants);
  const witnessCount = config.configurations.reduce((total, configuration) => total + configuration.witnesses.length, 0);
  const discovery = auditProductionGate({
    specFiles,
    invariantNames,
    witnessCount,
  });
  if (discovery.length > 0) return { ok: false, reason: discovery[0] ?? "no_production_spec", detail: config.specsDir };
  for (const configuration of config.configurations) {
    if (configuration.witnesses.length === 0) {
      return { ok: false, reason: "no_production_witness", detail: configuration.id };
    }
  }
  const configuredSafetySpecs = new Set(
    config.configurations.map((configuration) => path.posix.join(config.specsDir, configuration.safetySpec)),
  );
  for (const specRel of specFiles) {
    const specText = readFileSync(path.join(root, specRel), "utf8");
    if (extractInvariants(specText).length > 0 && !configuredSafetySpecs.has(specRel)) {
      return { ok: false, reason: "unconfigured_safety_spec", detail: specRel };
    }
  }
  const tracesDir = path.join(root, config.specsDir, "traces");
  if (existsSync(tracesDir)) {
    const configuredTraces = new Set(
      config.configurations.flatMap((configuration) => configuration.witnesses.map((witness) => witness.trace)),
    );
    for (const entry of readdirSync(tracesDir).sort()) {
      if (!entry.endsWith(".itf.json")) continue;
      const rel = path.posix.join(config.specsDir, "traces", entry);
      if (!configuredTraces.has(rel)) {
        return { ok: false, reason: "unconfigured_witness_trace", detail: rel };
      }
    }
  }
  const details: string[] = [];
  for (const configuration of config.configurations) {
    const safetyRel = path.posix.join(config.specsDir, configuration.safetySpec);
    const witnessRel = path.posix.join(config.specsDir, configuration.witnessSpec);
    if (!existsSync(path.join(root, safetyRel))) return { ok: false, reason: "no_production_spec", detail: safetyRel };
    if (!existsSync(path.join(root, witnessRel))) return { ok: false, reason: "no_production_spec", detail: witnessRel };
    const safetyText = readFileSync(path.join(root, safetyRel), "utf8");
    const witnessText = readFileSync(path.join(root, witnessRel), "utf8");
    const actualInvariants = extractInvariants(safetyText);
    if (actualInvariants.length === 0) return { ok: false, reason: "no_production_invariant", detail: safetyRel };
    if (JSON.stringify(actualInvariants) !== JSON.stringify(configuration.invariants)) {
      return {
        ok: false,
        reason: "invariant_mismatch",
        detail: `${configuration.id}: spec=${actualInvariants.join(",")} config=${configuration.invariants.join(",")}`,
      };
    }
    const mutantFindings = auditMutantSource(safetyText, actualInvariants, configuration.mutants);
    if (mutantFindings.length > 0) {
      const first = mutantFindings[0];
      return { ok: false, reason: first?.reason ?? "mutant_anchor_missing", detail: first?.detail ?? "" };
    }
    const boundProblems = auditBounds(safetyText, configuration.bounds);
    if (boundProblems.length > 0) {
      return { ok: false, reason: boundProblems[0] ?? "bound_invalid", detail: boundProblems.join(",") };
    }
    for (const witness of configuration.witnesses) {
      const pattern = new RegExp(`val ${witness.name}: bool = lastCode == "${witness.code}"`);
      if (!pattern.test(witnessText)) return { ok: false, reason: "witness_target_missing", detail: witness.name };
      if (!witness.trace.startsWith(`${config.specsDir}/traces/`)) {
        return { ok: false, reason: "witness_trace_path_invalid", detail: witness.trace };
      }
    }
    const clockTicks = parseIntSet(safetyText, "ClockTicks");
    const maxEpoch = parseIntConst(safetyText, "MaxEpoch");
    const extra = configuration.bounds.Worktrees === undefined
      ? ""
      : ` Worktrees=${String(configuration.bounds.Worktrees)} WriterRuns=${String(configuration.bounds.WriterRuns)} ` +
        `ReadonlyRuns=${String(configuration.bounds.ReadonlyRuns)} SwitchIds=${String(configuration.bounds.SwitchIds)}; ` +
        `writer lock/switch/reservation/stop-proof races`;
    details.push(
      `config=${configuration.id} bounds Instances=${String(configuration.bounds.Instances)} ` +
        `RunIds=${String(configuration.bounds.RunIds)} MaxGeneration=${String(configuration.bounds.MaxGeneration)} ` +
        `MaxEpoch=${String(maxEpoch)} LeaseTtl=${String(configuration.bounds.LeaseTtl)} ` +
        `TerminalGrace=${String(configuration.bounds.TerminalGrace)} MaxClock=${String(configuration.bounds.MaxClock)} ` +
        `MaxMailbox=${String(configuration.bounds.MaxMailbox)} ClockTicks=${clockTicks.join(",")} ` +
        `TerminalIds=${String(configuration.bounds.TerminalIds)} BodyStates=${String(configuration.bounds.BodyStates)} ` +
        `CredentialKinds=${String(configuration.bounds.CredentialKinds)} FenceFaults=${String(configuration.bounds.FenceFaults)}${extra}; ` +
        `mailbox duplicate/drop/reorder/deliver; restart/revoke; invariants=${String(configuration.invariants.length)} ` +
        `witnesses=${String(configuration.witnesses.length)} mutants=${String(configuration.mutants.length)}`,
    );
  }
  return {
    ok: true,
    reason: "",
    detail: details.join(" | "),
  };
}
