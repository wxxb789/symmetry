/**
 * Infrastructure, Docker image build/export, PostgreSQL 18, and host-binary helpers
 * for the Goal 0035b multi-daemon legacy-fleet upgrade rehearsal.
 */

import { Database } from "bun:sqlite";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { assertUuid, check, isRecord } from "./assert.ts";
import { ensureE2eCerts } from "./certs.ts";
import { ENTRA_CLIENT_ID, ENTRA_REQUIRED_GROUP_ID, ENTRA_TENANT_ID, REPO_ROOT } from "./config.ts";
import {
  REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV,
  REHEARSAL_IMAGE_VARIANT_LABEL,
  assessRehearsalAcceptance,
  cleanupRehearsalDockerResources,
  isApiOnlyFallbackOptedIn,
  runControlImageBuildWithGuard,
  type ControlImageBuildReceipt,
  type ControlImageVariant,
  type RehearsalAcceptanceAssessment,
  type RehearsalImageIds,
  type RunDockerCommand,
} from "./cutover-rehearsal-acceptance.ts";
import { runChecked, runCommand } from "./docker.ts";
import { MockEntraControl } from "./mock-control.ts";
import { pollUntil } from "./poll.ts";
import { allowedLoopbackPorts, endpointsFor } from "./ports.ts";
import { PROTOCOL_VERSION } from "./tests/protocol.ts";

export const LEGACY_COMMIT = process.env["CUTOVER_LEGACY_COMMIT"] ?? "73070bd719347703137057ce97b3bd011031ea1d";
export const CANDIDATE_COMMIT = process.env["CUTOVER_CANDIDATE_COMMIT"] ?? "4c1f521f826182fd1c37d63316d984157e4d7db2";

export const LEGACY_CONTROL_IMAGE = process.env["CUTOVER_LEGACY_CONTROL_IMAGE"] ?? "symmetry-control:rehearsal-legacy";
export const LEGACY_DAEMON_IMAGE = process.env["CUTOVER_LEGACY_DAEMON_IMAGE"] ?? "symmetryd:rehearsal-legacy";
export const BRIDGE_CONTROL_IMAGE = process.env["CUTOVER_BRIDGE_CONTROL_IMAGE"] ?? "symmetry-control:rehearsal-bridge";
export const BRIDGE_DAEMON_IMAGE = process.env["CUTOVER_BRIDGE_DAEMON_IMAGE"] ?? "symmetryd:rehearsal-bridge";
export const CANDIDATE_CONTROL_IMAGE = process.env["CUTOVER_CANDIDATE_CONTROL_IMAGE"] ?? "symmetry-control:rehearsal-444";
export const COMBINED_CANDIDATE_CONTROL_IMAGE =
  process.env["CUTOVER_COMBINED_CANDIDATE_CONTROL_IMAGE"] ?? "symmetry-control:rehearsal-444-with-bridge";
const BRIDGE_CONTROL_DIRTY_IMAGE = "symmetry-control:rehearsal-bridge-dirty";
const BRIDGE_DAEMON_DIRTY_IMAGE = "symmetryd:rehearsal-bridge-dirty";
const COMBINED_CANDIDATE_DIRTY_IMAGE = "symmetry-control:rehearsal-444-with-bridge-dirty";

const PG_USER = "symmetry";
const PG_PASS = "symmetry";
const PG_DB = "symmetry_rehearsal";
const SECRET_KEY_BASE = randomBytes(48).toString("base64");
const CLOAK_KEY = randomBytes(32).toString("base64");

export interface HttpResp {
  status: number;
  headers: Headers;
  text: string;
  json: Record<string, unknown>;
}

export interface DaemonSpec {
  readonly label: string;
  readonly hostname: string;
  readonly stateDir: string;
  readonly stateDB: string;
  readonly worktreeDir: string;
  readonly containerName: string;
  readonly containerStateDir: string;
  readonly containerStateDB: string;
  readonly containerWorktreeDir: string;
  instanceId: string;
  instanceToken: string;
  localWorktreeId: string;
  controlWorktreeId: string;
}

export interface OperatorAuth {
  readonly userId: string;
  readonly sessionCookie: string;
  readonly csrfToken: string;
}

export async function httpJson(url: string, init: RequestInit = {}): Promise<HttpResp> {
  const response = await fetch(url, { ...init, signal: AbortSignal.timeout(30_000) });
  const text = await response.text();
  let json: Record<string, unknown> = {};
  if (text.trim() !== "") {
    try {
      const parsed: unknown = JSON.parse(text);
      if (isRecord(parsed)) json = parsed;
    } catch {
      // keep empty json for non-JSON error bodies
    }
  }
  return { status: response.status, headers: response.headers, text, json };
}

export function sha256Hex(raw: Buffer | string): string {
  return createHash("sha256").update(raw).digest("hex");
}

export function enrollmentScope(controlUrl: string, instanceId: string): string {
  const normalized = controlUrl.replace(/\/+$/, "");
  return createHash("sha256").update(`${normalized}\0${instanceId}`).digest("hex").slice(0, 32);
}

export function logStep(message: string): void {
  process.stdout.write(`[rehearsal] ${message}\n`);
}

export function opHeaders(op: OperatorAuth, origin: string, withCsrf = false): Record<string, string> {
  const headers: Record<string, string> = {
    "x-symmetry-protocol-version": PROTOCOL_VERSION,
    cookie: op.sessionCookie,
    "content-type": "application/json",
  };
  if (withCsrf) {
    headers["origin"] = origin;
    headers["x-symmetry-csrf"] = op.csrfToken;
  }
  return headers;
}

