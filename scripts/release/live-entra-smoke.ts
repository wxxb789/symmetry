import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import process from "node:process";
import { createInterface } from "node:readline/promises";
import { fileURLToPath } from "node:url";

/**
 * Layer 3 of the Symmetry v2 test pyramid: the irreducible live-Entra release smoke.
 *
 * Everything else (PKCE, Workroom, Fleet, daemon supervision, scrubbing, driver handoff,
 * virtualized scrolling, redaction, logout, group revalidation, revocation) runs unattended
 * in the Layer 2 E2E suite. Only real Azure tenant facts are left, so this script automates
 * the preflight, prints the two owner clicks, proves enroll + heartbeat, revokes the throwaway
 * instance, and prints the exact signed tag command. It never cuts or pushes a tag.
 */

export const DEFAULT_VERSION = "0.2.1";
export const DEFAULT_ENV_FILE = ".env.production";
export const DEFAULT_COMPOSE_FILE = "compose.production.yaml";
export const DEFAULT_DAEMON = "symmetryd";
export const TRAEFIK_TLS_MODES = ["custom-cert", "acme-http", "acme-dns", "tailscale"] as const;
export type TraefikTlsMode = (typeof TRAEFIK_TLS_MODES)[number];
export const DEFAULT_TLS_MODE: TraefikTlsMode = "custom-cert";

const REQUIRED_KEYS = [
  "DATABASE_URL",
  "PHX_HOST",
  "SECRET_KEY_BASE",
  "SYMMETRY_PUBLIC_ORIGIN",
  "ENTRA_TENANT_ID",
  "ENTRA_CLIENT_ID",
  "SYMMETRY_CLOAK_PRIMARY_KEY_ID",
  "SYMMETRY_CLOAK_PRIMARY_KEY",
] as const;

// Only custom-cert reads operator files; the automated modes issue their own certificates.
const CUSTOM_CERT_KEYS = ["SYMMETRY_TLS_CERT_FILE", "SYMMETRY_TLS_KEY_FILE"] as const;

export interface SmokeOptions {
  readonly version: string;
  readonly envFile: string;
  readonly composeFile: string;
  readonly daemon: string;
  readonly start: boolean;
  readonly dryRun: boolean;
  readonly waitSeconds: number;
  readonly enrollTimeoutSeconds: number;
}

export type ParsedArguments = { readonly mode: "help" } | { readonly mode: "run"; readonly options: SmokeOptions };

export interface CommandResult {
  readonly code: number;
  readonly stdout: string;
  readonly stderr: string;
}

export interface EnvironmentProblem {
  readonly key: string;
  readonly message: string;
}

export interface DaemonIdentity {
  readonly version: string;
  readonly commit: string | null;
}

const GUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const COMMIT = /^[0-9a-f]{7,40}$/i;
const VERSION = /^0\.(\d+)\.(\d+)$/;
const CAPTURE_LIMIT = 256 * 1024;

function usage(): string {
  return `usage: bun run scripts/release/live-entra-smoke.ts [options]

Layer 3 owner smoke for the first release tag. It validates .env.production, starts or checks
compose.production.yaml, verifies control-migrate + /healthz + /api/v2/auth/config + the retired
/api/v1 surface, guides the browser PKCE and daemon device-code clicks, proves enroll + heartbeat,
revokes the throwaway smoke instance, and prints the exact signed tag command.

Options:
  --version <0.2.0>        release version without a leading v (default ${DEFAULT_VERSION})
  --env-file <path>        env file for compose and validation (default ${DEFAULT_ENV_FILE})
  --compose-file <path>    production compose file (default ${DEFAULT_COMPOSE_FILE})
  --daemon <path>          symmetryd binary or command (default ${DEFAULT_DAEMON})
  --no-start               require an already-running deployment instead of running compose up -d
  --wait-seconds <n>       seconds to wait for /healthz (default 240)
  --enroll-timeout <n>     seconds to wait for the device-code approval (default 900)
  --dry-run                print the plan and validation findings; perform no compose, HTTP, or tag action
  --help, -h               print this usage

The script never runs git tag, git push, or any release workflow.
`;
}

function positiveInteger(raw: string | undefined, flag: string): number {
  if (raw === undefined || !/^\d+$/.test(raw)) throw new Error(`${flag} requires a positive integer`);
  const value = Number.parseInt(raw, 10);
  if (!Number.isInteger(value) || value <= 0) throw new Error(`${flag} requires a positive integer`);
  return value;
}

