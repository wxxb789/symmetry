import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { homedir, tmpdir } from "node:os";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import * as v from "valibot";
import { assertOk, ProcessFailure } from "./process.ts";
import type { HarnessContext, ProcessResult } from "./types.ts";

const APALACHE = "0.62.4";
const QUINT = "0.35.0";
const SPECS = "specs/quint";
const FIXTURES = "specs/quint-must-fail";
const INVARIANT_VIOLATION = 12;
const TEMPORAL_VIOLATION = 13;
const UNKNOWN_NAME = 151;
const nonempty = v.pipe(v.string(), v.nonEmpty());
const names = v.pipe(v.array(nonempty), v.nonEmpty());
const override = { id: nonempty, target: nonempty, replacement: nonempty };
const mutantSchema = v.strictObject({ ...override, invariant: nonempty });
const temporalMutantSchema = v.strictObject({ ...override, property: nonempty });
export const configSchema = v.object({
  safety: nonempty,
  witness: nonempty,
  invariants: names,
  // Quint action name -> the `lastStep.stepAction` the Control replay dispatches on.
  actions: v.pipe(v.record(nonempty, nonempty), v.minEntries(1)),
  // Witness predicate -> the error categories its shortest trace must reject with.
  witnesses: v.pipe(
    v.record(nonempty, v.pipe(v.array(nonempty), v.check((errors) => new Set(errors).size === errors.length, "duplicate error"))),
    v.minEntries(1),
  ),
  mutants: v.pipe(v.array(mutantSchema), v.nonEmpty()),
  release: v.object({
    model: nonempty,
    invariants: names,
    properties: names,
    safetyMutant: mutantSchema,
    temporalMutant: temporalMutantSchema,
  }),
});
const count = v.pipe(v.number(), v.safeInteger(), v.minValue(0));
const statsSchema = v.object({ generated: count, distinct: count, diameter: count, initial: count, queue: count });
const state = v.tuple([count, v.record(v.string(), v.unknown())]);
const traceSchema = v.object({
  vars: names,
  counterexample: v.object({ state: v.pipe(v.array(state), v.nonEmpty()), action: v.array(v.tuple([state, v.object({ name: nonempty }), state])) }),
});
const witnessState = v.tuple([count, v.object({ lastStep: v.object({ stepAction: nonempty }), lastReply: v.object({ error: v.string() }) })]);
const witnessTraceSchema = v.object({
  counterexample: v.object({ action: v.pipe(v.array(v.tuple([v.unknown(), v.object({ name: nonempty }), witnessState])), v.nonEmpty()) }),
});
const testSchema = v.object({ stage: v.literal("testing"), passed: v.array(v.string()), failed: v.array(v.string()) });

const typecheckSchema = v.object({
  modules: v.array(v.object({
    name: nonempty,
    declarations: v.array(v.object({ kind: v.string(), name: v.optional(v.string()), qualifier: v.optional(v.string()) })),
  })),
});

async function json(file: string): Promise<unknown> {
  return JSON.parse(await Bun.file(file).text());
}

async function evidence<T>(file: string, schema: v.GenericSchema<unknown, T>): Promise<T> {
  return v.parse(schema, await json(file));
}

function expectExit(result: ProcessResult, expected: number, label: string): void {
  if (result.code !== expected) throw new ProcessFailure(result, `${label} expected exit ${expected}`);
}

// Use a fresh endpoint: the Windows Apalache wrapper can exit before its JVM releases the old port.
function apalacheEndpoint(): Promise<string> {
  const { promise, resolve, reject } = Promise.withResolvers<string>();
  const server = createServer().once("error", reject).listen(0, "localhost", () => {
    const address = server.address();
    server.close((error) => {
      if (error || !address || typeof address === "string") reject(error ?? new Error("expected a TCP address"));
      else resolve(`localhost:${address.port}`);
    });
  });
  return promise;
}