export function instHeaders(token: string): Record<string, string> {
  return {
    "x-symmetry-protocol-version": PROTOCOL_VERSION,
    authorization: `Bearer ${token}`,
    "content-type": "application/json",
  };
}

async function inspectImageWithCommitLabel(
  image: string,
  expectedCommit: string,
  variantPolicy?: "canonical" | "any-known",
): Promise<{ id: string; variant: ControlImageVariant | null } | null> {
  const res = await runCommand(
    "docker",
    [
      "image",
      "inspect",
      "--format",
      `{{json .Id}}\n{{json (index .Config.Labels "dev.symmetry.rehearsal.commit")}}\n{{json (index .Config.Labels "${REHEARSAL_IMAGE_VARIANT_LABEL}")}}`,
      image,
    ],
    { timeoutMs: 30_000 },
  );
  if (res.code !== 0) return null;
  const lines = res.stdout.split(/\r?\n/).filter((l) => l.length > 0);
  if (lines.length !== 3) return null;
  try {
    const id: unknown = JSON.parse(lines[0]!);
    const label: unknown = JSON.parse(lines[1]!);
    const rawVariant: unknown = JSON.parse(lines[2]!);
    if (typeof id !== "string" || id === "" || typeof label !== "string" || label !== expectedCommit) {
      return null;
    }
    const variant: ControlImageVariant | null =
      rawVariant === "canonical" || rawVariant === "api-only-fallback" ? rawVariant : null;
    if (variantPolicy === "canonical" && variant !== "canonical") return null;
    if (variantPolicy === "any-known" && variant === null) return null;
    return { id, variant };
  } catch {
    return null;
  }
}

async function requireImageIdForCommit(image: string, expectedCommit: string): Promise<string> {
  const inspected = await inspectImageWithCommitLabel(image, expectedCommit);
  check(inspected !== null, `docker image ${image} does not carry expected commit label ${expectedCommit}`);
  return inspected.id;
}

async function requireControlImageForCommit(
  image: string,
  expectedCommit: string,
  allowApiOnlyFallback: boolean,
): Promise<ControlImageBuildReceipt> {
  const inspected = await inspectImageWithCommitLabel(image, expectedCommit);
  check(inspected !== null, `docker image ${image} does not carry expected commit label ${expectedCommit}`);
  check(
    inspected.variant !== null,
    `control image ${image} is missing required ${REHEARSAL_IMAGE_VARIANT_LABEL} label (canonical or api-only-fallback); rebuild without CUTOVER_SKIP_BUILD=1`,
  );
  if (!allowApiOnlyFallback) {
    check(
      inspected.variant === "canonical",
      `control image ${image} is labeled ${inspected.variant}; acceptance rehearsal requires canonical Control images (set ${REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV}=1 only for explicit non-acceptance dev runs)`,
    );
  }
  return {
    tag: image,
    imageId: inspected.id,
    commit: expectedCommit,
    variant: inspected.variant,
  };
}

async function buildControlImageForRehearsal(
  srcDir: string,
  tag: string,
  commitLabel: string,
  tempRoot: string,
  options: {
    readonly allowApiOnlyFallback?: boolean;
  } = {},
): Promise<ControlImageVariant> {
  return runControlImageBuildWithGuard({
    srcDir,
    tag,
    commitLabel,
    tempRoot,
    allowApiOnlyFallback: options.allowApiOnlyFallback ?? isApiOnlyFallbackOptedIn(),
    runDocker: runCommand,
    logStep,
  });
}

export async function currentBridgeCommit(): Promise<string> {
  const head = (await runChecked("git", ["rev-parse", "HEAD"], { cwd: REPO_ROOT, timeoutMs: 30_000 })).stdout.trim();
  check(/^[0-9a-f]{40}$/.test(head), `expected 40-char commit SHA for HEAD, got ${head}`);
  return head;
}

export async function assertCleanRehearsalWorktree(): Promise<void> {
  const status = (await runChecked("git", ["status", "--porcelain"], { cwd: REPO_ROOT, timeoutMs: 30_000 })).stdout.trim();
  if (status !== "" && process.env["CUTOVER_ALLOW_DIRTY"] !== "1") {
    throw new Error(`cutover rehearsal requires a clean committed HEAD (or CUTOVER_ALLOW_DIRTY=1 for dev); dirty files:\n${status}`);
  }
}

export async function resolveImmutableCommit(ref: string): Promise<string> {
  const sha = (await runChecked("git", ["rev-parse", "--verify", `${ref}^{commit}`], { cwd: REPO_ROOT, timeoutMs: 30_000 })).stdout.trim();
  check(/^[0-9a-f]{40}$/.test(sha), `expected 40-char commit SHA for ${ref}, got ${sha}`);
  return sha;
}

async function exportCommitToDir(commit: string, destDir: string): Promise<void> {
  mkdirSync(destDir, { recursive: true });
  const tarPath = join(destDir, "..", `export-${commit.slice(0, 8)}.tar`);
  await runChecked("git", ["archive", "--format=tar", "-o", tarPath, commit], { cwd: REPO_ROOT, timeoutMs: 120_000 });
  await runChecked("tar", ["-xf", tarPath, "-C", destDir], { timeoutMs: 120_000 });
  rmSync(tarPath, { force: true });
}

