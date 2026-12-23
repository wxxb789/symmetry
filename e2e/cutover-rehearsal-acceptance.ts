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

export function formatNonAcceptanceWarning(assessment: RehearsalAcceptanceAssessment): string {
  return (
    `WARNING: running in NON-ACCEPTANCE mode (reasons=[${assessment.nonAcceptanceReasons.join(",")}] ` +
    `fallback_image_count=${String(assessment.fallbackImages.length)}); NOT candidate acceptance`
  );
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