/** Fails closed on an action outside the vocabulary or on rejections that differ from the witness's declaration. */
export function checkWitnessTrace(actions: Record<string, string>, witness: string, expected: string[], trace: unknown): void {
  const errors = new Set<string>();
  for (const [, { name }, [step, { lastStep, lastReply }]] of v.parse(witnessTraceSchema, trace).counterexample.action) {
    if (!Object.hasOwn(actions, name)) throw new Error(`${witness} step ${step}: unknown action ${name}`);
    if (actions[name] !== lastStep.stepAction) {
      throw new Error(`${witness} step ${step}: action ${name} is declared as ${actions[name]}, trace records ${lastStep.stepAction}`);
    }
    if (lastReply.error) errors.add(lastReply.error);
  }
  if (!isDeepStrictEqual(errors, new Set(expected))) {
    throw new Error(`${witness}: trace errors [${[...errors].join(", ")}] differ from declared [${expected.join(", ")}]`);
  }
}

/**
 * The declared vocabulary must be every action of the witness module apart from its entry points,
 * including actions no witness trace reaches. Reads the JSON written by `quint typecheck --out`.
 */
export function checkActionVocabulary(actions: Record<string, string>, module: string, typecheck: unknown): void {
  const found = v.parse(typecheckSchema, typecheck).modules.find(({ name }) => name === module);
  if (!found) throw new Error(`typecheck output has no module ${module}`);
  const modelled = found.declarations
    .flatMap(({ kind, name, qualifier }) => (kind === "def" && qualifier === "action" && name ? [name] : []))
    .filter((name) => name !== "init_w" && name !== "step_w");
  if (!isDeepStrictEqual(new Set(modelled), new Set(Object.keys(actions)))) {
    throw new Error(`${module}: modelled actions [${modelled.join(", ")}] differ from declared [${Object.keys(actions).join(", ")}]`);
  }
}

type TlcCheck = {
  module: string;
  expectedExit: number;
  deadlock?: false;
  workers?: 1;
  next?: string;
  override?: string;
} & ({ invariant: string; property?: never } | { property: string; invariant?: never });

async function runTlc(context: HarnessContext, cwd: string, jar: string, check: TlcCheck) {
  const statsFile = path.join(cwd, "stats.json");
  const traceFile = path.join(cwd, "counterexample.json");
  const meta = path.join(cwd, "states");
  for (const file of [statsFile, traceFile, meta]) rmSync(file, { force: true, recursive: true });
  const assertion = check.property ? `PROPERTY ${check.property}` : `INVARIANT ${check.invariant}`;
  writeFileSync(path.join(cwd, "Check.cfg"), ["INIT q_init", `NEXT ${check.next ?? "q_step"}`, assertion, check.override ?? ""].join("\n"));
  const result = await context.run("java", [
    "-Xmx4096m", "-XX:+UseParallelGC", "-XX:+ExitOnOutOfMemoryError", `-Djava.io.tmpdir=${cwd}`,
    "-cp", jar, "tlc2.TLC", "-workers", String(check.workers ?? "auto"), "-metadir", meta,
    ...(check.deadlock === false ? ["-deadlock"] : []),
    "-config", "Check.cfg", "-postCondition", "SymmetryPost!WriteStats", "-dumpTrace", "json", traceFile, check.module,
  ], { cwd, timeoutMs: 900_000 });
  expectExit(result, check.expectedExit, `${check.module}/${assertion}`);
  if (check.expectedExit === INVARIANT_VIOLATION || check.expectedExit === TEMPORAL_VIOLATION) {
    const trace = await json(traceFile);
    const checked = v.parse(traceSchema, trace);
    return { detail: `exit ${check.expectedExit}, counterexample length ${checked.counterexample.state.length}`, trace, traceFile };
  }
  if (check.expectedExit !== 0) return { detail: `exit ${check.expectedExit}` };
  const stats = await evidence(statsFile, statsSchema);
  if (!stats.initial || !stats.distinct || stats.queue) throw new Error(`${assertion}: TLC did not complete a nonempty search`);
  return { detail: `exit 0, generated=${stats.generated} distinct=${stats.distinct} depth=${stats.diameter}` };
}

function extension(cwd: string, name: string, base: string, ...definitions: string[]) {
  writeFileSync(path.join(cwd, `${name}.tla`), [`---- MODULE ${name} ----`, `EXTENDS ${base}`, ...definitions, "====", ""].join("\n"));
  return name;
}