export interface RehearsalArtifacts {
  readonly bridgeBin: string;
  readonly legacyCommit: string;
  readonly bridgeCommit: string;
  readonly candidateCommit: string;
  readonly acceptance: RehearsalAcceptanceAssessment;
  readonly controlImages: {
    readonly legacyControl: ControlImageBuildReceipt;
    readonly bridgeControl: ControlImageBuildReceipt;
    readonly candidateControl: ControlImageBuildReceipt;
    readonly combinedCandidateControl: ControlImageBuildReceipt;
  };
  readonly imageIds: RehearsalImageIds;
}

async function buildCombinedCandidateSource(bridgeSrcDir: string, combinedDir: string, candidateCommit: string): Promise<void> {
  // Build an isolated ephemeral post-merge candidate source tree in $TEMP by starting
  // from the exact bridge Control tree (which owns 0035a+0035b cutover drain/exit routes)
  // and applying the exact `#444` (`4c1f521f`) WriterLock/runs/switches hardening on top
  // — preserving PR #444's branch untouched while proving runbook Step 4's exact production
  // cutover sequence: boot envelope Control while STILL DRAINING -> exit drain AFTER boot!
  mkdirSync(combinedDir, { recursive: true });
  const tarFile = join(combinedDir, "..", "bridge-to-combined.tar");
  await runChecked("tar", ["-C", bridgeSrcDir, "-cf", tarFile, "."], { timeoutMs: 120_000 });
  await runChecked("tar", ["-C", combinedDir, "-xf", tarFile], { timeoutMs: 120_000 });
  rmSync(tarFile, { force: true });

  // Extract the exact `#444` envelope-format `writer_lock.ex` and `runs.ex` from pinned
  // `candidateCommit` (strictly read-only `git show`), then re-insert the single 0035a
  // `Cutover.verify_not_draining!()` guard line into `acquire!/4` so the combined candidate
  // has BOTH `#444`'s exact envelope hardening AND `0035a`'s durable drain guard + exit route.
  const wl444 = (
    await runChecked("git", ["show", `${candidateCommit}:control/lib/symmetry_control/worktrees/writer_lock.ex`], {
      cwd: REPO_ROOT,
      timeoutMs: 30_000,
    })
  ).stdout;
  const runs444 = (
    await runChecked("git", ["show", `${candidateCommit}:control/lib/symmetry_control/runs.ex`], {
      cwd: REPO_ROOT,
      timeoutMs: 30_000,
    })
  ).stdout;
  const wlWithDrain = wl444
    .replace("  alias SymmetryControl.Clock\n", "  alias SymmetryControl.Clock\n  alias SymmetryControl.Cutover\n")
    .replace(
      "        Repo.transaction(fn ->\n          worktree_bin = UUID.string(UUID.cast!(worktree_id))\n",
      "        Repo.transaction(fn ->\n          Cutover.verify_not_draining!()\n          worktree_bin = UUID.string(UUID.cast!(worktree_id))\n",
    );
  check(wlWithDrain.includes("Cutover.verify_not_draining!()"), "failed to compose 0035a drain guard onto #444 writer_lock.ex");
  check(wlWithDrain.includes('%{"run_id" => run.id, "fence" => release_fence, "stop_proof" => proof}'), "expected #444 envelope write in writer_lock.ex");
  writeFileSync(join(combinedDir, "control", "lib", "symmetry_control", "worktrees", "writer_lock.ex"), wlWithDrain);
  writeFileSync(join(combinedDir, "control", "lib", "symmetry_control", "runs.ex"), runs444);
}

