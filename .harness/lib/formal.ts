import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import path from "node:path";
import { auditMutantSource, auditProductionGate, extractInvariants, listQuintSpecs } from "./formal-config.ts";
import type { FixtureCase, FixtureConfig, FormalConfig, MutantConfig, WitnessConfig } from "./formal-config.ts";
import { canonicalizeItf, detectHostPathReasons, firstStateWithCode, hasVolatileMetadata, parseItfDocument } from "./formal-trace.ts";
import { MissingToolError, TimeoutError } from "./process.ts";
import type { HarnessContext, ProcessResult, RunOptions } from "./types.ts";

export class FormalError extends Error {
  readonly reason: string;
  constructor(reason: string, detail = "") {
    super(detail ? `${reason}: ${detail}` : reason);
    this.name = "FormalError";
    this.reason = reason;
  }
}

export interface ToolchainStatus {
  ok: boolean;
  detail: string;
}

export interface SafetyResult {
  ok: boolean;
  reason: string;
  detail: string;
  invariants: string[];
  violatedInvariant: string;
  statesGenerated: number;
  distinctStates: number;
  depth: number;
  wallMs: number;
  tlcWallMs: number;
  tlcSeconds: number;
}

export interface WitnessCandidateResult {
  ok: boolean;
  reason: string;
  detail: string;
  heldStep: number;
  traceText: string;
  document: Record<string, unknown> | null;
}

interface WitnessCheckResult extends WitnessCandidateResult {
  tracePath: string;
}

export interface MutantResult {
  ok: boolean;
  reason: string;
  detail: string;
  invariant: string;
  mutant: string;
  checker: string;
  depth: number;
  tlcExceeded: boolean;
  exceededLimit: string;
}

export interface FixtureOutcome {
  accepted: boolean;
  reason: string;
  detail: string;
}

interface DirectTlcResult {
  ok: boolean;
  reason: string;
  detail: string;
  violatedInvariant: string;
  statesGenerated: number;
  distinctStates: number;
  depth: number;
  counterexampleDepth: number;
  tlcSeconds: number;
  tlcWallMs: number;
}

type CompiledTla =
  | { ok: true; moduleName: string; jar: string }
  | { ok: false; reason: string; detail: string };

async function runFormal(
  context: HarnessContext,
  command: string,
  args: readonly string[],
  options: RunOptions = {},
): Promise<ProcessResult> {
  try {
    return await context.run(command, args, options);
  } catch (error) {
    if (error instanceof MissingToolError) throw new FormalError("missing_toolchain", error.command);
    throw error;
  }
}

function resolveQuint(context: HarnessContext): string | null {
  const binDir = path.join(context.root, "node_modules", ".bin");
  const names = context.platform === "win32" ? ["quint.cmd", "quint"] : ["quint"];
  for (const name of names) {
    const candidate = path.join(binDir, name);
    if (existsSync(candidate)) return candidate;
  }
  return null;
}

function quintCommand(context: HarnessContext): string {
  const resolved = resolveQuint(context);
  if (!resolved) throw new FormalError("missing_toolchain", path.join("node_modules", ".bin", "quint"));
  return resolved;
}

function runQuint(
  context: HarnessContext,
  args: readonly string[],
  options: RunOptions = {},
): Promise<ProcessResult> {
  return runFormal(context, quintCommand(context), args, options);
}

function firstLine(value: string): string {
  const line = value.split(/\r?\n/).find((entry) => entry.trim().length > 0) ?? "";
  return line.trim();
}

const toolchainCache = new WeakMap<object, Promise<ToolchainStatus>>();

