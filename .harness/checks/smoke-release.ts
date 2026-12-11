import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { makeContext, tail } from "../lib/process.ts";
import type { HarnessContext, ProcessResult } from "../lib/types.ts";

const DEFAULT_HEALTHZ_TIMEOUT_MS = 240_000;
const POLL_INTERVAL_MS = 2_000;

export interface SmokeReleaseOptions {
  project?: string;
  port?: number;
  skipBuild?: boolean;
  controlImage?: string;
  daemonImage?: string;
  logDir?: string;
  healthzTimeoutMs?: number;
}

export interface TimedFetchResult {
  status: number;
  ok: boolean;
  headers: Headers;
  body: string;
}

function writeLog(logDir: string, name: string, result: ProcessResult): string {
  const file = path.join(logDir, name);
  const content = [result.stdout, result.stderr].filter((part) => part.length > 0).join("\n");
  writeFileSync(file, content);
  return content;
}

function requireOk(result: ProcessResult, logDir: string, logName: string, message: string): ProcessResult {
  const content = writeLog(logDir, logName, result);
  if (result.code === 0 && !result.timedOut) return result;
  const excerpt = tail(content.trim(), 4000);
  throw new Error(excerpt ? `${message}\n${excerpt}` : message);
}

function assertJsonField(bodyText: string, field: string, want: string, message: string): void {
  let parsed: unknown;
  try {
    parsed = JSON.parse(bodyText);
  } catch {
    throw new Error(`${message}: invalid JSON`);
  }
  if (typeof parsed !== "object" || parsed === null || (parsed as Record<string, unknown>)[field] !== want) {
    throw new Error(`${message}: got ${bodyText.slice(0, 300)}`);
  }
}

export async function fetchWithTimeout(url: string, init: RequestInit = {}, timeoutMs = 30_000): Promise<TimedFetchResult> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const response = await fetch(url, { ...init, signal: controller.signal });
    const body = await response.text();
    return { status: response.status, ok: response.ok, headers: response.headers, body };
  } finally {
    clearTimeout(timer);
  }
}

async function assertAsset(base: string, assetPath: string, wantType: string): Promise<void> {
  const response = await fetchWithTimeout(`${base}${assetPath}`, {}, 30_000);
  if (response.status !== 200) {
    throw new Error(`${assetPath} answered ${response.status}, want 200`);
  }
  const contentType = response.headers.get("content-type") ?? "";
  if (!contentType.includes(wantType)) {
    throw new Error(`${assetPath} answered 200 as ${contentType}, want a ${wantType} content type`);
  }
}