export async function ensureBuiltImages(
  tempRoot: string,
  skipBuild: boolean,
  resolvedCommits?: { readonly legacyCommit: string; readonly bridgeCommit: string; readonly candidateCommit: string },
): Promise<RehearsalArtifacts> {
  const legacyDir = join(tempRoot, "src-legacy");
  const bridgeDir = join(tempRoot, "src-bridge");
  const candidateDir = join(tempRoot, "src-candidate");
  const combinedDir = join(tempRoot, "src-combined-candidate");
  const legacyCommit = resolvedCommits?.legacyCommit ?? (await resolveImmutableCommit(LEGACY_COMMIT));
  const bridgeCommit = resolvedCommits?.bridgeCommit ?? (await currentBridgeCommit());
  const candidateCommit = resolvedCommits?.candidateCommit ?? (await resolveImmutableCommit(CANDIDATE_COMMIT));
  const allowDirty = process.env["CUTOVER_ALLOW_DIRTY"] === "1";
  const allowApiOnlyFallback = isApiOnlyFallbackOptedIn();
  const controlVariantPolicy: "canonical" | "any-known" = allowApiOnlyFallback ? "any-known" : "canonical";
  const bridgeControlTag = allowDirty ? BRIDGE_CONTROL_DIRTY_IMAGE : BRIDGE_CONTROL_IMAGE;
  const bridgeDaemonTag = allowDirty ? BRIDGE_DAEMON_DIRTY_IMAGE : BRIDGE_DAEMON_IMAGE;
  const combinedCandidateTag = allowDirty ? COMBINED_CANDIDATE_DIRTY_IMAGE : COMBINED_CANDIDATE_CONTROL_IMAGE;
  const bridgeLabel = allowDirty ? `${bridgeCommit}-dirty-${Date.now()}` : bridgeCommit;
  const combinedLabel = `${bridgeLabel}+${candidateCommit}`;

  const needLegacyControl = !skipBuild || (await inspectImageWithCommitLabel(LEGACY_CONTROL_IMAGE, legacyCommit, controlVariantPolicy)) === null;
  const needLegacyDaemon = !skipBuild || (await inspectImageWithCommitLabel(LEGACY_DAEMON_IMAGE, legacyCommit)) === null;
  const needBridgeControl =
    allowDirty || !skipBuild || (await inspectImageWithCommitLabel(bridgeControlTag, bridgeLabel, controlVariantPolicy)) === null;
  const needBridgeDaemon = allowDirty || !skipBuild || (await inspectImageWithCommitLabel(bridgeDaemonTag, bridgeLabel)) === null;
  const needCandidateControl =
    !skipBuild || (await inspectImageWithCommitLabel(CANDIDATE_CONTROL_IMAGE, candidateCommit, controlVariantPolicy)) === null;
  const needCombinedCandidate =
    allowDirty || !skipBuild || (await inspectImageWithCommitLabel(combinedCandidateTag, combinedLabel, controlVariantPolicy)) === null;

  if (needLegacyControl || needLegacyDaemon) {
    logStep(`exporting legacy baseline commit ${legacyCommit.slice(0, 12)} into isolated temp dir`);
    await exportCommitToDir(legacyCommit, legacyDir);
  }
  const bridgeSrcDir = allowDirty ? REPO_ROOT : bridgeDir;
  if (!allowDirty) {
    logStep(`exporting bridge HEAD commit ${bridgeCommit.slice(0, 12)} into isolated temp dir`);
    await exportCommitToDir(bridgeCommit, bridgeDir);
  }
  if (needCandidateControl) {
    logStep(`exporting pinned #444 candidate commit ${candidateCommit.slice(0, 12)} into isolated temp dir (read-only)`);
    await exportCommitToDir(candidateCommit, candidateDir);
  }
  if (needCombinedCandidate) {
    logStep(`composing isolated post-merge candidate (${bridgeCommit.slice(0, 12)} + #444 ${candidateCommit.slice(0, 12)}) in temp dir`);
    await buildCombinedCandidateSource(bridgeSrcDir, combinedDir, candidateCommit);
  }

  if (needLegacyControl) {
    logStep(`building legacy Control image ${LEGACY_CONTROL_IMAGE}`);
    await buildControlImageForRehearsal(legacyDir, LEGACY_CONTROL_IMAGE, legacyCommit, tempRoot, { allowApiOnlyFallback });
  }
  if (needLegacyDaemon) {
    logStep(`building legacy daemon image ${LEGACY_DAEMON_IMAGE}`);
    await runChecked("docker", ["build", "-f", "docker/daemon.Dockerfile", "--label", `dev.symmetry.rehearsal.commit=${legacyCommit}`, "-t", LEGACY_DAEMON_IMAGE, "."], {
      cwd: legacyDir,
      timeoutMs: 1_200_000,
    });
  }
  if (needBridgeControl) {
    logStep(`building bridge Control image ${bridgeControlTag} from ${allowDirty ? "worktree" : bridgeCommit.slice(0, 12)}`);
    await buildControlImageForRehearsal(bridgeSrcDir, bridgeControlTag, bridgeLabel, tempRoot, { allowApiOnlyFallback });
  }
  if (needBridgeDaemon) {
    logStep(`building bridge daemon image ${bridgeDaemonTag} from ${allowDirty ? "worktree" : bridgeCommit.slice(0, 12)}`);
    await runChecked("docker", ["build", "-f", "docker/daemon.Dockerfile", "--label", `dev.symmetry.rehearsal.commit=${bridgeLabel}`, "-t", bridgeDaemonTag, "."], {
      cwd: bridgeSrcDir,
      timeoutMs: 1_200_000,
    });
  }
  if (needCandidateControl) {
    logStep(`building pinned #444 candidate Control image ${CANDIDATE_CONTROL_IMAGE}`);
    await buildControlImageForRehearsal(candidateDir, CANDIDATE_CONTROL_IMAGE, candidateCommit, tempRoot, { allowApiOnlyFallback });
  }
  if (needCombinedCandidate) {
    logStep(`building combined post-merge candidate Control image ${combinedCandidateTag}`);
    await buildControlImageForRehearsal(combinedDir, combinedCandidateTag, combinedLabel, tempRoot, { allowApiOnlyFallback });
  }

  const binDir = join(tempRoot, "bin");
  mkdirSync(binDir, { recursive: true });
  const exe = process.platform === "win32" ? ".exe" : "";
  const bridgeBin = join(binDir, `symmetryd-bridge${exe}`);

  logStep(`compiling host bridge symmetryd binary from ${allowDirty ? "worktree" : bridgeCommit.slice(0, 12)}`);
  await runChecked("go", ["build", "-o", bridgeBin, "./cmd/symmetryd"], {
    cwd: join(bridgeSrcDir, "daemon"),
    env: { ...process.env, GOROOT: "" },
    timeoutMs: 300_000,
  });

  const controlImages = {
    legacyControl: await requireControlImageForCommit(LEGACY_CONTROL_IMAGE, legacyCommit, allowApiOnlyFallback),
    bridgeControl: await requireControlImageForCommit(bridgeControlTag, bridgeLabel, allowApiOnlyFallback),
    candidateControl: await requireControlImageForCommit(CANDIDATE_CONTROL_IMAGE, candidateCommit, allowApiOnlyFallback),
    combinedCandidateControl: await requireControlImageForCommit(combinedCandidateTag, combinedLabel, allowApiOnlyFallback),
  };
  const imageIds = {
    legacyControl: controlImages.legacyControl.imageId,
    legacyDaemon: await requireImageIdForCommit(LEGACY_DAEMON_IMAGE, legacyCommit),
    bridgeControl: controlImages.bridgeControl.imageId,
    bridgeDaemon: await requireImageIdForCommit(bridgeDaemonTag, bridgeLabel),
    candidateControl: controlImages.candidateControl.imageId,
    combinedCandidateControl: controlImages.combinedCandidateControl.imageId,
  };
  const acceptance = assessRehearsalAcceptance({ dirty: allowDirty, fallbackOptIn: allowApiOnlyFallback, controlImages });
  await runChecked("docker", ["run", "--rm", imageIds.legacyDaemon, "version"], { timeoutMs: 60_000 });
  await runChecked("docker", ["run", "--rm", imageIds.bridgeDaemon, "version"], { timeoutMs: 60_000 });

  return { bridgeBin, legacyCommit, bridgeCommit, candidateCommit, acceptance, controlImages, imageIds };
}