/** Normalizes and validates the release version. Symmetry v2 releases are always 0.x.y. */
export function validateVersion(input: string): string {
  const trimmed = input.trim().replace(/^v/, "");
  const match = VERSION.exec(trimmed);
  if (match === null) {
    throw new Error(
      `release version ${JSON.stringify(input)} is invalid: Symmetry v2 releases are 0.x.y (default ${DEFAULT_VERSION}); ` +
        `"v2" names the architecture, never the package version, so v2.0.0 and v2.0.0-alpha.1 are refused`,
    );
  }
  return trimmed;
}

export function releaseTag(version: string): string {
  return `v${validateVersion(version)}`;
}

/** The exact signed tag command the owner runs after the smoke passes. Never executed here. */
export function tagCommand(version: string, commit: string | null): string {
  const tag = releaseTag(version);
  return `git tag -s ${tag} ${commit === null ? "<HEAD_SHA>" : validateCommit(commit)} -m "Symmetry ${tag}" && git push origin ${tag}`;
}

export function validateCommit(input: string): string {
  const commit = input.trim().toLowerCase();
  if (!COMMIT.test(commit)) throw new Error(`release commit ${JSON.stringify(input)} is not a 7-40 character hex commit`);
  return commit;
}

/** Parses `symmetryd version`, e.g. `symmetryd 0.2.0 (commit abc1234, built ...)`. */
export function parseDaemonVersion(output: string): DaemonIdentity {
  const line = output.split(/\r?\n/).find((candidate) => candidate.trim() !== "")?.trim() ?? "";
  const match = /^symmetryd\s+(\S+)(?:\s+\(([^)]*)\))?$/.exec(line);
  if (match?.[1] === undefined) throw new Error(`symmetryd version printed an unrecognized identity: ${JSON.stringify(output.trim())}`);
  const metadata = match[2] ?? "";
  const commitMatch = /(?:^|,\s*)commit\s+([0-9a-f]{7,40})(?=,|$)/i.exec(metadata);
  return { version: match[1], commit: commitMatch?.[1]?.toLowerCase() ?? null };
}

/**
 * A pre-tag local build reports `<version>-dev`; a release workflow build reports `<version>` and
 * must carry a commit that matches the checkout being accepted. Any present commit must match.
 */
export function verifyDaemonIdentity(identity: DaemonIdentity, version: string, head: string): DaemonIdentity {
  const expected = validateCommit(head);
  if (identity.version !== version && identity.version !== `${version}-dev`) {
    throw new Error(
      `symmetryd reports version ${JSON.stringify(identity.version)}, want ${JSON.stringify(version)} or ${JSON.stringify(`${version}-dev`)}`,
    );
  }
  if (identity.version === version && identity.commit === null) {
    throw new Error("symmetryd is a release build but reports no commit metadata; build it with -X main.commit=<sha>");
  }
  if (identity.commit !== null && !expected.startsWith(identity.commit)) {
    throw new Error(`symmetryd commit ${identity.commit} does not match the release subject ${expected}`);
  }
  return identity;
}

export function verifyControlVersion(body: Record<string, unknown>, version: string): string {
  const actual = body["version"];
  if (typeof actual !== "string" || actual === "") {
    throw new Error(`Control /healthz did not report a version: ${JSON.stringify(body)}`);
  }
  if (actual !== version) {
    throw new Error(`Control /healthz reports version ${JSON.stringify(actual)}, want ${JSON.stringify(version)}; the deployment is not the revision being released`);
  }
  return actual;
}

