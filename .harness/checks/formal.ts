import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  auditMutantLimits,
  auditProductionNonVacuity,
  extractInvariants,
  listQuintSpecs,
  loadFixtureConfig,
  loadFormalConfig,
} from "../lib/formal-config.ts";
import type { FixtureCase, FixtureConfig, FormalConfig } from "../lib/formal-config.ts";
import {
  FormalError,
  checkMutant,
  checkToolchain,
  checkWitness,
  requireToolchain,
  runQuintTests,
  runQuintTypecheck,
  runTlcSafety,
  verifyExecutableClockSchedule,
} from "../lib/formal.ts";
import { runFixtureCase } from "../lib/formal-fixtures.ts";
import type { Check, CheckResult } from "../lib/types.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const REQUIRED_FIXTURE_REASONS = [
  "invariant_violation",
  "deadlock",
  "test_failure",
  "clock_schedule_mismatch",
  "mutant_survived",
  "mutant_typecheck_failed",
  "counterexample_missing_target",
  "mutant_anchor_missing",
  "witness_unreached",
  "trace_drift",
  "host_path_absolute",
  "host_path_drive_letter",
  "host_path_backslash",
  "host_path_file_uri",
  "no_production_spec",
  "no_production_invariant",
  "no_production_witness",
] as const;

let formalConfig: FormalConfig | null = null;
let fixtureConfig: FixtureConfig | null = null;
let configError = "";

try {
  formalConfig = loadFormalConfig(ROOT);
  fixtureConfig = loadFixtureConfig(ROOT);
} catch (error) {
  configError = error instanceof Error ? error.message : String(error);
}

const unmutatedWallMs = new Map<string, number>();

function baselineKey(root: string, configurationId: string): string {
  return `${root}::${configurationId}`;
}