export class RehearsalTopology {
  readonly project: string;
  readonly netName: string;
  readonly pgContainer: string;
  readonly mockContainer: string;
  readonly controlContainer: string;
  readonly certDir: string;
  readonly controlPort: number;
  readonly mockControlPort: number;
  readonly mockProxyPort: number;
  readonly controlOrigin: string;
  readonly mock: MockEntraControl;
  readonly allowedPorts: string;
  readonly redirectUri: string;

  constructor(project: string, certDir: string, controlPort: number, mockControlPort: number, mockProxyPort: number) {
    this.project = project;
    this.netName = `${project}-net`;
    this.pgContainer = `${project}-pg`;
    this.mockContainer = `${project}-mock`;
    this.controlContainer = `${project}-control`;
    this.certDir = certDir;
    this.controlPort = controlPort;
    this.mockControlPort = mockControlPort;
    this.mockProxyPort = mockProxyPort;
    const ep = endpointsFor({ control: controlPort, mockControl: mockControlPort, mockProxy: mockProxyPort });
    this.controlOrigin = ep.controlOrigin;
    this.mock = new MockEntraControl(ep.mockControlOrigin);
    this.allowedPorts = allowedLoopbackPorts(ep);
    this.redirectUri = ep.redirectUri;
  }

  private controlEnvArgs(): string[] {
    const envs: Record<string, string> = {
      DATABASE_URL: `postgresql://${PG_USER}:${PG_PASS}@${this.pgContainer}:5432/${PG_DB}`,
      PGSSLMODE: "disable",
      PHX_HOST: "127.0.0.1",
      PORT: "4000",
      SECRET_KEY_BASE,
      SYMMETRY_PUBLIC_ORIGIN: this.controlOrigin,
      SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN: "1",
      ENTRA_TENANT_ID,
      ENTRA_CLIENT_ID,
      ENTRA_REQUIRED_GROUP_ID,
      SYMMETRY_CLOAK_PRIMARY_KEY_ID: "rehearsal-primary",
      SYMMETRY_CLOAK_PRIMARY_KEY: CLOAK_KEY,
      SSL_CERT_FILE: "/e2e-certs/ca-certificates.crt",
    };
    return Object.entries(envs).flatMap(([k, v]) => ["-e", `${k}=${v}`]);
  }

  async startInfra(bridgeControlImage: string = BRIDGE_CONTROL_IMAGE): Promise<void> {
    const baseBundle = await runChecked(
      "docker",
      ["run", "--rm", "--entrypoint", "cat", bridgeControlImage, "/etc/ssl/certs/ca-certificates.crt"],
      { timeoutMs: 120_000 },
    );
    ensureE2eCerts(this.certDir, baseBundle.stdout);

    await runChecked("docker", ["network", "create", this.netName], { timeoutMs: 30_000 });
    await runChecked(
      "docker",
      [
        "run", "-d", "--name", this.pgContainer, "--network", this.netName,
        "-e", `POSTGRES_USER=${PG_USER}`,
        "-e", `POSTGRES_PASSWORD=${PG_PASS}`,
        "-e", `POSTGRES_DB=${PG_DB}`,
        "postgres:18.6-alpine",
      ],
      { timeoutMs: 120_000 },
    );

    await pollUntil({
      what: "PostgreSQL 18 readiness",
      timeoutMs: 60_000,
      intervalMs: 500,
      probe: async () => {
        const res = await runCommand("docker", ["exec", this.pgContainer, "pg_isready", "-U", PG_USER, "-d", PG_DB], { timeoutMs: 10_000 });
        return res.code === 0 ? true : null;
      },
    });

    await runChecked(
      "docker",
      [
        "run", "-d", "--name", this.mockContainer,
        "--network", this.netName,
        "--network-alias", "login.microsoftonline.com",
        "-u", "0:0",
        "-p", `127.0.0.1:${String(this.mockControlPort)}:4099`,
        "-p", `127.0.0.1:${String(this.mockProxyPort)}:4098`,
        "-v", `${resolve(REPO_ROOT, "e2e")}:/app:ro`,
        "-v", `${this.certDir}:/e2e-certs:ro`,
        "-e", "E2E_CERT_DIR=/e2e-certs",
        "-e", `E2E_TENANT_ID=${ENTRA_TENANT_ID}`,
        "-e", `E2E_CLIENT_ID=${ENTRA_CLIENT_ID}`,
        "-e", `E2E_REQUIRED_GROUP_ID=${ENTRA_REQUIRED_GROUP_ID}`,
        "-e", `E2E_REDIRECT_URI=${this.redirectUri}`,
        "-e", `E2E_ALLOWED_LOOPBACK_PORTS=${this.allowedPorts}`,
        "-e", `E2E_CONTROL_UPSTREAM=${this.controlContainer}:4000`,
        "--entrypoint", "bun",
        "oven/bun:1.4.5-alpine",
        "/app/mock-entra.ts",
      ],
      { timeoutMs: 120_000 },
    );

    await pollUntil({
      what: "mock-entra health",
      timeoutMs: 60_000,
      intervalMs: 250,
      probe: async () => {
        try {
          await this.mock.health();
          return true;
        } catch {
          return null;
        }
      },
    });
  }