export function parseArgs(argv: readonly string[]): ParsedArguments {
  let version = DEFAULT_VERSION;
  let envFile = DEFAULT_ENV_FILE;
  let composeFile = DEFAULT_COMPOSE_FILE;
  let daemon = process.env["SYMMETRYD_BIN"] ?? DEFAULT_DAEMON;
  let start = true;
  let dryRun = false;
  let waitSeconds = 240;
  let enrollTimeoutSeconds = 900;
  const seen = new Set<string>();
  for (let index = 0; index < argv.length; index += 1) {
    const argument = argv[index];
    if (argument === undefined) continue;
    const setOnce = (flag: string): void => {
      if (seen.has(flag)) throw new Error(`duplicate argument: --${flag}`);
      seen.add(flag);
    };
    if (argument === "--help" || argument === "-h") return { mode: "help" };
    if (argument === "--dry-run") {
      setOnce("dry-run");
      dryRun = true;
      continue;
    }
    if (argument === "--no-start") {
      setOnce("no-start");
      start = false;
      continue;
    }
    const takesValue = ["--version", "--env-file", "--compose-file", "--daemon", "--wait-seconds", "--enroll-timeout"];
    const flag = argument.includes("=") ? argument.slice(0, argument.indexOf("=")) : argument;
    if (!takesValue.includes(flag)) throw new Error(`unknown argument: ${argument}`);
    setOnce(flag.slice(2));
    const inline = argument.includes("=") ? argument.slice(argument.indexOf("=") + 1) : undefined;
    const value = inline ?? argv[index + 1];
    if (inline === undefined) index += 1;
    if (value === undefined || value === "" || (inline === undefined && value.startsWith("--"))) {
      throw new Error(`${flag} requires a value`);
    }
    if (flag === "--version") version = validateVersion(value);
    else if (flag === "--env-file") envFile = value;
    else if (flag === "--compose-file") composeFile = value;
    else if (flag === "--daemon") daemon = value;
    else if (flag === "--wait-seconds") waitSeconds = positiveInteger(value, flag);
    else enrollTimeoutSeconds = positiveInteger(value, flag);
  }
  return {
    mode: "run",
    options: {
      version: validateVersion(version),
      envFile: resolve(envFile),
      composeFile: resolve(composeFile),
      daemon,
      start,
      dryRun,
      waitSeconds,
      enrollTimeoutSeconds,
    },
  };
}

/** Parses a dotenv file; values keep later '=' characters (connection strings survive). */
export function parseEnvironmentFile(text: string): Map<string, string> {
  const values = new Map<string, string>();
  for (const rawLine of text.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (line === "" || line.startsWith("#")) continue;
    const assignment = line.startsWith("export ") ? line.slice("export ".length) : line;
    const separator = assignment.indexOf("=");
    if (separator <= 0) continue;
    const key = assignment.slice(0, separator).trim();
    let value = assignment.slice(separator + 1).trim();
    if (
      (value.startsWith('"') && value.endsWith('"') && value.length >= 2) ||
      (value.startsWith("'") && value.endsWith("'") && value.length >= 2)
    ) {
      value = value.slice(1, -1);
    }
    values.set(key, value);
  }
  return values;
}

/** Real-Azure preconditions the script refuses to smoke against. */
export function validateEnvironment(values: ReadonlyMap<string, string>): EnvironmentProblem[] {
  const problems: EnvironmentProblem[] = [];
  for (const key of REQUIRED_KEYS) {
    const value = values.get(key) ?? "";
    if (value.trim() === "") problems.push({ key, message: `${key} is missing or empty` });
  }

  const tlsMode = (values.get("SYMMETRY_TLS_MODE") ?? "").trim() || DEFAULT_TLS_MODE;
  if (!TRAEFIK_TLS_MODES.some((mode) => mode === tlsMode)) {
    problems.push({ key: "SYMMETRY_TLS_MODE", message: `SYMMETRY_TLS_MODE must be one of ${TRAEFIK_TLS_MODES.join(", ")}` });
  } else if (tlsMode === "custom-cert") {
    for (const key of CUSTOM_CERT_KEYS) {
      if ((values.get(key) ?? "").trim() === "") {
        problems.push({ key, message: `${key} is required while SYMMETRY_TLS_MODE=custom-cert` });
      }
    }
  }

  const origin = values.get("SYMMETRY_PUBLIC_ORIGIN") ?? "";
  if (origin !== "") {
    if (!origin.startsWith("https://")) problems.push({ key: "SYMMETRY_PUBLIC_ORIGIN", message: "production origin must be https://" });
    else {
      try {
        const url = new URL(origin);
        const host = values.get("PHX_HOST") ?? "";
        if (host !== "" && url.hostname !== host) {
          problems.push({ key: "PHX_HOST", message: `PHX_HOST ${JSON.stringify(host)} does not match ${url.hostname}` });
        }
      } catch {
        problems.push({ key: "SYMMETRY_PUBLIC_ORIGIN", message: "SYMMETRY_PUBLIC_ORIGIN is not a URL" });
      }
    }
  }

  for (const key of ["ENTRA_TENANT_ID", "ENTRA_CLIENT_ID"] as const) {
    const value = values.get(key) ?? "";
    if (value !== "" && !GUID.test(value)) problems.push({ key, message: `${key} is not an Entra GUID` });
    if (/^0{8}-0{4}-0{4}-0{4}-0{12}$/.test(value)) problems.push({ key, message: `${key} is still the template placeholder` });
  }
  if ((values.get("SECRET_KEY_BASE") ?? "").includes("change-me")) {
    problems.push({ key: "SECRET_KEY_BASE", message: "SECRET_KEY_BASE is still the template placeholder" });
  }
  if ((values.get("DATABASE_URL") ?? "").includes("example.")) {
    problems.push({ key: "DATABASE_URL", message: "DATABASE_URL still points at an example host" });
  }
  const cloakKey = values.get("SYMMETRY_CLOAK_PRIMARY_KEY") ?? "";
  if (cloakKey !== "") {
    const decoded = Buffer.from(cloakKey, "base64");
    const canonical = decoded.toString("base64");
    if (!/^[A-Za-z0-9+/]+={0,2}$/.test(cloakKey) || cloakKey !== canonical) {
      problems.push({ key: "SYMMETRY_CLOAK_PRIMARY_KEY", message: "SYMMETRY_CLOAK_PRIMARY_KEY is not canonical base64" });
    } else if (decoded.length !== 32) {
      problems.push({ key: "SYMMETRY_CLOAK_PRIMARY_KEY", message: "SYMMETRY_CLOAK_PRIMARY_KEY must decode to exactly 32 bytes" });
    } else if (decoded.every((byte) => byte === 0)) {
      problems.push({ key: "SYMMETRY_CLOAK_PRIMARY_KEY", message: "SYMMETRY_CLOAK_PRIMARY_KEY is the all-zero template placeholder" });
    }
  }
  if (values.get("SYMMETRY_DEV_AUTH_BYPASS") === "1" || values.get("SYMMETRY_DEV_AUTH_BYPASS") === "true") {
    problems.push({ key: "SYMMETRY_DEV_AUTH_BYPASS", message: "production auth bypass must not be enabled" });
  }
  return problems;
}

