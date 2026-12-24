import { readFileSync, renameSync, writeFileSync } from "node:fs";
import path from "node:path";
import { check } from "./assert.ts";

export const REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV = "CUTOVER_ALLOW_API_ONLY_CONTROL_IMAGE";
export const REHEARSAL_IMAGE_VARIANT_LABEL = "dev.symmetry.rehearsal.image_variant";
export type ControlImageVariant = "canonical" | "api-only-fallback";

export interface ControlImageBuildReceipt {
  readonly tag: string;
  readonly imageId: string;
  readonly commit: string;
  readonly variant: ControlImageVariant;
}

export const REHEARSAL_NON_ACCEPTANCE_EXIT_CODE = 3;

export interface RehearsalAcceptanceAssessment {
  readonly acceptance: boolean;
  readonly dirty: boolean;
  readonly fallbackOptIn: boolean;
  readonly fallbackImages: readonly string[];
  readonly nonAcceptanceReasons: readonly string[];
  readonly verdictLabel: "PASS" | "NON-ACCEPTANCE";
}

export interface RehearsalRunReceipt {
  readonly schema_version: 1;
  readonly completed: boolean;
  readonly acceptance: boolean;
  readonly verdict: "PASS" | "NON-ACCEPTANCE" | "FAILED";
  readonly failure_reason?: string;
  readonly dirty: boolean;
  readonly api_only_fallback_opt_in: boolean;
  readonly fallback_images: readonly string[];
  readonly non_acceptance_reasons: readonly string[];
  readonly commits: {
    readonly legacy: string;
    readonly bridge: string;
    readonly candidate: string;
  };
  readonly control_images: Readonly<Record<string, ControlImageBuildReceipt>>;
  readonly image_ids: RehearsalImageIds | null;
  readonly elapsed_ms: number;
}

export interface RehearsalImageIds {
  readonly legacyControl: string;
  readonly legacyDaemon: string;
  readonly bridgeControl: string;
  readonly bridgeDaemon: string;
  readonly candidateControl: string;
  readonly combinedCandidateControl: string;
}

export interface DockerCommandResult {
  readonly code: number;
  readonly stdout: string;
  readonly stderr: string;
}

export type RunDockerCommand = (
  command: string,
  args: readonly string[],
  options?: { readonly cwd?: string; readonly timeoutMs?: number },
) => Promise<DockerCommandResult>;

export function isApiOnlyFallbackOptedIn(env: Readonly<Record<string, string | undefined>> = process.env): boolean {
  return env[REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV] === "1";
}

export function stripPortalStageForApiOnlyFallback(dockerfileContent: string, srcLabel: string): string {
  const buildStageStart = dockerfileContent.indexOf("FROM ${ELIXIR_IMAGE} AS build");
  check(buildStageStart >= 0, `control.Dockerfile in ${srcLabel} missing ELIXIR_IMAGE build stage`);
  const header = dockerfileContent.slice(0, buildStageStart);
  const elixirArg = /^ARG\s+ELIXIR_IMAGE=.*$/m.exec(header)?.[0];
  const runtimeArg = /^ARG\s+RUNTIME_IMAGE=.*$/m.exec(header)?.[0];
  check(elixirArg !== undefined, `control.Dockerfile in ${srcLabel} missing ARG ELIXIR_IMAGE`);
  check(runtimeArg !== undefined, `control.Dockerfile in ${srcLabel} missing ARG RUNTIME_IMAGE`);
  return (
    "# syntax=docker/dockerfile:1\n" +
    `${elixirArg}\n` +
    `${runtimeArg}\n\n` +
    dockerfileContent
      .slice(buildStageStart)
      .replace(
        "COPY --from=frontend /workspace/control/priv/static/portal/ ./priv/static/portal/",
        "RUN mkdir -p ./priv/static/portal",
      )
  );
}