  async bootControl(image: string, label: string): Promise<void> {
    logStep(`stopping any prior Control container and migrating/booting ${label} (${image})`);
    await runCommand("docker", ["rm", "-f", this.controlContainer], { timeoutMs: 30_000 });

    await runChecked(
      "docker",
      [
        "run", "--rm", "--network", this.netName,
        ...this.controlEnvArgs(),
        image,
        "eval", "SymmetryControl.Release.migrate()",
      ],
      { timeoutMs: 180_000 },
    );

    await runChecked(
      "docker",
      [
        "run", "-d", "--name", this.controlContainer,
        "--network", this.netName,
        "-p", `127.0.0.1:${String(this.controlPort)}:4000`,
        "-v", `${this.certDir}:/e2e-certs:ro`,
        "-v", `${join(this.certDir, "ca-certificates.crt")}:/etc/ssl/certs/ca-certificates.crt:ro`,
        ...this.controlEnvArgs(),
        image,
      ],
      { timeoutMs: 120_000 },
    );

    await pollUntil({
      what: `${label} /healthz`,
      timeoutMs: 120_000,
      intervalMs: 500,
      probe: async () => {
        try {
          const resp = await fetch(`${this.controlOrigin}/healthz`, { signal: AbortSignal.timeout(3_000) });
          return resp.ok ? true : null;
        } catch {
          return null;
        }
      },
    });
  }

  async restartControl(): Promise<void> {
    logStep("restarting bridge Control container to verify durable drain persistence");
    await runChecked("docker", ["restart", this.controlContainer], { timeoutMs: 60_000 });
    await pollUntil({
      what: "restarted bridge Control /healthz",
      timeoutMs: 120_000,
      intervalMs: 500,
      probe: async () => {
        try {
          const resp = await fetch(`${this.controlOrigin}/healthz`, { signal: AbortSignal.timeout(3_000) });
          return resp.ok ? true : null;
        } catch {
          return null;
        }
      },
    });
  }

  async psql(sql: string): Promise<string> {
    const res = await runChecked(
      "docker",
      ["exec", this.pgContainer, "psql", "-U", PG_USER, "-d", PG_DB, "-v", "ON_ERROR_STOP=1", "-q", "-t", "-A", "-c", sql],
      { timeoutMs: 60_000 },
    );
    return res.stdout.trim();
  }

  async cleanup(execDocker: RunDockerCommand = runCommand): Promise<void> {
    await cleanupRehearsalDockerResources({
      containers: [
        `${this.project}-d1`,
        `${this.project}-d2`,
        `${this.project}-d3`,
        this.controlContainer,
        this.mockContainer,
        this.pgContainer,
      ],
      networkName: this.netName,
      runDocker: execDocker,
    });
  }

  async daemonExec(
    image: string,
    spec: DaemonSpec,
    args: readonly string[],
    timeoutMs = 60_000,
  ): Promise<{ code: number; stdout: string; stderr: string }> {
    return runCommand(
      "docker",
      [
        "run", "--rm",
        "--network", `container:${this.controlContainer}`,
        "--user", "0:0",
        "-v", `${spec.stateDir}:${spec.containerStateDir}`,
        "-v", `${spec.worktreeDir}:${spec.containerWorktreeDir}`,
        "-v", `${this.certDir}:/e2e-certs:ro`,
        "-e", `XDG_STATE_HOME=${spec.containerStateDir}`,
        "-e", `SYMMETRY_STATE_DB=${spec.containerStateDB}`,
        "-e", "SYMMETRY_CONTROL_URL=http://127.0.0.1:4000",
        "-e", "SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1",
        "-e", "SSL_CERT_FILE=/e2e-certs/ca-certificates.crt",
        "--entrypoint", "symmetryd",
        image,
        ...args,
      ],
      { timeoutMs },
    );
  }
}