function composeArgs(options: SmokeOptions, rest: readonly string[]): string[] {
  return ["compose", "-f", options.composeFile, "--env-file", options.envFile, ...rest];
}

function run(command: string, args: readonly string[], timeoutMs = 120_000, env: NodeJS.ProcessEnv = process.env): Promise<CommandResult> {
  const { promise, resolve } = Promise.withResolvers<CommandResult>();
  const child = spawn(command, [...args], { env, stdio: ["ignore", "pipe", "pipe"], windowsHide: true });
  let stdout = "";
  let stderr = "";
  let settled = false;
  const settle = (code: number): void => {
    if (settled) return;
    settled = true;
    clearTimeout(timer);
    resolve({ code, stdout, stderr });
  };
  const timer = setTimeout(() => {
    stderr += `\n${command} timed out after ${String(timeoutMs)}ms`;
    child.kill("SIGKILL");
  }, timeoutMs);
  child.stdout.setEncoding("utf8");
  child.stderr.setEncoding("utf8");
  child.stdout.on("data", (chunk: string) => {
    if (stdout.length < CAPTURE_LIMIT) stdout += chunk;
  });
  child.stderr.on("data", (chunk: string) => {
    if (stderr.length < CAPTURE_LIMIT) stderr += chunk;
  });
  child.on("error", (error) => {
    stderr += `\nspawn error: ${String(error)}`;
    settle(-1);
  });
  child.on("close", (code) => settle(code ?? -1));
  return promise;
}

/** Streams a long interactive command to the owner while still capturing bounded output. */
function runStreaming(command: string, args: readonly string[], timeoutMs: number, env: NodeJS.ProcessEnv): Promise<CommandResult> {
  const { promise, resolve } = Promise.withResolvers<CommandResult>();
  const child = spawn(command, [...args], { env, stdio: ["ignore", "pipe", "pipe"], windowsHide: true });
  let stdout = "";
  let stderr = "";
  let settled = false;
  const settle = (code: number): void => {
    if (settled) return;
    settled = true;
    clearTimeout(timer);
    resolve({ code, stdout, stderr });
  };
  const timer = setTimeout(() => {
    stderr += `\n${command} timed out after ${String(timeoutMs)}ms`;
    child.kill("SIGKILL");
  }, timeoutMs);
  child.stdout.setEncoding("utf8");
  child.stderr.setEncoding("utf8");
  child.stdout.on("data", (chunk: string) => {
    process.stdout.write(chunk);
    if (stdout.length < CAPTURE_LIMIT) stdout += chunk;
  });
  child.stderr.on("data", (chunk: string) => {
    process.stderr.write(chunk);
    if (stderr.length < CAPTURE_LIMIT) stderr += chunk;
  });
  child.on("error", (error) => {
    stderr += `\nspawn error: ${String(error)}`;
    settle(-1);
  });
  child.on("close", (code) => settle(code ?? -1));
  return promise;
}