export function assessRehearsalAcceptance(input: {
  readonly dirty?: boolean;
  readonly fallbackOptIn: boolean;
  readonly controlImages: Readonly<Record<string, ControlImageBuildReceipt>>;
}): RehearsalAcceptanceAssessment {
  const dirty = input.dirty === true;
  const fallbackImages = Object.entries(input.controlImages)
    .filter(([, receipt]) => receipt.variant !== "canonical")
    .map(([role, receipt]) => `${role}:${receipt.tag}`);
  const nonAcceptanceReasons: string[] = [];
  if (dirty) nonAcceptanceReasons.push("dirty_worktree");
  if (input.fallbackOptIn) nonAcceptanceReasons.push("api_only_fallback_opt_in");
  if (fallbackImages.length > 0) nonAcceptanceReasons.push("api_only_fallback_image");
  const acceptance = nonAcceptanceReasons.length === 0;
  return {
    acceptance,
    dirty,
    fallbackOptIn: input.fallbackOptIn,
    fallbackImages,
    nonAcceptanceReasons,
    verdictLabel: acceptance ? "PASS" : "NON-ACCEPTANCE",
  };
}

export function formatRehearsalVerdictBanner(input: {
  readonly assessment: RehearsalAcceptanceAssessment;
  readonly elapsedMs: number;
  readonly legacyCommit: string;
  readonly bridgeCommit: string;
  readonly candidateCommit: string;
  readonly imageIds: RehearsalImageIds;
  readonly details: string;
}): string {
  const { assessment, elapsedMs, legacyCommit, bridgeCommit, candidateCommit, imageIds, details } = input;
  if (assessment.acceptance) {
    return (
      `PASS in ${String(elapsedMs)}ms — canonical_control_images=all ` +
      `legacy=${legacyCommit} (${imageIds.legacyControl}) -> bridge=${bridgeCommit} (${imageIds.bridgeControl}) -> ` +
      `combined=${imageIds.combinedCandidateControl} -> candidate=${candidateCommit} (${imageIds.candidateControl}) (${details})`
    );
  }
  const reasons = assessment.nonAcceptanceReasons.join(",");
  return (
    `NON-ACCEPTANCE (${reasons}) in ${String(elapsedMs)}ms — NOT CANDIDATE ACCEPTANCE; ` +
    `dirty=${String(assessment.dirty)} api_only_fallback_opt_in=${String(assessment.fallbackOptIn)} fallback_image_count=${String(assessment.fallbackImages.length)} ` +
    `legacy=${legacyCommit} (${imageIds.legacyControl}) -> bridge=${bridgeCommit} (${imageIds.bridgeControl}) -> ` +
    `combined=${imageIds.combinedCandidateControl} -> candidate=${candidateCommit} (${imageIds.candidateControl}) (${details})`
  );
}

export function buildRehearsalRunReceipt(input: {
  readonly assessment: RehearsalAcceptanceAssessment;
  readonly completed: boolean;
  readonly failureReason?: string;
  readonly elapsedMs: number;
  readonly legacyCommit: string;
  readonly bridgeCommit: string;
  readonly candidateCommit: string;
  readonly controlImages: Readonly<Record<string, ControlImageBuildReceipt>>;
  readonly imageIds: RehearsalImageIds | null;
}): RehearsalRunReceipt {
  const acceptance = input.completed && input.assessment.acceptance;
  const verdict: RehearsalRunReceipt["verdict"] = !input.completed
    ? "FAILED"
    : acceptance
      ? "PASS"
      : "NON-ACCEPTANCE";
  return {
    schema_version: 1,
    completed: input.completed,
    acceptance,
    verdict,
    ...(input.failureReason ? { failure_reason: input.failureReason } : {}),
    dirty: input.assessment.dirty,
    api_only_fallback_opt_in: input.assessment.fallbackOptIn,
    fallback_images: [...input.assessment.fallbackImages],
    non_acceptance_reasons: [...input.assessment.nonAcceptanceReasons],
    commits: {
      legacy: input.legacyCommit,
      bridge: input.bridgeCommit,
      candidate: input.candidateCommit,
    },
    control_images: input.controlImages,
    image_ids: input.imageIds,
    elapsed_ms: input.elapsedMs,
  };
}