export async function seedOperatorAndFixtureData(topo: RehearsalTopology): Promise<{
  op: OperatorAuth;
  teamId: string;
  projectId: string;
  taskId: string;
  workroomId: string;
}> {
  const teamId = randomUUID();
  const userId = randomUUID();
  const projectId = randomUUID();
  const taskId = randomUUID();
  const workroomId = randomUUID();
  const rawSession = `sym_sess_rehearsal_${randomUUID().replace(/-/g, "")}`;
  const tokenHashHex = sha256Hex(rawSession);

  await topo.psql(`
INSERT INTO teams (id, slug, name, allowed_tenant_ids, inserted_at, updated_at)
VALUES ('${teamId}'::uuid, 'rehearsal-team', 'Rehearsal Team', ARRAY['${ENTRA_TENANT_ID}'], now(), now());

INSERT INTO users (id, team_id, entra_tid, entra_oid, email, display_name, group_verified_at, inserted_at, updated_at)
VALUES ('${userId}'::uuid, '${teamId}'::uuid, '${ENTRA_TENANT_ID}', '${randomUUID()}', 'operator@symmetry.test', 'Rehearsal Operator', now(), now(), now());

INSERT INTO user_sessions (id, user_id, token_sha256, expires_at, last_verified_at)
VALUES ('${randomUUID()}'::uuid, '${userId}'::uuid, decode('${tokenHashHex}', 'hex'), now() + interval '1 day', now());

INSERT INTO projects (id, team_id, name, slug, lock_version, inserted_at, updated_at)
VALUES ('${projectId}'::uuid, '${teamId}'::uuid, 'Rehearsal Project', 'rehearsal', 1, now(), now());

INSERT INTO tasks (id, project_id, number, title, state, execution_mode, driver_user_id, driver_revision, mode_generation, inserted_at, updated_at)
VALUES ('${taskId}'::uuid, '${projectId}'::uuid, 1, 'Rehearsal Task', 'open', 'interactive', '${userId}'::uuid, 1, 1, now(), now());

INSERT INTO task_contract_revisions (task_id, revision, body, authored_by_user_id)
VALUES ('${taskId}'::uuid, 1, 'Rehearsal contract', '${userId}'::uuid);

INSERT INTO workrooms (id, project_id, task_id, max_agent_hops, state_version, inserted_at, updated_at)
VALUES ('${workroomId}'::uuid, '${projectId}'::uuid, '${taskId}'::uuid, 3, 1, now(), now());
`);

  const sessionResp = await httpJson(`${topo.controlOrigin}/portal/api/session`, {
    headers: {
      "x-symmetry-protocol-version": PROTOCOL_VERSION,
      cookie: `sym_sess=${rawSession}`,
    },
  });
  check(sessionResp.status === 200, `portal/api/session returned ${String(sessionResp.status)}: ${sessionResp.text}`);
  const csrfToken = String(sessionResp.json["csrf_token"] ?? "");
  check(csrfToken !== "", "portal/api/session returned no csrf_token");

  return {
    op: { userId, sessionCookie: `sym_sess=${rawSession}`, csrfToken },
    teamId,
    projectId,
    taskId,
    workroomId,
  };
}

async function initGitWorktree(dir: string): Promise<void> {
  mkdirSync(dir, { recursive: true });
  await runChecked("git", ["init", "-b", "main"], { cwd: dir, timeoutMs: 30_000 });
  await runChecked("git", ["config", "user.email", "rehearsal@symmetry.test"], { cwd: dir, timeoutMs: 30_000 });
  await runChecked("git", ["config", "user.name", "Symmetry Rehearsal"], { cwd: dir, timeoutMs: 30_000 });
  writeFileSync(join(dir, "README.md"), "rehearsal worktree\n");
  await runChecked("git", ["add", "-A"], { cwd: dir, timeoutMs: 30_000 });
  await runChecked("git", ["commit", "-m", "seed"], { cwd: dir, timeoutMs: 30_000 });
}