interface ResidentHandle {
  readonly stop: () => Promise<void>;
}

/**
 * Starts the resident `symmetryd serve` that owns the throwaway state database. Runtime
 * subcommands such as `heartbeat` are thin clients of that process and fail closed without it.
 */
async function startResidentServe(daemon: string, statePath: string, env: NodeJS.ProcessEnv): Promise<ResidentHandle> {
  const child = spawn(daemon, ["serve", "--state", statePath], { env, stdio: ["ignore", "pipe", "pipe"], windowsHide: true });
  let stderr = "";
  let exited = false;
  const exitedPromise = new Promise<void>((settle) => {
    child.on("close", () => {
      exited = true;
      settle();
    });
  });
  child.stderr.setEncoding("utf8");
  child.stderr.on("data", (chunk: string) => {
    if (stderr.length < CAPTURE_LIMIT) stderr += chunk;
  });
  child.on("error", (error) => {
    stderr += `\nspawn error: ${String(error)}`;
  });
  const stop = async (): Promise<void> => {
    if (exited) return;
    child.kill("SIGTERM");
    const killed = await Promise.race([exitedPromise.then(() => true), sleep(15_000).then(() => false)]);
    if (!killed) {
      child.kill("SIGKILL");
      await exitedPromise;
    }
  };
  const deadline = Date.now() + 60_000;
  while (Date.now() < deadline) {
    if (exited) throw new Error(`symmetryd serve exited before it was ready: ${stderr.trim()}`);
    const status = await run(daemon, ["status", "--state", statePath], 30_000, env);
    if (status.code === 0 && status.stdout.includes("resident: running")) {
      return { stop };
    }
    await sleep(250);
  }
  await stop();
  throw new Error(`symmetryd serve did not become ready: ${stderr.trim()}`);
}

function describeFailure(label: string, result: CommandResult): string {
  const output = [result.stdout.trim(), result.stderr.trim()].filter((part) => part !== "").join("\n");
  return `${label} exited ${String(result.code)}${output === "" ? "" : `\n${output}`}`;
}

async function fetchJson(url: string): Promise<{ readonly status: number; readonly body: Record<string, unknown> | null }> {
  const response = await fetch(url, { signal: AbortSignal.timeout(30_000), headers: { accept: "application/json" } });
  const text = await response.text();
  let body: Record<string, unknown> | null = null;
  if (text !== "") {
    const parsed: unknown = JSON.parse(text);
    if (typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)) body = parsed as Record<string, unknown>;
  }
  return { status: response.status, body };
}

async function waitForHealth(origin: string, waitSeconds: number): Promise<Record<string, unknown>> {
  const deadline = Date.now() + waitSeconds * 1000;
  let last = "";
  for (;;) {
    try {
      const health = await fetchJson(`${origin}/healthz`);
      if (health.status === 200 && health.body?.["status"] === "ok") return health.body;
      last = `HTTP ${String(health.status)} ${JSON.stringify(health.body)}`;
    } catch (error) {
      last = error instanceof Error ? error.message : String(error);
    }
    if (Date.now() >= deadline) throw new Error(`/healthz did not answer {"status":"ok"} within ${String(waitSeconds)}s: ${last}`);
    await sleep(2000);
  }
}

/** The tag subject must be the clean checkout whose artifacts the smoke just exercised. */
async function repositoryHead(): Promise<string> {
  const status = await run("git", ["status", "--porcelain", "--untracked-files=no"], 60_000);
  if (status.code !== 0) throw new Error(describeFailure("git status", status));
  if (status.stdout.trim() !== "") {
    throw new Error(`the tracked working tree is dirty; commit or stash before release acceptance:\n${status.stdout.trim()}`);
  }
  const head = await run("git", ["rev-parse", "HEAD"], 60_000);
  if (head.code !== 0) throw new Error(describeFailure("git rev-parse HEAD", head));
  return validateCommit(head.stdout);
}

async function verifyDaemon(options: SmokeOptions, version: string, head: string): Promise<DaemonIdentity> {
  const result = await run(options.daemon, ["version"], 60_000);
  if (result.code !== 0) throw new Error(describeFailure(`${options.daemon} version`, result));
  return verifyDaemonIdentity(parseDaemonVersion(result.stdout), version, head);
}

function sleep(milliseconds: number): Promise<void> {
  const { promise, resolve } = Promise.withResolvers<void>();
  setTimeout(resolve, milliseconds);
  return promise;
}