export function writeRehearsalReceiptAtomic(receiptPath: string, receipt: RehearsalRunReceipt): void {
  const tmpPath = `${receiptPath}.tmp-${String(process.pid)}`;
  writeFileSync(tmpPath, `${JSON.stringify(receipt, null, 2)}\n`);
  renameSync(tmpPath, receiptPath);
}

export interface RehearsalRunCommits {
  readonly legacyCommit: string;
  readonly bridgeCommit: string;
  readonly candidateCommit: string;
}

export interface RehearsalCompletedOutcome {
  readonly assessment: RehearsalAcceptanceAssessment;
  readonly commits: RehearsalRunCommits;
  readonly controlImages: Readonly<Record<string, ControlImageBuildReceipt>>;
  readonly imageIds: RehearsalImageIds;
  readonly details: string;
}

export interface RehearsalPartialArtifacts {
  readonly assessment: RehearsalAcceptanceAssessment;
  readonly commits: RehearsalRunCommits;
  readonly controlImages: Readonly<Record<string, ControlImageBuildReceipt>>;
  readonly imageIds: RehearsalImageIds;
}

export async function executeRehearsalLifecycle(input: {
  readonly receiptOut: string;
  readonly started: number;
  readonly fallbackDirty: boolean;
  readonly fallbackOptIn: boolean;
  readonly initialCommits: RehearsalRunCommits;
  readonly clearStaleReceipt: (receiptPath: string) => void;
  readonly resolveCommits: () => Promise<RehearsalRunCommits>;
  readonly enforceCleanWorktree: () => Promise<void>;
  readonly allocateScratch: () => string;
  readonly runBody: (
    tempRoot: string,
    commits: RehearsalRunCommits,
    onArtifactsReady: (partial: RehearsalPartialArtifacts) => void,
  ) => Promise<RehearsalCompletedOutcome>;
  readonly cleanupTopology: () => Promise<void>;
  readonly cleanupScratch: (tempRoot: string) => void;
  readonly logStep: (message: string) => void;
}): Promise<{ readonly exitCode: number }> {
  input.clearStaleReceipt(input.receiptOut);
  let activeTempRoot: string | null = null;
  let resolvedCommits: RehearsalRunCommits = input.initialCommits;
  let worktreeDirty = input.fallbackDirty;
  const state: { partialArtifacts: RehearsalPartialArtifacts | null } = { partialArtifacts: null };
  let completedOutcome: RehearsalCompletedOutcome | null = null;
  let failureReason = "";
  try {
    resolvedCommits = await input.resolveCommits();
    try {
      await input.enforceCleanWorktree();
    } catch (cleanErr) {
      worktreeDirty = true;
      throw cleanErr;
    }
    const tempRoot = input.allocateScratch();
    activeTempRoot = tempRoot;
    completedOutcome = await input.runBody(tempRoot, resolvedCommits, (partial) => {
      state.partialArtifacts = partial;
    });
    await input.cleanupTopology();
    const scratchToClean = tempRoot;
    activeTempRoot = null;
    input.cleanupScratch(scratchToClean);
    const elapsedMs = Date.now() - input.started;
    writeRehearsalReceiptAtomic(
      input.receiptOut,
      buildRehearsalRunReceipt({
        assessment: completedOutcome.assessment,
        completed: true,
        elapsedMs,
        legacyCommit: completedOutcome.commits.legacyCommit,
        bridgeCommit: completedOutcome.commits.bridgeCommit,
        candidateCommit: completedOutcome.commits.candidateCommit,
        controlImages: completedOutcome.controlImages,
        imageIds: completedOutcome.imageIds,
      }),
    );
    input.logStep(`wrote rehearsal receipt artifact to ${input.receiptOut}`);
    input.logStep(
      formatRehearsalVerdictBanner({
        assessment: completedOutcome.assessment,
        elapsedMs,
        legacyCommit: completedOutcome.commits.legacyCommit,
        bridgeCommit: completedOutcome.commits.bridgeCommit,
        candidateCommit: completedOutcome.commits.candidateCommit,
        imageIds: completedOutcome.imageIds,
        details: completedOutcome.details,
      }),
    );
    return {
      exitCode: completedOutcome.assessment.acceptance ? 0 : REHEARSAL_NON_ACCEPTANCE_EXIT_CODE,
    };
  } catch (error) {
    failureReason = error instanceof Error ? error.message : String(error);
    const partial = state.partialArtifacts;
    const receiptCommits = partial?.commits ?? resolvedCommits;
    await input.cleanupTopology().catch(() => undefined);
    if (activeTempRoot !== null) {
      const scratchToClean = activeTempRoot;
      activeTempRoot = null;
      try {
        input.cleanupScratch(scratchToClean);
      } catch {
        // Best-effort scratch cleanup after a prior failure so the original error propagates.
      }
    }
    const fallbackAssessment =
      partial?.assessment ??
      assessRehearsalAcceptance({
        dirty: worktreeDirty,
        fallbackOptIn: input.fallbackOptIn,
        controlImages: {},
      });
    try {
      writeRehearsalReceiptAtomic(
        input.receiptOut,
        buildRehearsalRunReceipt({
          assessment: fallbackAssessment,
          completed: false,
          failureReason: failureReason || "rehearsal aborted before completion",
          elapsedMs: Date.now() - input.started,
          legacyCommit: receiptCommits.legacyCommit,
          bridgeCommit: receiptCommits.bridgeCommit,
          candidateCommit: receiptCommits.candidateCommit,
          controlImages: partial?.controlImages ?? {},
          imageIds: partial?.imageIds ?? null,
        }),
      );
      input.logStep(`wrote FAILED rehearsal receipt artifact to ${input.receiptOut}`);
    } catch (receiptError) {
      input.logStep(
        `failed to write FAILED rehearsal receipt to ${input.receiptOut}: ${receiptError instanceof Error ? receiptError.message : String(receiptError)}`,
      );
    }
    throw error;
  }
}