async function probeToolchain(context: HarnessContext, config: FormalConfig): Promise<ToolchainStatus> {
  try {
    const quint = resolveQuint(context);
    if (!quint) return { ok: false, detail: "missing_toolchain: node_modules/.bin/quint" };
    const quintResult = await context.run(quint, ["--version"], { timeoutMs: 60000 });
    if (quintResult.code !== 0) {
      return { ok: false, detail: `toolchain_failure: quint --version exited ${String(quintResult.code)}` };
    }
    const version = (quintResult.stdout || quintResult.stderr).trim().match(/\d+\.\d+\.\d+/)?.[0] ?? "";
    if (version !== config.toolchain.quintVersion) {
      return { ok: false, detail: `toolchain_failure: quint ${version || "unknown"} != ${config.toolchain.quintVersion}` };
    }
    const packageJson: unknown = JSON.parse(readFileSync(path.join(context.root, "package.json"), "utf8"));
    const devDependencies = isRecordValue(packageJson) && isRecordValue(packageJson.devDependencies) ? packageJson.devDependencies : {};
    if (devDependencies["@informalsystems/quint"] !== config.toolchain.quintVersion) {
      return {
        ok: false,
        detail: `toolchain_failure: package.json does not pin @informalsystems/quint to ${config.toolchain.quintVersion}`,
      };
    }
    const javaResult = await context.run("java", ["-version"], { timeoutMs: 60000 });
    if (javaResult.code !== 0) {
      return { ok: false, detail: `toolchain_failure: java -version exited ${String(javaResult.code)}` };
    }
    const javaText = `${javaResult.stdout}\n${javaResult.stderr}`;
    const major = Number(/version "(\d+)/.exec(javaText)?.[1] ?? "");
    if (major !== config.toolchain.javaMajor) {
      return { ok: false, detail: `toolchain_failure: java major ${String(major)} != ${String(config.toolchain.javaMajor)}` };
    }
    if (!javaText.toLowerCase().includes(config.toolchain.javaDistribution.toLowerCase())) {
      return { ok: false, detail: `toolchain_failure: java distribution is not ${config.toolchain.javaDistribution}` };
    }
    return { ok: true, detail: `quint ${version}; ${config.toolchain.javaDistribution} JDK ${String(major)}` };
  } catch (error) {
    if (error instanceof MissingToolError) return { ok: false, detail: `missing_toolchain: ${error.command}` };
    if (error instanceof TimeoutError) return { ok: false, detail: `toolchain_failure: ${error.message}` };
    return { ok: false, detail: `toolchain_failure: ${error instanceof Error ? error.message : String(error)}` };
  }
}

function isRecordValue(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function checkToolchain(context: HarnessContext, config: FormalConfig): Promise<ToolchainStatus> {
  let cached = toolchainCache.get(context);
  if (!cached) {
    cached = probeToolchain(context, config);
    toolchainCache.set(context, cached);
  }
  return cached;
}

export async function requireToolchain(context: HarnessContext, config: FormalConfig): Promise<ToolchainStatus> {
  const status = await checkToolchain(context, config);
  if (!status.ok) throw new FormalError("missing_toolchain", status.detail);
  return status;
}

function tempWorkDir(prefix: string): string {
  return mkdtempSync(path.join(tmpdir(), `symmetry-formal-${prefix}-`));
}

function cleanupWorkDir(dir: string): void {
  try {
    rmSync(dir, { recursive: true, force: true });
  } catch { /* best-effort scratch cleanup */ }
}

function apalacheJarPath(context: HarnessContext, version: string): string {
  const home = context.env.QUINT_HOME && context.env.QUINT_HOME.length > 0 ? context.env.QUINT_HOME : path.join(homedir(), ".quint");
  return path.join(home, `apalache-dist-${version}`, "apalache", "lib", "apalache.jar");
}

function parseCount(value: string): number {
  return Number(value.replaceAll(",", ""));
}

export function parseTlcSeconds(output: string): number {
  const match = /Finished in (?:(\d+)h )?(?:(\d+)min )?(\d+)s/.exec(output);
  if (!match) return 0;
  const hours = Number(match[1] ?? "0");
  const minutes = Number(match[2] ?? "0");
  const seconds = Number(match[3] ?? "0");
  return hours * 3600 + minutes * 60 + seconds;
}

function parseTlcWallMs(output: string, seconds: number): number {
  const ms = /No violation found \((\d+)ms\)/.exec(output);
  if (ms && ms[1] !== undefined) return Number(ms[1]);
  return seconds * 1000;
}

function parseCounterexampleDepth(output: string): number {
  const numbers = [...output.matchAll(/^State (\d+):/gm)].map((match) => Number(match[1] ?? "0"));
  return numbers.length > 0 ? Math.max(...numbers) : 0;
}

function extractTlaModule(stdout: string): { name: string; code: string } | null {
  const start = /^-+\s*MODULE\s+([A-Za-z0-9_]+)\s*-+\s*$/m.exec(stdout);
  if (!start || start.index === undefined) return null;
  const tail = stdout.slice(start.index);
  const end = /^={10,}\s*$/m.exec(tail);
  const code = end ? `${tail.slice(0, end.index + end[0].length)}\n` : tail;
  return { name: start[1] ?? "", code };
}

async function compileTlaModule(
  context: HarnessContext,
  specPath: string,
  dir: string,
  apalacheVersion: string,
  failureReason: string,
): Promise<CompiledTla> {
  let compile: ProcessResult;
  try {
    compile = await runQuint(
      context,
      ["compile", specPath, "--target=tlaplus", `--apalache-version=${apalacheVersion}`, "--verbosity=0"],
      { cwd: dir, timeoutMs: 180000, maxOutputBytes: 20_000_000 },
    );
  } catch (error) {
    if (error instanceof FormalError) return { ok: false, reason: error.reason, detail: error.message };
    throw error;
  }
  if (compile.code !== 0) {
    return { ok: false, reason: failureReason, detail: firstLine(compile.stderr || compile.stdout) };
  }
  const module = extractTlaModule(compile.stdout);
  if (!module || !module.name) {
    return { ok: false, reason: failureReason, detail: "TLA+ module not found in compile output" };
  }
  writeFileSync(path.join(dir, `${module.name}.tla`), module.code);
  const jar = apalacheJarPath(context, apalacheVersion);
  if (!existsSync(jar)) return { ok: false, reason: "apalache_jar_missing", detail: jar };
  return { ok: true, moduleName: module.name, jar };
}

function spawnTlc(
  context: HarnessContext,
  dir: string,
  moduleName: string,
  jar: string,
  options: { timeoutMs: number; memoryLimitMb: number },
): Promise<ProcessResult> {
  return runFormal(
    context,
    "java",
    [
      `-Xmx${String(options.memoryLimitMb)}m`,
      "-XX:+UseParallelGC",
      `-Djava.io.tmpdir=${dir}`,
      "-cp",
      jar,
      "tlc2.TLC",
      "-workers",
      "auto",
      "-metadir",
      path.join(dir, "meta"),
      moduleName,
    ],
    { cwd: dir, timeoutMs: options.timeoutMs, maxOutputBytes: 4_000_000 },
  );
}

export async function runQuintTypecheck(
  context: HarnessContext,
  root: string,
  specRel: string,
): Promise<{ ok: boolean; reason: string; detail: string }> {
  const dir = tempWorkDir("typecheck");
  try {
    const result = await runQuint(context, ["typecheck", path.join(root, specRel)], {
      cwd: dir,
      timeoutMs: 180000,
      maxOutputBytes: 2_000_000,
    });
    if (result.code !== 0) return { ok: false, reason: "typecheck_failed", detail: firstLine(result.stderr || result.stdout) };
    return { ok: true, reason: "", detail: specRel };
  } finally {
    cleanupWorkDir(dir);
  }
}

export async function runQuintTests(
  context: HarnessContext,
  root: string,
  specRel: string,
): Promise<{ ok: boolean; reason: string; detail: string }> {
  const dir = tempWorkDir("test");
  try {
    const result = await runQuint(context, ["test", path.join(root, specRel)], {
      cwd: dir,
      timeoutMs: 180000,
      maxOutputBytes: 2_000_000,
    });
    if (result.code !== 0) {
      const output = `${result.stdout}\n${result.stderr}`;
      const failed = [...output.matchAll(/✗\s*([A-Za-z0-9_]+)/g)]
        .map((match) => match[1])
        .filter((name): name is string => Boolean(name));
      return {
        ok: false,
        reason: "test_failure",
        detail: failed.length > 0 ? `failed tests: ${failed.join(", ")}` : firstLine(output),
      };
    }
    return { ok: true, reason: "", detail: specRel };
  } finally {
    cleanupWorkDir(dir);
  }
}

async function runDirectTlc(
  context: HarnessContext,
  root: string,
  specRel: string,
  invariants: readonly string[],
  apalacheVersion: string,
  options: { timeoutMs: number; memoryLimitMb: number },
): Promise<DirectTlcResult> {
  const base: DirectTlcResult = {
    ok: false,
    reason: "",
    detail: "",
    violatedInvariant: "",
    statesGenerated: 0,
    distinctStates: 0,
    depth: 0,
    counterexampleDepth: 0,
    tlcSeconds: 0,
    tlcWallMs: 0,
  };
  if (invariants.length === 0) return { ...base, reason: "no_production_invariant", detail: specRel };
  const dir = tempWorkDir("tlc");
  try {
    const compiled = await compileTlaModule(context, path.join(root, specRel), dir, apalacheVersion, "compile_failed");
    if (!compiled.ok) return { ...base, reason: compiled.reason, detail: compiled.detail };
    const cfgLines = ["INIT q_init", "NEXT q_step", "CHECK_DEADLOCK TRUE", ...invariants.map((invariant) => `INVARIANT ${invariant}`)];
    writeFileSync(path.join(dir, `${compiled.moduleName}.cfg`), `${cfgLines.join("\n")}\n`);
    let tlc: ProcessResult;
    const tlcStartedAt = Date.now();
    try {
      tlc = await spawnTlc(context, dir, compiled.moduleName, compiled.jar, options);
    } catch (error) {
      if (error instanceof TimeoutError) return { ...base, reason: "tlc_timeout", detail: error.message };
      if (error instanceof FormalError) return { ...base, reason: error.reason, detail: error.message };
      throw error;
    }
    const tlcWallMs = Date.now() - tlcStartedAt;
    const output = `${tlc.stdout}\n${tlc.stderr}`;
    const seconds = parseTlcSeconds(output);
    const counterexampleDepth = parseCounterexampleDepth(output);
    const violation = /Invariant (\S+) is violated\.?/.exec(output);
    if (violation) {
      return {
        ...base,
        reason: "invariant_violation",
        violatedInvariant: violation[1] ?? "",
        detail: `violated=${violation[1] ?? "unknown"}`,
        counterexampleDepth,
        tlcSeconds: seconds,
        tlcWallMs,
      };
    }
    if (/Deadlock reached/i.test(output)) {
      return {
        ...base,
        reason: "deadlock",
        detail: "TLC reported a deadlock with deadlock checking enabled",
        counterexampleDepth,
        tlcSeconds: seconds,
        tlcWallMs,
      };
    }
    if (tlc.code !== 0) {
      return {
        ...base,
        reason: "tlc_error",
        detail: firstLine(output) || `TLC exited ${String(tlc.code)}`,
        tlcSeconds: seconds,
        tlcWallMs,
      };
    }
    const counts = /([\d,]+) states generated,\s*([\d,]+) distinct states found/.exec(output);
    const depthMatch = /The depth of the complete state graph search is (\d+)\./.exec(output);
    if (!counts || !depthMatch || !/No error has been found/.test(output)) {
      return { ...base, reason: "tlc_output_unparsed", detail: firstLine(output), tlcSeconds: seconds, tlcWallMs };
    }
    return {
      ...base,
      ok: true,
      statesGenerated: parseCount(counts[1] ?? "0"),
      distinctStates: parseCount(counts[2] ?? "0"),
      depth: Number(depthMatch[1] ?? "0"),
      tlcSeconds: seconds,
      tlcWallMs,
    };
  } finally {
    cleanupWorkDir(dir);
  }
}

export async function runTlcSafety(
  context: HarnessContext,
  root: string,
  specRel: string,
  apalacheVersion: string,
  options: {
    timeoutMs?: number;
    memoryLimitMb?: number;
    expectedInvariants?: readonly string[];
    requireQuintVerify?: boolean;
  } = {},
): Promise<SafetyResult> {
  const startedAt = Date.now();
  const specText = readFileSync(path.join(root, specRel), "utf8");
  const invariants = extractInvariants(specText);
  const base: SafetyResult = {
    ok: false,
    reason: "",
    detail: "",
    invariants,
    violatedInvariant: "",
    statesGenerated: 0,
    distinctStates: 0,
    depth: 0,
    wallMs: 0,
    tlcWallMs: 0,
    tlcSeconds: 0,
  };
  if (options.expectedInvariants && JSON.stringify(invariants) !== JSON.stringify(options.expectedInvariants)) {
    return {
      ...base,
      reason: "invariant_mismatch",
      detail: `spec=${invariants.join(",")} config=${options.expectedInvariants.join(",")}`,
    };
  }
  if (options.requireQuintVerify) {
    const dir = tempWorkDir("verify");
    try {
      let verify: ProcessResult;
      try {
        verify = await runQuint(
          context,
          ["verify", path.join(root, specRel), "--backend=tlc", `--apalache-version=${apalacheVersion}`, "--verbosity=3"],
          { cwd: dir, timeoutMs: options.timeoutMs ?? 900000, maxOutputBytes: 8_000_000 },
        );
      } catch (error) {
        if (error instanceof TimeoutError) return { ...base, reason: "quint_verify_timeout", detail: error.message, wallMs: Date.now() - startedAt };
        if (error instanceof FormalError) return { ...base, reason: error.reason, detail: error.message, wallMs: Date.now() - startedAt };
        throw error;
      }
      const output = `${verify.stdout}\n${verify.stderr}`;
      const violation = /Invariant (\S+) is violated\.?/.exec(output);
      if (violation) {
        return {
          ...base,
          reason: "invariant_violation",
          violatedInvariant: violation[1] ?? "",
          detail: `quint verify violated=${violation[1] ?? "unknown"}`,
          wallMs: Date.now() - startedAt,
        };
      }
      if (/Deadlock reached/i.test(output)) {
        return { ...base, reason: "deadlock", detail: "quint verify reported a deadlock", wallMs: Date.now() - startedAt };
      }
      const counts = /([\d,]+) states generated,\s*([\d,]+) distinct states found/.exec(output);
      const depthMatch = /The depth of the complete state graph search is (\d+)\./.exec(output);
      if (
        verify.code !== 0 ||
        !/No error has been found|No violation found/.test(output) ||
        !counts ||
        !depthMatch
      ) {
        return {
          ...base,
          reason: "quint_verify_failed",
          detail: firstLine(output) || `quint verify exited ${String(verify.code)}`,
          wallMs: Date.now() - startedAt,
        };
      }
      const tlcSeconds = parseTlcSeconds(output);
      return {
        ...base,
        ok: true,
        statesGenerated: parseCount(counts[1] ?? "0"),
        distinctStates: parseCount(counts[2] ?? "0"),
        depth: Number(depthMatch[1] ?? "0"),
        tlcSeconds,
        tlcWallMs: parseTlcWallMs(output, tlcSeconds),
        wallMs: Date.now() - startedAt,
      };
    } finally {
      cleanupWorkDir(dir);
    }
  }
  const direct = await runDirectTlc(context, root, specRel, invariants, apalacheVersion, {
    timeoutMs: options.timeoutMs ?? 900000,
    memoryLimitMb: options.memoryLimitMb ?? 8192,
  });
  if (!direct.ok) {
    return {
      ...base,
      reason: direct.reason,
      detail: direct.detail,
      violatedInvariant: direct.violatedInvariant,
      statesGenerated: direct.statesGenerated,
      distinctStates: direct.distinctStates,
      depth: direct.counterexampleDepth > 0 ? direct.counterexampleDepth : direct.depth,
      tlcSeconds: direct.tlcSeconds,
      tlcWallMs: direct.tlcWallMs,
      wallMs: Date.now() - startedAt,
    };
  }
  return {
    ...base,
    ok: true,
    statesGenerated: direct.statesGenerated,
    distinctStates: direct.distinctStates,
    depth: direct.depth,
    tlcSeconds: direct.tlcSeconds,
    tlcWallMs: direct.tlcWallMs,
    wallMs: Date.now() - startedAt,
  };
}

export async function runWitnessCandidate(
  context: HarnessContext,
  root: string,
  specRel: string,
  witness: { name: string; seed: number; maxSteps: number; init: string; step: string },
): Promise<WitnessCandidateResult> {
  const empty: WitnessCandidateResult = {
    ok: false,
    reason: "",
    detail: "",
    heldStep: -1,
    traceText: "",
    document: null,
  };
  const dir = tempWorkDir("witness");
  try {
    const itfPath = path.join(dir, "trace.itf.json");
    let result: ProcessResult;
    try {
      result = await runQuint(
        context,
        [
          "run",
          path.join(root, specRel),
          "--backend=typescript",
          `--init=${witness.init}`,
          `--step=${witness.step}`,
          "--no-invariant",
          `--observation=${witness.name}`,
          `--seed=${String(witness.seed)}`,
          `--max-steps=${String(witness.maxSteps)}`,
          "--max-samples=1",
          `--out-itf=${itfPath}`,
          "--verbosity=0",
        ],
        { cwd: dir, timeoutMs: 180000, maxOutputBytes: 2_000_000 },
      );
    } catch (error) {
      if (error instanceof FormalError) return { ...empty, reason: error.reason, detail: error.message };
      if (error instanceof TimeoutError) return { ...empty, reason: "witness_timeout", detail: error.message };
      throw error;
    }
    const output = `${result.stdout}\n${result.stderr}`;
    if (result.code !== 0 || !existsSync(itfPath)) {
      const reason = /Observation not reached|No trace reached|was observed in 0/.test(output) ? "witness_unreached" : "witness_run_failed";
      return { ...empty, reason, detail: firstLine(output) || `quint run exited ${String(result.code)}` };
    }
    const raw = readFileSync(itfPath, "utf8");
    let canonical;
    try {
      canonical = canonicalizeItf(raw, root, specRel.replace(/\\/g, "/"));
    } catch (error) {
      return { ...empty, reason: "invalid_itf", detail: error instanceof Error ? error.message : String(error) };
    }
    const document = parseItfDocument(canonical.text);
    return { ok: true, reason: "", detail: "", heldStep: -1, traceText: canonical.text, document };
  } finally {
    cleanupWorkDir(dir);
  }
}

export function auditTraceText(text: string): string[] {
  const hostReasons = detectHostPathReasons(text);
  if (hostReasons.length > 0) return hostReasons;
  if (hasVolatileMetadata(text)) return ["volatile_metadata"];
  try {
    JSON.parse(text);
  } catch {
    return ["invalid_itf"];
  }
  return [];
}

export function compareTraceText(checkedIn: string, regenerated: string): string[] {
  const audit = auditTraceText(checkedIn);
  if (audit.length > 0) return audit;
  return checkedIn === regenerated ? [] : ["trace_drift"];
}

export async function checkWitness(
  context: HarnessContext,
  root: string,
  config: FormalConfig,
  witness: WitnessConfig,
): Promise<WitnessCheckResult> {
  const specRel = path.posix.join(config.specsDir, config.witnessSpec);
  const tracePath = path.join(root, witness.trace);
  const base: WitnessCheckResult = {
    ok: false,
    reason: "",
    detail: "",
    heldStep: -1,
    traceText: "",
    document: null,
    tracePath: witness.trace,
  };
  if (!existsSync(tracePath)) return { ...base, reason: "trace_missing", detail: witness.trace };
  const checkedIn = readFileSync(tracePath, "utf8");
  const preAudit = auditTraceText(checkedIn);
  if (preAudit.length > 0) return { ...base, reason: preAudit[0] ?? "invalid_itf", detail: witness.trace };
  const candidate = await runWitnessCandidate(context, root, specRel, {
    name: witness.name,
    seed: witness.seed,
    maxSteps: witness.maxSteps,
    init: config.witnessInit,
    step: config.witnessStep,
  });
  if (!candidate.ok || !candidate.document) return { ...base, ...candidate, tracePath: witness.trace };
  const heldStep = firstStateWithCode(candidate.document, witness.code);
  if (heldStep < 1) {
    return {
      ...base,
      ...candidate,
      ok: false,
      reason: "witness_target_not_in_trace",
      detail: `${witness.name} code=${witness.code}`,
      heldStep,
    };
  }
  const differences = compareTraceText(checkedIn, candidate.traceText);
  if (differences.length > 0) {
    return { ...base, ...candidate, ok: false, reason: differences[0] ?? "trace_drift", detail: witness.trace, heldStep };
  }
  return { ...base, ...candidate, ok: true, heldStep, tracePath: witness.trace };
}

async function runMutantFallback(
  context: HarnessContext,
  dir: string,
  mutatedPath: string,
  mutant: MutantConfig,
  exceeded: string,
): Promise<MutantResult> {
  const base: MutantResult = {
    ok: false,
    reason: "",
    detail: "",
    invariant: mutant.invariant,
    mutant: mutant.id,
    checker: "quint-run",
    depth: 0,
    tlcExceeded: true,
    exceededLimit: exceeded,
  };
  const itfPath = path.join(dir, "fallback.itf.json");
  const result = await runQuint(
    context,
    [
      "run",
      mutatedPath,
      "--backend=typescript",
      "--init=init",
      "--step=step",
      `--invariant=${mutant.invariant}`,
      `--seed=${String(mutant.fallback.seed)}`,
      `--max-steps=${String(mutant.fallback.maxSteps)}`,
      "--max-samples=1",
      `--out-itf=${itfPath}`,
      "--verbosity=1",
    ],
    { cwd: dir, timeoutMs: 180000, maxOutputBytes: 2_000_000 },
  );
  const output = `${result.stdout}\n${result.stderr}`;
  if (result.code === 0) {
    return {
      ...base,
      reason: "mutant_survived",
      detail: `tlc exceeded ${exceeded}; quint run seed=${String(mutant.fallback.seed)} did not find a violation`,
    };
  }
  if (!quintRunNamesViolation(output, mutant.invariant)) {
    return {
      ...base,
      reason: "counterexample_missing_target",
      detail: `tlc exceeded ${exceeded}; quint run did not report a [violation] naming ${mutant.invariant}`,
    };
  }
  let depth = 0;
  if (existsSync(itfPath)) {
    try {
      const doc = parseItfDocument(readFileSync(itfPath, "utf8"));
      depth = Array.isArray(doc.states) ? Math.max(0, doc.states.length - 1) : 0;
    } catch {
      depth = 0;
    }
  }
  if (depth < 1) {
    return {
      ...base,
      reason: "counterexample_missing_target",
      detail: "quint run produced no concrete trace",
    };
  }
  return {
    ...base,
    ok: true,
    detail: `tlc exceeded ${exceeded}; fallback quint run seed=${String(mutant.fallback.seed)} maxSteps=${String(mutant.fallback.maxSteps)}`,
    depth,
  };
}

export function quintRunNamesViolation(output: string, invariant: string): boolean {
  if (!/\[violation\]/.test(output)) return false;
  const escaped = invariant.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return (
    new RegExp(`(?:❌|✗)\\s*${escaped}\\b`).test(output) ||
    new RegExp(`\\bInvariant\\s+${escaped}\\s+(?:is\\s+)?violated\\b`).test(output)
  );
}

export async function checkMutant(
  context: HarnessContext,
  root: string,
  specRel: string,
  mutant: MutantConfig,
  apalacheVersion: string,
): Promise<MutantResult> {
  const base: MutantResult = {
    ok: false,
    reason: "",
    detail: "",
    invariant: mutant.invariant,
    mutant: mutant.id,
    checker: "tlc",
    depth: 0,
    tlcExceeded: false,
    exceededLimit: "",
  };
  const source = readFileSync(path.join(root, specRel), "utf8");
  const anchors = auditMutantSource(source, [mutant.invariant], [mutant]);
  if (anchors.length > 0) {
    const finding = anchors[0];
    return {
      ...base,
      reason: finding?.reason ?? "mutant_anchor_missing",
      detail: finding?.detail ?? mutant.id,
    };
  }
  const findIndex = source.indexOf(mutant.find);
  const mutated = `${source.slice(0, findIndex)}${mutant.replace}${source.slice(findIndex + mutant.find.length)}`;
  const dir = tempWorkDir("mutant");
  try {
    const mutatedPath = path.join(dir, path.basename(specRel));
    writeFileSync(mutatedPath, mutated);
    let typecheck: ProcessResult;
    try {
      typecheck = await runQuint(context, ["typecheck", mutatedPath], {
        cwd: dir,
        timeoutMs: 180000,
        maxOutputBytes: 2_000_000,
      });
    } catch (error) {
      if (error instanceof FormalError) return { ...base, reason: error.reason, detail: error.message };
      throw error;
    }
    if (typecheck.code !== 0) {
      return {
        ...base,
        reason: "mutant_typecheck_failed",
        detail: firstLine(typecheck.stderr || typecheck.stdout),
      };
    }
    const compiled = await compileTlaModule(context, mutatedPath, dir, apalacheVersion, "mutant_compile_failed");
    if (!compiled.ok) return { ...base, reason: compiled.reason, detail: compiled.detail };
    writeFileSync(
      path.join(dir, `${compiled.moduleName}.cfg`),
      `INIT q_init\nNEXT q_step\nCHECK_DEADLOCK TRUE\nINVARIANT ${mutant.invariant}\n`,
    );
    let tlc: ProcessResult;
    try {
      tlc = await spawnTlc(context, dir, compiled.moduleName, compiled.jar, {
        timeoutMs: mutant.limits.timeLimitSeconds * 1000,
        memoryLimitMb: mutant.limits.memoryLimitMb,
      });
    } catch (error) {
      if (error instanceof TimeoutError) {
        return await runMutantFallback(
          context,
          dir,
          mutatedPath,
          mutant,
          `time limit ${String(mutant.limits.timeLimitSeconds)}s`,
        );
      }
      if (error instanceof FormalError) return { ...base, reason: error.reason, detail: error.message };
      throw error;
    }
    const output = `${tlc.stdout}\n${tlc.stderr}`;
    if (
      tlc.code !== 0 &&
      /OutOfMemoryError|Java heap space|GC overhead limit exceeded|Could not reserve enough space|unable to create native thread/i.test(output)
    ) {
      return await runMutantFallback(
        context,
        dir,
        mutatedPath,
        mutant,
        `memory limit ${String(mutant.limits.memoryLimitMb)} MB`,
      );
    }
    if (tlc.code === 0) {
      return { ...base, reason: "mutant_survived", detail: "TLC found no invariant violation" };
    }
    const violation = /Invariant (\S+) is violated\.?/.exec(output);
    if (!violation) {
      return {
        ...base,
        reason: "counterexample_missing_target",
        detail: /Deadlock/i.test(output) ? "TLC deadlock counterexample names no targeted invariant" : firstLine(output),
      };
    }
    const violated = violation[1] ?? "";
    if (violated !== mutant.invariant) {
      return {
        ...base,
        reason: "counterexample_missing_target",
        detail: `TLC named ${violated} instead of ${mutant.invariant}`,
      };
    }
    const depth = parseCounterexampleDepth(output);
    if (depth < 2) {
      return {
        ...base,
        reason: "counterexample_missing_target",
        detail: "TLC violation carried no concrete counterexample trace",
      };
    }
    return { ...base, ok: true, depth };
  } finally {
    cleanupWorkDir(dir);
  }
}

export async function runFixtureCase(
  context: HarnessContext,
  root: string,
  fixtureConfig: FixtureConfig,
  fixtureCase: FixtureCase,
  apalacheVersion: string,
): Promise<FixtureOutcome> {
  const specRel = fixtureCase.spec ? path.posix.join(fixtureConfig.specsDir, fixtureCase.spec) : "";
  if (fixtureCase.kind === "safety") {
    const result = await runTlcSafety(
      context,
      root,
      specRel,
      apalacheVersion,
      fixtureCase.invariant
        ? { expectedInvariants: [fixtureCase.invariant], timeoutMs: 120000, memoryLimitMb: 512 }
        : { timeoutMs: 120000, memoryLimitMb: 512 },
    );
    if (result.ok) return { accepted: true, reason: "accepted", detail: "" };
    if (result.reason === "invariant_violation" && fixtureCase.invariant && result.violatedInvariant !== fixtureCase.invariant) {
      return { accepted: false, reason: "wrong_invariant_violated", detail: result.detail };
    }
    return { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "tests") {
    const result = await runQuintTests(context, root, specRel);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "mutant") {
    const mutant: MutantConfig = {
      id: fixtureCase.id,
      invariant: fixtureCase.invariant ?? "",
      anchor: fixtureCase.anchor ?? "",
      find: fixtureCase.find ?? "",
      replace: fixtureCase.replace ?? "",
      limits: fixtureCase.limits ?? { timeLimitSeconds: 30, memoryLimitMb: 512 },
      fallback: { seed: 1, maxSteps: 10 },
    };
    const result = await checkMutant(context, root, specRel, mutant, apalacheVersion);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "invariant-anchor") {
    const source = readFileSync(path.join(root, specRel), "utf8");
    const findings = auditMutantSource(source, fixtureCase.invariants ?? [], [
      {
        id: fixtureCase.id,
        invariant: fixtureCase.invariant ?? fixtureCase.invariants?.[0] ?? "",
        anchor: fixtureCase.anchor ?? "// mutant:missing-anchor",
        find: fixtureCase.find ?? "",
      },
    ]);
    if (findings.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    const first = findings[0];
    return { accepted: false, reason: first?.reason ?? "mutant_anchor_missing", detail: first?.detail ?? "" };
  }
  if (fixtureCase.kind === "witness" && fixtureCase.witness) {
    const result = await runWitnessCandidate(context, root, specRel, fixtureCase.witness);
    return result.ok ? { accepted: true, reason: "accepted", detail: "" } : { accepted: false, reason: result.reason, detail: result.detail };
  }
  if (fixtureCase.kind === "trace-drift" && fixtureCase.witness && fixtureCase.trace) {
    const candidate = await runWitnessCandidate(context, root, specRel, fixtureCase.witness);
    if (!candidate.ok) return { accepted: false, reason: candidate.reason, detail: candidate.detail };
    const traceFile = path.join(root, fixtureCase.trace);
    if (!existsSync(traceFile)) return { accepted: false, reason: "trace_missing", detail: fixtureCase.trace };
    const checkedIn = readFileSync(traceFile, "utf8");
    const differences = compareTraceText(checkedIn, candidate.traceText);
    if (differences.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    return { accepted: false, reason: differences[0] ?? "trace_drift", detail: fixtureCase.trace };
  }
  if (fixtureCase.kind === "host-path" && fixtureCase.trace) {
    const traceFile = path.join(root, fixtureCase.trace);
    if (!existsSync(traceFile)) return { accepted: false, reason: "trace_missing", detail: fixtureCase.trace };
    const reasons = auditTraceText(readFileSync(traceFile, "utf8"));
    if (reasons.length === 0) return { accepted: true, reason: "accepted", detail: "" };
    return { accepted: false, reason: reasons[0] ?? "host_path_unknown", detail: fixtureCase.trace };
  }
  if (fixtureCase.kind === "production-discovery") {
    const fixtureDir = path.join(root, fixtureConfig.specsDir, fixtureCase.spec ?? fixtureCase.id);
    const configPath = path.join(fixtureDir, "gate.json");
    let raw: unknown;
    try {
      raw = JSON.parse(readFileSync(configPath, "utf8"));
    } catch (error) {
      throw new FormalError(
        "fixture_config_error",
        `${configPath}: ${error instanceof Error ? error.message : String(error)}`,
      );
    }
    if (!isRecordValue(raw)) throw new FormalError("fixture_config_error", configPath);
    const specsDir = typeof raw.specsDir === "string" ? raw.specsDir : "specs/quint";
    const invariantNames = Array.isArray(raw.invariants)
      ? raw.invariants.filter((value): value is string => typeof value === "string")
      : [];
    const witnessCount = Array.isArray(raw.witnesses) ? raw.witnesses.length : 0;
    const specFiles = listQuintSpecs(fixtureDir, specsDir);
    const reasons = auditProductionGate({ specFiles, invariantNames, witnessCount });
    const detail = `${fixtureCase.spec ?? fixtureCase.id}:specs=${String(specFiles.length)},invariants=${String(invariantNames.length)},witnesses=${String(witnessCount)}`;
    if (reasons.length === 0) return { accepted: true, reason: "accepted", detail };
    return { accepted: false, reason: reasons[0] ?? "accepted", detail };
  }
  throw new FormalError("fixture_kind_unknown", fixtureCase.kind);
}