export async function runSmokeRelease(context: HarnessContext, options: SmokeReleaseOptions = {}): Promise<string> {
  const project = options.project ?? context.env.SYMMETRY_SMOKE_PROJECT ?? "symmetry-smoke";
  const port = options.port ?? Number(context.env.SYMMETRY_SMOKE_PORT ?? "14000");
  if (!Number.isInteger(port) || port <= 0 || port > 65535) {
    throw new Error(`invalid SYMMETRY_SMOKE_PORT: ${String(port)}`);
  }
  const base = `http://127.0.0.1:${port}`;
  const skipBuild = options.skipBuild ?? context.env.SYMMETRY_SMOKE_SKIP_BUILD === "1";
  const controlImage = options.controlImage ?? context.env.SYMMETRY_CONTROL_IMAGE ?? "";
  const daemonImage = options.daemonImage ?? context.env.SYMMETRY_DAEMON_IMAGE ?? `${project}-daemon:smoke`;
  const explicitLogDir = options.logDir ?? context.env.SYMMETRY_SMOKE_LOG_DIR;
  const retainLogs = Boolean(explicitLogDir);
  const logDir = explicitLogDir ?? mkdtempSync(path.join(tmpdir(), "symmetry-smoke-"));
  mkdirSync(logDir, { recursive: true });

  // The production image runs a compiled release, so runtime.exs requires real
  // Entra IDs even though this smoke never performs an interactive sign-in.
  const env: NodeJS.ProcessEnv = {
    ENTRA_TENANT_ID: context.env.ENTRA_TENANT_ID ?? "11111111-1111-1111-1111-111111111111",
    ENTRA_CLIENT_ID: context.env.ENTRA_CLIENT_ID ?? "22222222-2222-2222-2222-222222222222",
    SYMMETRY_DEV_HTTP_PORT: String(port),
  };
  const composeArgs = ["compose", "-p", project, "-f", "compose.yaml"];
  const prodComposeArgs = ["compose", "-p", `${project}-production`, "-f", "compose.production.yaml", "--env-file", ".env.production.example"];
  const runDocker = (args: readonly string[], timeoutMs = 600_000): Promise<ProcessResult> =>
    context.run("docker", args, { cwd: context.root, env, timeoutMs });

  let succeeded = false;
  try {
    if (skipBuild) {
      if (!controlImage) throw new Error("SYMMETRY_CONTROL_IMAGE is required when SYMMETRY_SMOKE_SKIP_BUILD=1");
      const inspectControl = await runDocker(["image", "inspect", controlImage], 30_000);
      if (inspectControl.code !== 0) throw new Error(`prebuilt control image ${controlImage} does not exist`);
      const inspectDaemon = await runDocker(["image", "inspect", daemonImage], 30_000);
      if (inspectDaemon.code !== 0) throw new Error(`prebuilt daemon image ${daemonImage} does not exist`);
      for (const serviceImage of [`${project}-control`, `${project}-control-migrate`]) {
        requireOk(await runDocker(["tag", controlImage, serviceImage], 30_000), logDir, `tag-${serviceImage}.log`, `failed to tag ${serviceImage}`);
      }
    } else {
      requireOk(await runDocker([...composeArgs, "build"], 1_200_000), logDir, "control-build.log", "control image build failed");
      requireOk(
        await runDocker(["build", "-f", "docker/daemon.Dockerfile", "-t", daemonImage, "."], 1_200_000),
        logDir,
        "daemon-build.log",
        "daemon image build failed",
      );
    }

    requireOk(
      await runDocker([...prodComposeArgs, "config", "--quiet"], 60_000),
      logDir,
      "production-config.log",
      "compose.production.yaml does not resolve with .env.production.example",
    );

    await runDocker([...composeArgs, "down", "--volumes", "--remove-orphans"], 120_000).catch(() => undefined);
    requireOk(
      await runDocker([...composeArgs, "up", "--no-build", "--detach"], 180_000),
      logDir,
      "compose-up.log",
      "compose stack failed to start",
    );

    const healthzTimeoutMs = options.healthzTimeoutMs ?? DEFAULT_HEALTHZ_TIMEOUT_MS;
    const deadline = Date.now() + healthzTimeoutMs;
    let healthzBody: string | null = null;
    while (Date.now() < deadline) {
      try {
        const response = await fetchWithTimeout(`${base}/healthz`, {}, 5_000);
        if (response.ok) {
          healthzBody = response.body;
          writeFileSync(path.join(logDir, "healthz.json"), healthzBody);
          break;
        }
      } catch {
        // Wait until the control release finishes booting.
      }
      await Bun.sleep(POLL_INTERVAL_MS);
    }
    if (healthzBody === null) {
      const logs = await runDocker([...composeArgs, "logs", "control"], 30_000).catch(() => null);
      const excerpt = logs ? tail(writeLog(logDir, "control.log", logs).trim(), 4000) : "";
      throw new Error(
        `control release did not answer /healthz within ${Math.round(healthzTimeoutMs / 1000)}s (logs: ${logDir})${excerpt ? `\n${excerpt}` : ""}`,
      );
    }

    const migratePs = requireOk(
      await runDocker([...composeArgs, "ps", "-aq", "control-migrate"], 30_000),
      logDir,
      "migrate-ps.log",
      "failed to inspect control-migrate container",
    );
    const migrateId = migratePs.stdout.trim().split("\n")[0]?.trim() ?? "";
    if (!migrateId) throw new Error("control-migrate container was not created");
    const migrateInspect = requireOk(
      await runDocker(["inspect", "--format", "{{.State.ExitCode}}", migrateId], 30_000),
      logDir,
      "migrate-inspect.log",
      "failed to inspect control-migrate exit code",
    );
    const migrateExit = migrateInspect.stdout.trim();
    if (migrateExit !== "0") throw new Error(`SymmetryControl.Release.migrate() exited ${migrateExit}`);

    assertJsonField(healthzBody, "status", "ok", 'healthz payload is not {"status":"ok"}');

    const portalResponse = await fetchWithTimeout(`${base}/portal`, {}, 30_000);
    if (!portalResponse.ok) throw new Error(`/portal answered ${portalResponse.status}, want 200`);
    const portalHtml = portalResponse.body;
    writeFileSync(path.join(logDir, "portal.html"), portalHtml);
    if (!portalHtml.includes('<div id="root"></div>')) throw new Error("/portal is not the built Solid shell");
    const asset = portalHtml.match(/\/portal\/assets\/[^"]*\.js/)?.[0];
    if (!asset) throw new Error("/portal does not reference a built Solid asset");
    const style = portalHtml.match(/\/portal\/assets\/[^"]*\.css/)?.[0];
    if (!style) throw new Error("/portal does not reference a built Solid stylesheet");
    await assertAsset(base, asset, "javascript");
    await assertAsset(base, style, "text/css");

    const apiResponse = await fetchWithTimeout(
      `${base}/api/v1/runs`,
      { method: "POST", headers: { "content-type": "application/json" }, body: "not-json" },
      30_000,
    );
    const apiBody = apiResponse.body;
    writeFileSync(path.join(logDir, "api-v1.json"), apiBody);
    if (apiResponse.status !== 410) throw new Error(`/api/v1/* answered ${apiResponse.status}, want 410`);
    assertJsonField(apiBody, "error", "protocol_retired", "/api/v1/* is not protocol_retired");

    const checksMount = `${path.join(context.root, ".harness", "checks")}:/smoke:ro`;
    const authSurface = requireOk(
      await runDocker(
        [...composeArgs, "run", "-T", "--rm", "--no-deps", "--volume", checksMount, "control", "eval", 'Code.eval_file("/smoke/prod-auth-surface.exs")'],
        120_000,
      ),
      logDir,
      "auth-surface.log",
      "production auth-surface assertions failed",
    );
    if (!authSurface.stdout.includes("prod auth surface:")) {
      throw new Error(`production auth-surface assertions produced no receipt\n${tail(authSurface.stdout, 2000)}`);
    }

    const daemonStatus = requireOk(
      await runDocker(["run", "--rm", daemonImage, "status"], 60_000),
      logDir,
      "daemon-status.log",
      "symmetryd status failed in daemon image",
    );
    if (!`${daemonStatus.stdout}\n${daemonStatus.stderr}`.includes("not enrolled")) {
      throw new Error(`symmetryd status did not report an unenrolled daemon: ${daemonStatus.stdout.trim()}`);
    }

    succeeded = true;
    return retainLogs ? `full-stack release smoke passed (transcript: ${logDir})` : "full-stack release smoke passed";
  } catch (error) {
    const msg = error instanceof Error ? error.message : String(error);
    throw new Error(msg.includes(logDir) ? msg : `${msg} (logs: ${logDir})`);
  } finally {
    await runDocker([...composeArgs, "down", "--volumes", "--remove-orphans", "--rmi", "local"], 120_000).catch(() => undefined);
    if (!skipBuild) {
      await runDocker(["image", "rm", "--force", daemonImage], 60_000).catch(() => undefined);
    }
    if (succeeded && !retainLogs) {
      rmSync(logDir, { recursive: true, force: true });
    }
  }
}

const SELF = realpathSync.native(fileURLToPath(import.meta.url));
if (process.argv[1] && (() => { try { return realpathSync.native(path.resolve(process.argv[1])) === SELF; } catch { return false; } })()) {
  const root = path.dirname(path.dirname(path.dirname(SELF)));
  try {
    const detail = await runSmokeRelease(makeContext(root));
    process.stdout.write(`smoke: ${detail}\n`);
  } catch (error) {
    process.stderr.write(`smoke: ${error instanceof Error ? error.message : String(error)}\n`);
    process.exitCode = 1;
  }
}