export function formatNonAcceptanceWarning(assessment: RehearsalAcceptanceAssessment): string {
  return (
    `WARNING: running in NON-ACCEPTANCE mode (reasons=[${assessment.nonAcceptanceReasons.join(",")}] ` +
    `fallback_image_count=${String(assessment.fallbackImages.length)}); NOT candidate acceptance`
  );
}

function hasDockerName<Field extends "Names" | "Name">(row: unknown, field: Field): row is Record<Field, string> {
  return typeof row === "object" && row !== null && !Array.isArray(row) &&
    typeof (row as Record<string, unknown>)[field] === "string";
}

function dockerListProvesAbsent(
  result: DockerCommandResult,
  field: "Names" | "Name",
  matches: (name: string) => boolean,
): boolean {
  if (result.code !== 0) return false;
  try {
    return result.stdout.split("\n").every((line) => {
      if (!line.trim()) return true;
      const row: unknown = JSON.parse(line);
      return hasDockerName(row, field) && !matches(row[field]);
    });
  } catch (error) {
    if (error instanceof SyntaxError) return false;
    throw error;
  }
}

export async function cleanupRehearsalDockerResources(input: {
  readonly containers: readonly string[];
  readonly networkName: string;
  readonly runDocker: RunDockerCommand;
}): Promise<void> {
  const failures: string[] = [];
  for (const container of input.containers) {
    const rmRes = await input.runDocker("docker", ["rm", "-f", container], { timeoutMs: 60_000 });
    if (rmRes.code !== 0) {
      const listed = await input.runDocker("docker", ["container", "ls", "-a", "--format", "json"], { timeoutMs: 15_000 });
      if (!dockerListProvesAbsent(listed, "Names", (names) =>
        names.split(",").some((entry) => {
          const name = entry.trim();
          return (name.startsWith("/") ? name.slice(1) : name) === container;
        }),
      )) {
        const errText = `${rmRes.stderr}\n${rmRes.stdout}`.trim();
        failures.push(`rm ${container} (exit ${String(rmRes.code)}): ${errText || "unknown error"}`);
      }
    }
  }
  const netRes = await input.runDocker("docker", ["network", "rm", input.networkName], { timeoutMs: 30_000 });
  if (netRes.code !== 0) {
    const listed = await input.runDocker("docker", ["network", "ls", "--format", "json"], { timeoutMs: 15_000 });
    if (!dockerListProvesAbsent(listed, "Name", (name) => name === input.networkName)) {
      const errText = `${netRes.stderr}\n${netRes.stdout}`.trim();
      failures.push(`network rm ${input.networkName} (exit ${String(netRes.code)}): ${errText || "unknown error"}`);
    }
  }
  if (failures.length > 0) {
    throw new Error(`rehearsal topology cleanup failed: ${failures.join("; ")}`);
  }
}