async function verifyMigrate(options: SmokeOptions): Promise<void> {
  const ps = await run("docker", composeArgs(options, ["ps", "-aq", "control-migrate"]), 120_000);
  if (ps.code !== 0) throw new Error(describeFailure("docker compose ps control-migrate", ps));
  const container = ps.stdout.trim();
  if (container === "") throw new Error("control-migrate container was not created; run compose up first");
  const deadline = Date.now() + 240_000;
  for (;;) {
    const inspect = await run("docker", ["inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", container], 60_000);
    if (inspect.code !== 0) throw new Error(describeFailure("docker inspect control-migrate", inspect));
    const [status, exit = ""] = inspect.stdout.trim().split(" ");
    if (status === "exited") {
      if (exit !== "0") throw new Error(`SymmetryControl.Release.migrate() exited ${exit}`);
      return;
    }
    if (status === "dead" || status === "created" || status === "paused") {
      throw new Error(`control-migrate is ${String(status)} instead of running/exited`);
    }
    if (Date.now() >= deadline) throw new Error(`control-migrate did not exit within 240s (last status ${String(status)})`);
    await sleep(1000);
  }
}

async function verifyControl(origin: string, tenantId: string, clientId: string): Promise<void> {
  const retired = await fetch(`${origin}/api/v1/runs`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: "not-json",
    signal: AbortSignal.timeout(30_000),
  });
  const retiredBody: unknown = await retired.json();
  if (
    retired.status !== 410 ||
    typeof retiredBody !== "object" ||
    retiredBody === null ||
    (retiredBody as Record<string, unknown>)["error"] !== "protocol_retired"
  ) {
    throw new Error(`POST /api/v1/runs answered ${String(retired.status)} ${JSON.stringify(retiredBody)}; want 410 protocol_retired`);
  }

  const auth = await fetchJson(`${origin}/api/v2/auth/config`);
  if (auth.status !== 200 || auth.body === null) {
    throw new Error(`GET /api/v2/auth/config answered ${String(auth.status)}: ${JSON.stringify(auth.body)}`);
  }
  const expectedAuthority = `https://login.microsoftonline.com/${tenantId}/v2.0`;
  if (auth.body["authority_url"] !== expectedAuthority) {
    throw new Error(`authority_url is ${JSON.stringify(auth.body["authority_url"])}, want ${expectedAuthority}`);
  }
  if (auth.body["client_id"] !== clientId) throw new Error("auth_config client_id does not match ENTRA_CLIENT_ID");
  if (auth.body["enroll_scope"] !== `api://${clientId}/Instance.Enroll`) {
    throw new Error(`enroll_scope is ${JSON.stringify(auth.body["enroll_scope"])}, want api://${clientId}/Instance.Enroll`);
  }

  const portal = await fetch(`${origin}/portal`, { signal: AbortSignal.timeout(30_000) });
  const html = await portal.text();
  if (portal.status !== 200 || !html.includes('<div id="root"></div>')) {
    throw new Error(`GET /portal answered ${String(portal.status)} without the built Solid shell`);
  }
}

async function guideBrowserLogin(origin: string): Promise<void> {
  process.stdout.write(
    `\n[owner click 1/2] Open ${origin}/portal and sign in with Microsoft Entra.\n` +
      "  Confirm the Solid shell loads with your real Entra display name.\n",
  );
  const readline = createInterface({ input: process.stdin, output: process.stdout });
  try {
    await readline.question("Press Enter once the browser shows the signed-in shell: ");
  } finally {
    readline.close();
  }
}

function instanceIdFromOutput(output: string): string {
  const match = /instance ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/i.exec(output);
  if (match?.[1] === undefined) {
    throw new Error(`symmetryd did not report an instance id: ${output.trim()}`);
  }
  return match[1];
}

async function revokeSmokeInstance(options: SmokeOptions, instanceId: string): Promise<void> {
  if (!GUID.test(instanceId)) throw new Error(`refusing to revoke a non-UUID instance id: ${JSON.stringify(instanceId)}`);
  // The validated UUID is the only value interpolated; the running control node cannot read
  // `docker exec -e` variables because the rpc expression executes inside that node.
  const code =
    `id = "${instanceId}"; ` +
    `[owner] = SymmetryControl.Repo.query!("SELECT owner_user_id::text FROM instances WHERE id = $1", [Ecto.UUID.dump!(id)]).rows |> List.flatten(); ` +
    `IO.inspect(SymmetryControl.Accounts.revoke_instance(id, owner), label: "SMOKE_REVOKE")`;
  const result = await run(
    "docker",
    composeArgs(options, ["exec", "-T", "control", "/app/bin/symmetry_control", "rpc", code]),
    120_000,
  );
  if (result.code !== 0) throw new Error(describeFailure("revoking the smoke instance", result));
  if (!result.stdout.includes("SMOKE_REVOKE: :ok")) {
    throw new Error(`revoking the smoke instance did not return :ok:\n${result.stdout.trim()}\n${result.stderr.trim()}`);
  }
}