function slug(value: string): string {
  return value
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/[^A-Za-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .toLowerCase();
}

function formatSpecList(specs: readonly string[], config: FormalConfig): string {
  return specs.map((spec) => spec.slice(config.specsDir.length + 1)).join(", ");
}

function buildSpecRunCheck(
  config: FormalConfig,
  options: {
    id: string;
    title: string;
    failureReason: string;
    verb: string;
    runner: typeof runQuintTypecheck;
  },
): Check {
  return {
    id: options.id,
    title: options.title,
    group: "formal",
    async run(context): Promise<CheckResult> {
      await requireToolchain(context, config);
      const specs = listQuintSpecs(context.root, config.specsDir);
      if (specs.length === 0) throw new FormalError("no_production_spec", config.specsDir);
      const failures: string[] = [];
      for (const specRel of specs) {
        const result = await options.runner(context, context.root, specRel);
        if (!result.ok) failures.push(`${specRel}: ${result.reason}: ${result.detail}`);
      }
      if (failures.length > 0) throw new FormalError(options.failureReason, failures.join("; "));
      return {
        status: "PASS",
        detail: `quint ${options.verb} ${String(specs.length)} specs: ${formatSpecList(specs, config)}`,
      };
    },
  };
}

function buildWitnessChecks(config: FormalConfig): Check[] {
  return config.configurations.flatMap((configuration) =>
    configuration.witnesses.map((witness) => ({
      id: `formal.witness.${slug(configuration.id)}.${slug(witness.name)}`,
      title: `witness ${witness.name} (${configuration.id})`,
      group: "formal",
      async run(context): Promise<CheckResult> {
        await requireToolchain(context, config);
        const result = await checkWitness(context, context.root, config, configuration, witness);
        if (!result.ok) throw new FormalError(result.reason, result.detail);
        return {
          status: "PASS",
          detail:
            `config=${configuration.id} witness=${witness.name} seed=${String(witness.seed)} ` +
            `maxSteps=${String(witness.maxSteps)} heldStep=${String(result.heldStep)} trace=${witness.trace}`,
        };
      },
    })),
  );
}

function buildMutantChecks(config: FormalConfig): Check[] {
  return config.configurations.flatMap((configuration) =>
    configuration.mutants.map((mutant) => ({
      id: `formal.mutant.${slug(configuration.id)}.${slug(mutant.id)}`,
      title: `mutant ${mutant.id} (${mutant.invariant}, ${configuration.id})`,
      group: "formal",
      async run(context): Promise<CheckResult> {
        await requireToolchain(context, config);
        const wallMs = unmutatedWallMs.get(baselineKey(context.root, configuration.id));
        if (wallMs === undefined) {
          throw new FormalError("unmutated_tlc_not_measured", "verify check did not record an unmutated TLC baseline");
        }
        const violation = auditMutantLimits([mutant], wallMs)[0];
        if (violation) throw new FormalError(violation.reason, violation.detail);
        const result = await checkMutant(
          context,
          context.root,
          path.posix.join(config.specsDir, configuration.safetySpec),
          mutant,
          config.toolchain.apalacheVersion,
        );
        if (!result.ok) throw new FormalError(result.reason, result.detail);
        return {
          status: "PASS",
          detail:
            `config=${configuration.id} invariant=${mutant.invariant} mutant=${mutant.id} checker=${result.checker} ` +
            `counterexample_depth=${String(result.depth)}` +
            (result.tlcExceeded ? ` tlc_exceeded=${result.exceededLimit}` : ""),
        };
      },
    })),
  );
}

function buildFixtureChecks(config: FormalConfig, fixtures: FixtureConfig): Check[] {
  return fixtures.cases.map((fixtureCase: FixtureCase) => ({
    id: `formal.fixture.${slug(fixtureCase.id)}`,
    title: `fixture ${fixtureCase.id}`,
    group: "formal",
    async run(context): Promise<CheckResult> {
      await requireToolchain(context, config);
      const outcome = await runFixtureCase(context, context.root, fixtures, fixtureCase, config.toolchain.apalacheVersion);
      if (outcome.accepted) {
        throw new FormalError("fixture_accepted", `fixture ${fixtureCase.id} was accepted`);
      }
      if (outcome.reason !== fixtureCase.expectedReason) {
        throw new FormalError(
          "fixture_wrong_reason",
          `fixture ${fixtureCase.id} expected ${fixtureCase.expectedReason} got ${outcome.reason}` +
            (outcome.detail ? ` (${outcome.detail})` : ""),
        );
      }
      return {
        status: "PASS",
        detail: `fixture=${fixtureCase.id} rejected reason=${outcome.reason}`,
      };
    },
  }));
}

function buildChecks(): Check[] {
  if (!formalConfig) {
    return [
      {
        id: "formal.config",
        title: "formal gate configuration",
        group: "formal",
        run() {
          throw new FormalError("formal_config_error", configError);
        },
      },
    ];
  }
  const config = formalConfig;
  const checks: Check[] = [
    {
      id: "formal.toolchain",
      title: "pinned Quint and Temurin JDK 25 toolchain",
      group: "formal",
      async run(context): Promise<CheckResult> {
        const status = await checkToolchain(context, config);
        return status.ok ? { status: "PASS", detail: status.detail } : { status: "FAIL", detail: status.detail };
      },
    },
    {
      id: "formal.non-vacuity",
      title: "production spec, invariants, witnesses, anchors and bounds are present",
      group: "formal",
      async run(context): Promise<CheckResult> {
        await requireToolchain(context, config);
        const audit = auditProductionNonVacuity(context.root, config);
        if (!audit.ok) throw new FormalError(audit.reason, audit.detail);
        const clockDetails: string[] = [];
        for (const configuration of config.configurations) {
          const safetyRel = path.posix.join(config.specsDir, configuration.safetySpec);
          const clockCheck = await verifyExecutableClockSchedule(
            context,
            context.root,
            safetyRel,
            config.toolchain.apalacheVersion,
          );
          if (!clockCheck.ok) throw new FormalError(clockCheck.reason, clockCheck.detail);
          clockDetails.push(clockCheck.detail);
        }
        return { status: "PASS", detail: `${audit.detail} | clock=${clockDetails.join("; ")}` };
      },
    },
    buildSpecRunCheck(config, {
      id: "formal.specs.typecheck",
      title: "quint typecheck passes for every specification under specs/quint",
      failureReason: "typecheck_failed",
      verb: "typecheck",
      runner: runQuintTypecheck,
    }),
    buildSpecRunCheck(config, {
      id: "formal.specs.tests",
      title: "quint test passes for every specification under specs/quint",
      failureReason: "test_failure",
      verb: "test",
      runner: runQuintTests,
    }),
    ...config.configurations.map((configuration): Check => ({
      id: `formal.verify.tlc.${slug(configuration.id)}`,
      title: `exhaustive TLC verifies ${configuration.id} safety invariants`,
      group: "formal",
      async run(context): Promise<CheckResult> {
        await requireToolchain(context, config);
        const safetyRel = path.posix.join(config.specsDir, configuration.safetySpec);
        const invariants = extractInvariants(readFileSync(path.join(context.root, safetyRel), "utf8"));
        if (invariants.length === 0) throw new FormalError("no_production_invariant", safetyRel);
        const result = await runTlcSafety(context, context.root, safetyRel, config.toolchain.apalacheVersion, {
          expectedInvariants: configuration.invariants,
          timeoutMs: 900000,
          requireQuintVerify: true,
          checkClockEdges: true,
        });
        if (!result.ok) throw new FormalError(result.reason, result.detail);
        unmutatedWallMs.set(baselineKey(context.root, configuration.id), result.tlcWallMs);
        return {
          status: "PASS",
          detail:
            `config=${configuration.id} invariants=${String(result.invariants.length)} [${result.invariants.join(", ")}] ` +
            `states_generated=${String(result.statesGenerated)} distinct=${String(result.distinctStates)} ` +
            `depth=${String(result.depth)} tlc=${String(result.tlcSeconds)}s ` +
            `quint_verify_wall=${(result.quintVerifyWallMs / 1000).toFixed(1)}s ` +
            `tlc_wall=${(result.tlcWallMs / 1000).toFixed(1)}s wall=${(result.wallMs / 1000).toFixed(1)}s ` +
            `quint_verify=tlc clock_edges=verified no_step_cap=true deadlock_check=enabled`,
        };
      },
    })),
    ...buildWitnessChecks(config),
    ...buildMutantChecks(config),
    {
      id: "formal.fixtures.contract",
      title: "must-fail fixture suite covers every required rejection",
      group: "formal",
      async run(context): Promise<CheckResult> {
        await requireToolchain(context, config);
        if (!fixtureConfig) throw new FormalError("fixture_config_error", configError);
        const reasons = new Set(fixtureConfig.cases.map((entry) => entry.expectedReason));
        const missing = REQUIRED_FIXTURE_REASONS.filter((reason) => !reasons.has(reason));
        if (missing.length > 0) throw new FormalError("fixture_reason_missing", missing.join(","));
        return {
          status: "PASS",
          detail: `fixture cases=${String(fixtureConfig.cases.length)} required reasons=${String(REQUIRED_FIXTURE_REASONS.length)}`,
        };
      },
    },
  ];
  if (fixtureConfig) {
    checks.push(...buildFixtureChecks(config, fixtureConfig));
  } else {
    checks.push({
      id: "formal.fixture.config",
      title: "must-fail fixture configuration",
      group: "formal",
      run() {
        throw new FormalError("fixture_config_error", configError);
      },
    });
  }
  return checks;
}

const formalChecks: Check[] = buildChecks();

export default formalChecks;