export async function runControlImageBuildWithGuard(input: {
  readonly srcDir: string;
  readonly tag: string;
  readonly commitLabel: string;
  readonly tempRoot: string;
  readonly allowApiOnlyFallback: boolean;
  readonly runDocker: RunDockerCommand;
  readonly logStep: (message: string) => void;
}): Promise<ControlImageVariant> {
  const direct = await input.runDocker(
    "docker",
    [
      "build",
      "-f",
      "docker/control.Dockerfile",
      "--label",
      `dev.symmetry.rehearsal.commit=${input.commitLabel}`,
      "--label",
      `${REHEARSAL_IMAGE_VARIANT_LABEL}=canonical`,
      "-t",
      input.tag,
      ".",
    ],
    {
      cwd: input.srcDir,
      timeoutMs: 1_800_000,
    },
  );
  if (direct.code === 0) return "canonical";

  if (!input.allowApiOnlyFallback) {
    const tail = (direct.stderr || direct.stdout).trim().split(/\r?\n/).slice(-12).join("\n");
    throw new Error(
      `canonical Control image build failed for ${input.tag} (exit ${String(direct.code)}); ` +
        `rehearsal fails closed by default. Set ${REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV}=1 ONLY for explicit non-acceptance local API-only runs.\n${tail}`,
    );
  }

  // Explicit opt-in non-acceptance fallback when the container network cannot build
  // the canonical static portal stage: omit only the browser bundle stage and stamp
  // the image + artifacts as `api-only-fallback` so it can never be read as candidate PASS.
  const rehearsalDockerfile = path.join(
    input.tempRoot,
    `control-rehearsal-${input.tag.replace(/[^a-zA-Z0-9_-]/g, "_")}.Dockerfile`,
  );
  const stripped = stripPortalStageForApiOnlyFallback(
    readFileSync(path.join(input.srcDir, "docker", "control.Dockerfile"), "utf8"),
    input.srcDir,
  );
  writeFileSync(rehearsalDockerfile, stripped);
  input.logStep(
    `WARNING: ${REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV}=1 opted in; retrying ${input.tag} build without browser portal stage (NON-ACCEPTANCE api-only-fallback image)`,
  );
  const fallback = await input.runDocker(
    "docker",
    [
      "build",
      "-f",
      rehearsalDockerfile,
      "--label",
      `dev.symmetry.rehearsal.commit=${input.commitLabel}`,
      "--label",
      `${REHEARSAL_IMAGE_VARIANT_LABEL}=api-only-fallback`,
      "-t",
      input.tag,
      ".",
    ],
    {
      cwd: input.srcDir,
      timeoutMs: 1_800_000,
    },
  );
  if (fallback.code !== 0) {
    const tail = (fallback.stderr || fallback.stdout).trim().split(/\r?\n/).slice(-12).join("\n");
    throw new Error(`API-only fallback Control image build failed for ${input.tag} (exit ${String(fallback.code)}):\n${tail}`);
  }
  return "api-only-fallback";
}