function printPlan(options: SmokeOptions, tlsMode: string): void {
  const compose = `docker ${composeArgs(options, options.start ? ["up", "-d"] : ["ps", "control"]).join(" ")}`;
  process.stdout.write(
    `[dry-run] release ${releaseTag(options.version)}\n` +
      `[dry-run] env ${options.envFile}\n` +
      `[dry-run] compose ${options.composeFile}\n` +
      `[dry-run] Traefik v3 edge in ${tlsMode} mode\n` +
      (options.start ? `[dry-run] start ${compose}\n` : "[dry-run] require an already-running deployment (--no-start)\n") +
      "[dry-run] verify the tracked tree is clean and bind the tag to git HEAD\n" +
      "[dry-run] verify control-migrate exited 0\n" +
      `[dry-run] verify /healthz reports Control version ${options.version}\n` +
      "[dry-run] verify /api/v2/auth/config and /api/v1/runs -> 410\n" +
      `[dry-run] verify ${options.daemon} version is ${options.version} or ${options.version}-dev\n` +
      "[dry-run] print the browser PKCE click and wait for the owner\n" +
      `[dry-run] run ${options.daemon} enroll --state <temp>/state.db --hostname live-entra-smoke-<8-hex> --control <origin>\n` +
      `[dry-run] verify ${options.daemon} status and ${options.daemon} heartbeat\n` +
      "[dry-run] revoke only that enrolled instance through the running control release rpc and delete the state dir\n" +
      `[dry-run] print: ${tagCommand(options.version, null)}\n`,
  );
}