function mutantCheck(cwd: string, spec: string, mutant: v.InferOutput<typeof mutantSchema | typeof temporalMutantSchema>): TlcCheck {
  const module = extension(cwd, `MC_${mutant.id.replaceAll("-", "_")}`, spec, mutant.replacement);
  const override = `CONSTANT ${mutant.target} <- Mut`;
  return "property" in mutant
    ? { module, property: mutant.property, expectedExit: TEMPORAL_VIOLATION, override }
    : { module, invariant: mutant.invariant, expectedExit: INVARIANT_VIOLATION, override };
}

export async function runFormal(context: HarnessContext, record: (detail: string) => void): Promise<void> {
  const { root, platform } = context;
  const cwd = mkdtempSync(path.join(tmpdir(), "symmetry-formal-"));
  try {
    const quint = path.join(root, "node_modules", ".bin", platform === "win32" ? "quint.cmd" : "quint");
    const installation = path.join(root, "node_modules", "@informalsystems", "quint", "package.json");
    await evidence(installation, v.object({ version: v.literal(QUINT) }));
    const tool = (args: string[], outputFile?: string) =>
      context.run(quint, args, { cwd, timeoutMs: 180_000, ...(outputFile ? { outputFile } : {}) });
    // Java's own exit status enforces the version/vendor, without reading -version text.
    writeFileSync(path.join(cwd, "CheckJava.java"), `void main() {
      if (Runtime.version().feature() != 25 || !"Eclipse Adoptium".equals(System.getProperty("java.vendor"))) System.exit(1);
    }`);
    assertOk(await context.run("java", ["--source", "25", "CheckJava.java"], { cwd, timeoutMs: 60_000 }), "Temurin JDK 25");
    const cfg = await evidence(path.join(root, SPECS, "gate.json"), configSchema);
    for (const file of readdirSync(path.join(root, SPECS))) {
      if (!file.endsWith(".qnt")) continue;
      const spec = path.join(root, SPECS, file);
      assertOk(await tool(["typecheck", spec]), file);
      const output = path.join(cwd, "tests.json");
      rmSync(output, { force: true });
      assertOk(await tool(["test", spec, `--out=${output}`]), file);
      const tests = await evidence(output, testSchema);
      record(`${file}: typecheck and test exit 0, stage=${tests.stage}, ${tests.passed.length} tests passed`);
      if (file === `${cfg.witness}.qnt`) {
        // A second run: `--out` suppresses the diagnostics the plain typecheck above reports.
        const typecheck = path.join(cwd, "typecheck.json");
        assertOk(await tool(["typecheck", spec, `--out=${typecheck}`]), file);
        checkActionVocabulary(cfg.actions, cfg.witness, await json(typecheck));
      }
    }
    const compile = async (folder: string, module: string, init: string, step: string) => {
      const output = path.join(cwd, `${module}.tla`);
      const args = ["compile", path.join(root, folder, `${module}.qnt`), "--target=tlaplus", "--verbosity=0",
        `--apalache-version=${APALACHE}`, `--server-endpoint=${await apalacheEndpoint()}`, `--init=${init}`, `--step=${step}`];
      // Quint's TLA+ target is an output stream, distinct from its --out JSON.
      // Write it directly to TLC's input file; do not inspect or reframe it.
      assertOk(await tool(args, output), module);
    };
    const jar = path.join(context.env.QUINT_HOME || path.join(homedir(), ".quint"), `apalache-dist-${APALACHE}`, "apalache", "lib", "apalache.jar");
    writeFileSync(path.join(cwd, "SymmetryPost.tla"), '---- MODULE SymmetryPost ----\nEXTENDS TLC, Json\nWriteStats == JsonSerialize("stats.json", TLCGet("stats"))\n====\n');
    const check = async (spec: TlcCheck) => {
      const result = await runTlc(context, cwd, jar, spec);
      record(`${spec.module}/${spec.invariant ?? spec.property}: ${result.detail}`);
      return result;
    };

    await compile(SPECS, cfg.safety, "init", "step");
    const init = extension(cwd, "MC_ClockInit", cfg.safety, "ClockStartsAtZero == clock = 0", "NoStep == q_step /\\ FALSE");
    await check({ module: init, invariant: "ClockStartsAtZero", next: "NoStep", expectedExit: 0, deadlock: false, workers: 1 });
    for (const mutant of cfg.mutants) await check(mutantCheck(cwd, cfg.safety, mutant));
    await check({ module: cfg.safety, property: "EventuallyClearsStoppedRun", expectedExit: TEMPORAL_VIOLATION });

    await compile(SPECS, cfg.witness, "init_w", "step_w");
    const snapshots = path.join(root, SPECS, "traces");
    const output = context.env.SYMMETRY_TLC_TRACE_OUTPUT;
    if (output) mkdirSync(output, { recursive: true });
    const drift = new Set(readdirSync(snapshots).filter((file) => file.endsWith(".json")));
    const witnesses = Object.entries(cfg.witnesses);
    for (const [witness] of witnesses) {
      const module = extension(cwd, `MC_${witness}`, cfg.witness, `NotReached == ~${witness}`);
      const spec: TlcCheck = { module, invariant: "NotReached", expectedExit: INVARIANT_VIOLATION, deadlock: false, workers: 1 };
      const { trace, traceFile } = await check(spec);
      const name = `${witness}.tlc.json`;
      const snapshot = path.join(snapshots, name);
      if (existsSync(snapshot) && isDeepStrictEqual(trace, await json(snapshot))) drift.delete(name);
      else drift.add(name);
      if (output && traceFile) copyFileSync(traceFile, path.join(output, name));
    }
    if (drift.size) throw new Error(`BFS JSON trace drift: ${[...drift].sort().join(", ")}`);
    // No drift: the checked-in traces are exactly the declared witnesses' traces.
    for (const [witness, expected] of witnesses) {
      checkWitnessTrace(cfg.actions, witness, expected, await json(path.join(snapshots, `${witness}.tlc.json`)));
    }
    record(`witness vocabulary: ${witnesses.length} traces match declared actions and errors`);

    const fixture = "reachable_violation";
    await compile(FIXTURES, fixture, "init", "step");
    await check({ module: fixture, invariant: "Safety", expectedExit: INVARIANT_VIOLATION, workers: 1 });
    await check({ module: fixture, invariant: "UnknownInvariant", expectedExit: UNKNOWN_NAME, workers: 1 });
    const unreachable = extension(cwd, "MC_Unreachable", fixture, "NotReached == ~NeverTarget");
    await check({ module: unreachable, invariant: "NotReached", expectedExit: 0, deadlock: false, workers: 1 });
    await check({ ...mutantCheck(cwd, fixture, { id: "fixture", invariant: "Bound", target: "Limit", replacement: "Mut == 3" }), deadlock: false, workers: 1 });
    const testOut = path.join(cwd, "failing-test.json");
    const test = await tool(["test", path.join(root, FIXTURES, "failing_test.qnt"), `--out=${testOut}`]);
    expectExit(test, 1, "failing Quint test fixture");
    const control = await evidence(testOut, testSchema);
    if (!isDeepStrictEqual(control.failed, ["failingTest"])) throw new Error("Quint fixture did not fail only failingTest");
    record("failing Quint test: exit 1, stage=testing");

    for (const invariant of cfg.invariants) await check({ module: cfg.safety, invariant, expectedExit: 0 });

    const release = cfg.release;
    await compile(SPECS, release.model, "init", "step");
    for (const invariant of release.invariants) {
      await check({ module: release.model, invariant, expectedExit: 0, workers: 1 });
    }
    for (const property of release.properties) {
      await check({ module: release.model, property, expectedExit: 0, workers: 1 });
    }
    const releaseOutput = output && path.join(output, "release-seam");
    if (releaseOutput) mkdirSync(releaseOutput, { recursive: true });
    for (const mutant of [release.safetyMutant, release.temporalMutant]) {
      const { traceFile } = await check({ ...mutantCheck(cwd, release.model, mutant), workers: 1 });
      if (releaseOutput && traceFile) copyFileSync(traceFile, path.join(releaseOutput, `${mutant.id}.tlc.json`));
    }
  } finally {
    rmSync(cwd, { recursive: true, force: true });
  }
}