export async function seedEnrolledDaemon(
  topo: RehearsalTopology,
  ownerUserId: string,
  spec: DaemonSpec,
  legacyDaemonImage: string = LEGACY_DAEMON_IMAGE,
): Promise<void> {
  mkdirSync(spec.stateDir, { recursive: true });
  await initGitWorktree(spec.worktreeDir);

  spec.instanceId = randomUUID();
  spec.instanceToken = `sym_inst_rehearsal_${spec.label}_${randomUUID().replace(/-/g, "")}`;
  const tokenHashHex = sha256Hex(spec.instanceToken);
  const containerControlUrl = "http://127.0.0.1:4000";
  const scope = enrollmentScope(containerControlUrl, spec.instanceId);

  await topo.psql(`
INSERT INTO instances (id, owner_user_id, instance_kind, hostname, os, arch, machine_fingerprint, token_sha256, token_expires_at, status, inserted_at, updated_at)
VALUES (
  '${spec.instanceId}'::uuid,
  '${ownerUserId}'::uuid,
  'member',
  '${spec.hostname}',
  'linux',
  'amd64',
  'fp:rehearsal-${spec.label}',
  decode('${tokenHashHex}', 'hex'),
  now() + interval '90 days',
  'active',
  now(),
  now()
);`);

  // Initialize state.db using the ACTUAL legacy Linux symmetryd binary inside Docker.
  const statusInit = await topo.daemonExec(legacyDaemonImage, spec, ["status", "--state", spec.containerStateDB], 30_000);
  check(statusInit.code === 0, `legacy status init failed: ${statusInit.stdout} ${statusInit.stderr}`);

  // Match daemon/internal/secrets.Ref(controlURL, instanceID) and FileStore format (`key + "\n" + secret`).
  const secretRef = `symmetryd/${createHash("sha256").update(`${containerControlUrl}\n${spec.instanceId}`).digest("hex")}`;
  const secretsDir = join(spec.stateDir, "symmetry", "v2", "secrets");
  mkdirSync(secretsDir, { recursive: true });
  const secretFileKey = createHash("sha256").update(secretRef).digest("hex");
  writeFileSync(join(secretsDir, secretFileKey), `${secretRef}\n${spec.instanceToken}`, { mode: 0o600 });

  const db = new Database(spec.stateDB);
  try {
    db.run(
      `INSERT OR REPLACE INTO enrollment (id, instance_id, secret_ref, token_sha256, expires_at, control_url, instance_kind, enrolled_at, scope)
       VALUES (1, ?, ?, ?, ?, ?, 'member', ?, ?)`,
      [
        spec.instanceId,
        secretRef,
        Buffer.from(tokenHashHex, "hex"),
        new Date(Date.now() + 86_400_000).toISOString(),
        containerControlUrl,
        new Date().toISOString(),
        scope,
      ],
    );
  } finally {
    db.close();
  }

  // Register physical worktree on legacy Control using the daemon's real instance credential,
  // and confirm the ACTUAL legacy `symmetryd` binary starts `serve` cleanly and shuts down cleanly.
  spec.localWorktreeId = sha256Hex(`rehearsal-wt-${spec.label}-${spec.instanceId}`);
  const regResp = await httpJson(`${topo.controlOrigin}/api/v2/instances/${spec.instanceId}/worktrees/${spec.localWorktreeId}`, {
    method: "PUT",
    headers: instHeaders(spec.instanceToken),
    body: JSON.stringify({
      schema_version: "symmetry.v2.worktree_registration",
      instance_id: spec.instanceId,
      worktree_id: spec.localWorktreeId,
      git_dir_fs_id: `git-${spec.label}-${spec.instanceId}`,
      toplevel_fs_id: `top-${spec.label}-${spec.instanceId}`,
      git_common_dir_fs_id: `common-${spec.label}-${spec.instanceId}`,
      toplevel: spec.containerWorktreeDir,
      git_dir: `${spec.containerWorktreeDir}/.git`,
      display_path: spec.containerWorktreeDir,
      read_only: { branch: "main", head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", dirty: false, changed_paths: 0 },
    }),
  });
  check(regResp.status === 200 || regResp.status === 201, `worktree register failed for ${spec.label}: ${String(regResp.status)} ${regResp.text}`);

  // Prove the ACTUAL legacy `symmetryd serve` boots against this state.db, answers `status`
  // as `resident: running`, and stops cleanly on SIGTERM.
  await runCommand("docker", ["rm", "-f", spec.containerName], { timeoutMs: 15_000 });
  await runChecked(
    "docker",
    [
      "run", "-d", "--name", spec.containerName,
      "--network", `container:${topo.controlContainer}`,
      "--user", "0:0",
      "-v", `${spec.stateDir}:${spec.containerStateDir}`,
      "-v", `${spec.worktreeDir}:${spec.containerWorktreeDir}`,
      "-e", `XDG_STATE_HOME=${spec.containerStateDir}`,
      "-e", `SYMMETRY_STATE_DB=${spec.containerStateDB}`,
      "-e", `SYMMETRY_CONTROL_URL=${containerControlUrl}`,
      "-e", "SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1",
      legacyDaemonImage,
      "serve", "--state", spec.containerStateDB, "--interval", "60s",
    ],
    { timeoutMs: 30_000 },
  );
  try {
    await pollUntil({
      what: `legacy ${spec.label} serve readiness`,
      timeoutMs: 30_000,
      intervalMs: 250,
      probe: async () => {
        const res = await runCommand("docker", ["exec", spec.containerName, "symmetryd", "status", "--state", spec.containerStateDB], { timeoutMs: 10_000 });
        return res.code === 0 && res.stdout.includes("resident: running") ? true : null;
      },
    });
  } finally {
    await runCommand("docker", ["stop", "-t", "15", spec.containerName], { timeoutMs: 30_000 });
    await runCommand("docker", ["rm", "-f", spec.containerName], { timeoutMs: 15_000 });
  }

  spec.controlWorktreeId = assertUuid(
    await topo.psql(`SELECT id::text FROM worktrees WHERE instance_id = '${spec.instanceId}'::uuid AND local_worktree_id = '${spec.localWorktreeId}'`),
    `${spec.label} worktree id`,
  );
  logStep(`seeded legacy daemon ${spec.label}: instance=${spec.instanceId} worktree=${spec.controlWorktreeId}`);
}

let nextCauseSeq = 1;

export async function seedActiveWriterRun(
  topo: RehearsalTopology,
  workroomId: string,
  taskId: string,
  spec: DaemonSpec,
  generation = 1,
  runtimeEpoch = 0,
): Promise<{ runId: string; claimId: string; generation: number; runtimeEpoch: number; reqId: string }> {
  const reqId = randomUUID();
  const runId = randomUUID();
  const claimId = randomUUID();
  const leaseTokenHash = sha256Hex(`run_tok_${runId}`);
  const causeSeq = nextCauseSeq++;

  await topo.psql(`
UPDATE tasks
SET host_instance_id = '${spec.instanceId}'::uuid,
    worktree_id = '${spec.controlWorktreeId}'::uuid,
    updated_at = now()
WHERE id = '${taskId}'::uuid;

INSERT INTO execution_requests (id, workroom_id, task_id, kind, disposition, access_mode, target_agent_profile, cause_event_seq, epoch_id, current_generation, max_physical_attempts, state, inserted_at, updated_at)
VALUES ('${reqId}'::uuid, '${workroomId}'::uuid, '${taskId}'::uuid, 'chat_turn', 'wake', 'writer', 'codex', ${String(causeSeq)}, 1, ${String(generation)}, ${String(Math.max(generation + 1, 2))}, 'claimed', now(), now());

INSERT INTO runs (id, execution_request_id, instance_id, state, generation, claim_id, access_mode, inserted_at, updated_at)
VALUES ('${runId}'::uuid, '${reqId}'::uuid, '${spec.instanceId}'::uuid, 'running', ${String(generation)}, '${claimId}'::uuid, 'writer', now(), now());

INSERT INTO leases (run_id, claim_id, lease_token_sha256, runtime_epoch, expires_at)
VALUES ('${runId}'::uuid, '${claimId}'::uuid, decode('${leaseTokenHash}', 'hex'), ${String(runtimeEpoch)}, now() + interval '1 hour');
`);

  return { runId, claimId, generation, runtimeEpoch, reqId };
}