async function main(): Promise<number> {
  let parsed: ParsedArguments;
  try {
    parsed = parseArgs(process.argv.slice(2));
  } catch (error) {
    process.stderr.write(`${error instanceof Error ? error.message : String(error)}\n\n${usage()}`);
    return 2;
  }
  if (parsed.mode === "help") {
    process.stdout.write(usage());
    return 0;
  }
  const options = parsed.options;

  if (!existsSync(options.composeFile)) {
    process.stderr.write(`compose file not found: ${options.composeFile}\n`);
    return 2;
  }
  if (!existsSync(options.envFile)) {
    process.stderr.write(`env file not found: ${options.envFile} (copy .env.production.example and fill every placeholder)\n`);
    return 2;
  }

  const values = parseEnvironmentFile(readFileSync(options.envFile, "utf8"));
  const problems = validateEnvironment(values);
  if (problems.length > 0) {
    for (const problem of problems) process.stderr.write(`[env] ${problem.key}: ${problem.message}\n`);
    return 2;
  }
  if (options.dryRun) {
    printPlan(options, (values.get("SYMMETRY_TLS_MODE") ?? "").trim() || DEFAULT_TLS_MODE);
    process.stdout.write(`[dry-run] tag command: ${tagCommand(options.version, null)}\n`);
    return 0;
  }

  const origin = new URL(values.get("SYMMETRY_PUBLIC_ORIGIN") ?? "").origin;
  const tenantId = values.get("ENTRA_TENANT_ID") ?? "";
  const clientId = values.get("ENTRA_CLIENT_ID") ?? "";
  const head = await repositoryHead();
  const daemonIdentity = await verifyDaemon(options, options.version, head);
  process.stdout.write(`[smoke] release ${releaseTag(options.version)} against ${origin}\n`);
  process.stdout.write(`[smoke] acceptance subject git HEAD ${head}\n`);
  process.stdout.write(
    `[smoke] ${options.daemon} version ${daemonIdentity.version}` +
      `${daemonIdentity.commit === null ? " (local build)" : ` (commit ${daemonIdentity.commit})`}\n`,
  );

  if (options.start) {
    process.stdout.write("[smoke] docker compose up -d\n");
    const up = await run("docker", composeArgs(options, ["up", "-d"]), 900_000);
    if (up.code !== 0) throw new Error(describeFailure("docker compose up", up));
  }
  await verifyMigrate(options);
  process.stdout.write("[smoke] control-migrate exited 0\n");
  const controlVersion = verifyControlVersion(await waitForHealth(origin, options.waitSeconds), options.version);
  process.stdout.write(`[smoke] /healthz reports Control version ${controlVersion}\n`);
  await verifyControl(origin, tenantId, clientId);
  process.stdout.write("[smoke] auth_config is pinned, /portal is the built shell, /api/v1 is retired\n");

  await guideBrowserLogin(origin);

  const stateDir = mkdtempSync(join(tmpdir(), "symmetry-live-smoke-"));
  const statePath = join(stateDir, "state.db");
  const hostname = `live-entra-smoke-${randomBytes(4).toString("hex")}`;
  process.stdout.write(`[smoke] throwaway daemon hostname ${hostname}\n`);
  const daemonEnv: NodeJS.ProcessEnv = {
    ...process.env,
    SYMMETRY_STATE_DB: statePath,
    // `symmetryd heartbeat` has no --control flag; it resolves the enrolled Control URL from here.
    SYMMETRY_CONTROL_URL: origin,
  };
  let instanceId: string | null = null;
  let resident: ResidentHandle | null = null;
  let failure: unknown = null;
  try {
    process.stdout.write(`\n[owner click 2/2] Running ${options.daemon} enroll; approve the printed device code.\n`);
    const enroll = await runStreaming(
      options.daemon,
      ["enroll", "--state", statePath, "--hostname", hostname, "--control", origin],
      options.enrollTimeoutSeconds * 1000,
      daemonEnv,
    );
    if (enroll.code !== 0) throw new Error(describeFailure("symmetryd enroll", enroll));
    if (!enroll.stdout.includes("Enrolled instance")) throw new Error("symmetryd enroll did not confirm the enrollment");
    instanceId = instanceIdFromOutput(enroll.stdout);
    process.stdout.write(`[smoke] symmetryd enroll exited 0 (${instanceId})\n`);

    const status = await run(options.daemon, ["status", "--state", statePath], 120_000, daemonEnv);
    if (status.code !== 0) throw new Error(describeFailure("symmetryd status", status));
    if (instanceIdFromOutput(status.stdout) !== instanceId) {
      throw new Error("symmetryd status reported a different instance id than the enrollment");
    }
    process.stdout.write(`[smoke] enrolled throwaway instance ${instanceId}\n`);

    resident = await startResidentServe(options.daemon, statePath, daemonEnv);
    process.stdout.write("[smoke] symmetryd serve owns the throwaway state database\n");

    const heartbeat = await run(options.daemon, ["heartbeat"], 120_000, daemonEnv);
    if (heartbeat.code !== 0) throw new Error(describeFailure("symmetryd heartbeat", heartbeat));
    process.stdout.write("[smoke] symmetryd heartbeat accepted by Control\n");
  } catch (error) {
    failure = error;
  } finally {
    try {
      if (resident !== null) {
        await resident.stop();
        resident = null;
        process.stdout.write("[smoke] symmetryd serve stopped\n");
      }
    } catch (error) {
      failure ??= error;
    }
    try {
      if (instanceId !== null) {
        await revokeSmokeInstance(options, instanceId);
        process.stdout.write(`[smoke] revoked throwaway instance ${instanceId}\n`);
      }
    } catch (error) {
      failure ??= error;
    }
    rmSync(stateDir, { recursive: true, force: true });
    process.stdout.write("[smoke] removed the throwaway daemon state directory\n");
  }
  if (failure !== null) throw failure;

  process.stdout.write(
    `\n[live Entra smoke] verified acceptance subject\n` +
      `  git HEAD   ${head}\n` +
      `  Control    ${controlVersion} at ${origin}\n` +
      `  symmetryd  ${daemonIdentity.version}${daemonIdentity.commit === null ? " (local build, no commit metadata)" : ` (commit ${daemonIdentity.commit})`}\n\n` +
      `[live Entra smoke] PASS for ${releaseTag(options.version)}.\n` +
      "Only the owner tag cut remains; this script never runs it:\n" +
      `  ${tagCommand(options.version, head)}\n` +
      "Then confirm .github/workflows/release.yml publishes symmetryd binaries, SHA256SUMS, and the GHCR image.\n",
  );
  return 0;
}

function isDirectRun(): boolean {
  const entry = process.argv[1];
  if (entry === undefined) return false;
  return resolve(entry) === resolve(fileURLToPath(import.meta.url));
}

if (isDirectRun()) {
  main()
    .then((code) => {
      process.exitCode = code;
    })
    .catch((error: unknown) => {
      process.stderr.write(`[smoke] FAIL: ${error instanceof Error ? (error.stack ?? error.message) : String(error)}\n`);
      process.exitCode = 1;
    });
}
