import { randomUUID } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { dockerProblem } from "../lib/docker.ts";
import { tail } from "../lib/process.ts";
import { at, isRecord, records, strings, text } from "../lib/shape.ts";
import type { Check, HarnessContext, ProcessResult } from "../lib/types.ts";
import { fetchWithTimeout } from "./smoke-release.ts";

const SOLO_VOLUME = "/var/lib/symmetry";
const PG_IMAGE = "postgres:18.6-alpine";
const PG_SOCKET = "/var/lib/symmetry/run";
const PG_PORT = "5432";
const DATABASE = "symmetry_control";
const DATABASE_USER = "symmetry";
const TENANT_ID = "33333333-3333-3333-3333-333333333333";
const CLIENT_ID = "44444444-4444-4444-4444-444444444444";
const ZERO_CLOAK_VALUE = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=";
const DEFAULT_PORT = 15080;
const HEALTH_TIMEOUT_MS = 360_000;
const POLL_INTERVAL_MS = 2_000;
const UUIDV7 = /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const DATABASE_SETTING = /^(?:DATABASE_URL|PG(?:HOST|PORT|DATABASE|USER|PASSWORD|SSLMODE|SSLROOTCERT)|SYMMETRY_DB_.*|AWS_[A-Z0-9_]+)$/;
const CLEAN_COMPOSE_ENV: NodeJS.ProcessEnv = Object.freeze({
  SECRET_KEY_BASE: undefined,
  PHX_HOST: undefined,
  SYMMETRY_PUBLIC_ORIGIN: undefined,
  ENTRA_TENANT_ID: undefined,
  ENTRA_CLIENT_ID: undefined,
  SYMMETRY_CLOAK_PRIMARY_KEY_ID: undefined,
  SYMMETRY_CLOAK_PRIMARY_KEY: undefined,
});

export interface SoloLifecycleOptions {
  image?: string;
  port?: number;
  logDir?: string;
  healthTimeoutMs?: number;
}

function soloImageName(context: HarnessContext): string {
  return context.env.SYMMETRY_SOLO_IMAGE ?? "symmetry-solo:ci";
}

function soloPort(context: HarnessContext, override?: number): number {
  const port = override ?? Number(context.env.SYMMETRY_SOLO_PORT ?? String(DEFAULT_PORT));
  if (!Number.isInteger(port) || port <= 0 || port > 65535) {
    throw new Error(`invalid solo smoke port: ${String(port)}`);
  }
  return port;
}

function unique(prefix: string): string {
  return `${prefix}-${randomUUID().slice(0, 8)}`;
}

function requireText(actual: unknown, expected: string, message: string): void {
  if (actual !== expected) {
    throw new Error(`${message}: got ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`);
  }
}

function requireMatches(actual: string, pattern: RegExp, message: string): void {
  if (!pattern.test(actual)) throw new Error(`${message}: got ${JSON.stringify(actual)}`);
}

function requireIncludes(haystack: string, needle: string, message: string): void {
  if (!haystack.includes(needle)) throw new Error(`${message}: missing ${JSON.stringify(needle)}`);
}

function requireExcludes(haystack: string, needle: string, message: string): void {
  if (haystack.includes(needle)) throw new Error(`${message}: unexpected ${JSON.stringify(needle)}`);
}

function requireOccurrences(haystack: string, needle: string, minimum: number, message: string): void {
  const count = haystack.split(needle).length - 1;
  if (count < minimum) {
    throw new Error(`${message}: found ${count} occurrences of ${JSON.stringify(needle)}, want at least ${minimum}`);
  }
}

/** Docker Compose renders durations such as "1m0s"; convert them to whole seconds. */
export function composeDurationSeconds(value: string): number {
  const trimmed = value.trim();
  const match = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?$/.exec(trimmed);
  if (trimmed === "" || !match) throw new Error(`invalid Compose duration ${JSON.stringify(value)}`);
  return Number(match[1] ?? 0) * 3600 + Number(match[2] ?? 0) * 60 + Number(match[3] ?? 0);
}

function jsonObject(body: string, label: string): Record<string, unknown> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    throw new Error(`${label} did not return JSON: ${body.slice(0, 300)}`);
  }
  if (!isRecord(parsed)) throw new Error(`${label} did not return a JSON object: ${body.slice(0, 300)}`);
  return parsed;
}

/** Reads the release version from control/mix.exs so the image never hardcodes it. */
export function controlVersion(root: string): string {
  const mix = readFileSync(path.join(root, "control", "mix.exs"), "utf8");
  const versions = [...mix.matchAll(/\bversion:\s*"([^"]+)"/g)].map((match) => match[1]);
  const version = versions.length === 1 ? versions[0] : undefined;
  if (version === undefined || !/^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/.test(version)) {
    throw new Error(`control/mix.exs must declare exactly one version, found ${JSON.stringify(versions)}`);
  }
  return version;
}

/** Reads the protocol version from the generated manifest so the smoke never hardcodes it. */
export function protocolVersion(root: string): string {
  const parsed: unknown = JSON.parse(readFileSync(path.join(root, "contracts", "generated", "protocol-manifest.json"), "utf8"));
  const version = isRecord(parsed) ? parsed["protocol_version"] : undefined;
  if (typeof version !== "string" || version === "") {
    throw new Error("contracts/generated/protocol-manifest.json has no protocol_version");
  }
  return version;
}

/** /healthz must report the release version baked into control/mix.exs. */
export function healthzVersion(body: string, expected: string): string {
  const parsed = jsonObject(body, "/healthz");
  if (parsed["status"] !== "ok") throw new Error(`/healthz status is ${JSON.stringify(parsed["status"])}, want "ok"`);
  const version = parsed["version"];
  if (typeof version !== "string" || version === "") {
    throw new Error(`/healthz did not report a version: ${body.slice(0, 300)}`);
  }
  if (version !== expected) {
    throw new Error(`/healthz reports version ${JSON.stringify(version)}, want ${JSON.stringify(expected)} from control/mix.exs`);
  }
  return version;
}

/** `docker image inspect --format '{{json .Config}}'` output for the solo image. */
export function assertSoloImageConfig(raw: string): void {
  const parsed = jsonObject(raw, "solo image config");
  requireText(parsed["User"], "65532:65532", "solo image must run as the deterministic non-root 65532:65532");
  const volumes = parsed["Volumes"];
  if (!isRecord(volumes) || Object.keys(volumes).join() !== SOLO_VOLUME) {
    throw new Error(`solo image must declare exactly the ${SOLO_VOLUME} volume, found ${JSON.stringify(volumes)}`);
  }
  const exposed = parsed["ExposedPorts"];
  if (!isRecord(exposed) || Object.keys(exposed).join() !== "4000/tcp") {
    throw new Error(`solo image must expose only 4000/tcp, found ${JSON.stringify(exposed)}`);
  }
  const healthcheck = parsed["Healthcheck"];
  if (!isRecord(healthcheck) || !JSON.stringify(healthcheck["Test"]).includes("healthcheck")) {
    throw new Error("solo image must declare the symmetry-solo healthcheck");
  }
  requireText(parsed["StopSignal"], "SIGTERM", "solo image must stop on SIGTERM");
  if (strings(parsed["Entrypoint"]).join() !== "/usr/local/bin/symmetry-solo") {
    throw new Error(`solo image entrypoint is ${JSON.stringify(parsed["Entrypoint"])}`);
  }
  if (strings(parsed["Cmd"]).join() !== "run") {
    throw new Error(`solo image command is ${JSON.stringify(parsed["Cmd"])}`);
  }
  if (!strings(parsed["Env"]).includes("RELEASE_DISTRIBUTION=none")) {
    throw new Error("solo image must set RELEASE_DISTRIBUTION=none: no epmd listener and no usable node cookie");
  }
}

function environmentOf(document: unknown, service: string): Record<string, unknown> {
  const environment = at(document, "services", service, "environment");
  return isRecord(environment) ? environment : {};
}

function serviceNames(document: unknown): string[] {
  const services = at(document, "services");
  return isRecord(services) ? Object.keys(services).sort() : [];
}

/** Solo mode: one container, one volume, and no operator-supplied database settings. */
export function assertSoloCompose(document: unknown): void {
  if (serviceNames(document).join() !== "control") {
    throw new Error(`compose.solo.yaml must declare only the control service, found ${serviceNames(document).join(", ")}`);
  }
  const environment = environmentOf(document, "control");
  for (const name of Object.keys(environment)) {
    if (DATABASE_SETTING.test(name)) {
      throw new Error(`compose.solo.yaml must not forward ${name}; the solo supervisor owns the bundled database`);
    }
  }
  if (Object.hasOwn(environment, "SYMMETRY_DEV_AUTH_BYPASS")) {
    throw new Error("compose.solo.yaml must not forward SYMMETRY_DEV_AUTH_BYPASS");
  }
  for (const name of [
    "PHX_HOST",
    "SECRET_KEY_BASE",
    "SYMMETRY_PUBLIC_ORIGIN",
    "ENTRA_TENANT_ID",
    "ENTRA_CLIENT_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY",
  ]) {
    if (text(environment[name]).trim() === "") {
      throw new Error(`compose.solo.yaml must forward the required ${name}`);
    }
  }
  const mounts = records(at(document, "services", "control", "volumes"));
  if (mounts.length !== 1 || text(mounts[0]?.["target"]) !== SOLO_VOLUME) {
    throw new Error(`compose.solo.yaml control must mount exactly ${SOLO_VOLUME}, found ${JSON.stringify(mounts)}`);
  }
  const ports = records(at(document, "services", "control", "ports"));
  if (ports.length !== 1 || String(ports[0]?.["target"]) !== "4000") {
    throw new Error(`compose.solo.yaml must publish only the control port, found ${JSON.stringify(ports)}`);
  }
  const hostIP = text(ports[0]?.["host_ip"]);
  if (hostIP !== "127.0.0.1" && hostIP !== "::1") {
    throw new Error(`compose.solo.yaml default port binding must be loopback, found host_ip=${JSON.stringify(hostIP)}`);
  }
  const volumes = at(document, "volumes");
  if (!isRecord(volumes) || Object.keys(volumes).join() !== "symmetry_solo_data") {
    throw new Error(`compose.solo.yaml must declare exactly the symmetry_solo_data volume, found ${JSON.stringify(volumes)}`);
  }
  const graceText = text(at(document, "services", "control", "stop_grace_period"));
  if (graceText.trim() === "") {
    throw new Error("compose.solo.yaml control must set stop_grace_period: 60s for the ordered shutdown");
  }
  const grace = composeDurationSeconds(graceText);
  if (grace < 60) {
    throw new Error(`compose.solo.yaml control stop_grace_period is ${graceText}, want at least 60s`);
  }
}

/** Bundled-PG overlay: a pinned PostgreSQL 18 container the control services reach through split PG*. */
export function assertBundledCompose(document: unknown): void {
  if (!serviceNames(document).includes("postgres")) {
    throw new Error("compose.bundled.yaml must add a postgres service");
  }
  const image = text(at(document, "services", "postgres", "image"));
  if (!/^postgres:18(?:\.[0-9]+)?(?:-[a-z0-9-]+)?$/.test(image)) {
    throw new Error(`compose.bundled.yaml postgres image is ${JSON.stringify(image)}, want a PostgreSQL 18 image`);
  }
  const healthcheckTest = at(document, "services", "postgres", "healthcheck", "test");
  const healthcheckText = Array.isArray(healthcheckTest) ? strings(healthcheckTest).join(" ") : text(healthcheckTest);
  requireIncludes(healthcheckText, "pg_isready", "compose.bundled.yaml postgres healthcheck is not pg_isready");
  const networks = at(document, "services", "postgres", "networks");
  if (!isRecord(networks) || !Object.hasOwn(networks, "database")) {
    throw new Error("compose.bundled.yaml postgres must join the database network");
  }
  const postgresMounts = records(at(document, "services", "postgres", "volumes"));
  if (!postgresMounts.some((mount) => text(mount["target"]) === "/var/lib/postgresql")) {
    throw new Error("compose.bundled.yaml postgres must persist /var/lib/postgresql");
  }
  requireText(
    text(at(document, "services", "control-migrate", "depends_on", "postgres", "condition")),
    "service_healthy",
    "compose.bundled.yaml control-migrate must wait for a healthy bundled postgres",
  );
  for (const service of ["control", "control-migrate"]) {
    const environment = environmentOf(document, service);
    requireText(environment["DATABASE_URL"], "", `compose.bundled.yaml ${service} DATABASE_URL must stay empty for split configuration`);
    requireText(environment["PGHOST"], "postgres", `compose.bundled.yaml ${service} PGHOST`);
    requireText(environment["PGDATABASE"], DATABASE, `compose.bundled.yaml ${service} PGDATABASE`);
    requireText(environment["PGUSER"], DATABASE_USER, `compose.bundled.yaml ${service} PGUSER`);
    requireText(environment["PGSSLMODE"], "disable", `compose.bundled.yaml ${service} PGSSLMODE`);
    requireText(environment["PGSSLROOTCERT"], "", `compose.bundled.yaml ${service} PGSSLROOTCERT`);
    requireText(environment["SYMMETRY_DB_AUTH_PROVIDER"], "static", `compose.bundled.yaml ${service} SYMMETRY_DB_AUTH_PROVIDER`);
    if (text(environment["PGPASSWORD"]).trim() === "") {
      throw new Error(`compose.bundled.yaml ${service} PGPASSWORD must come from the environment file`);
    }
  }
  const volumes = at(document, "volumes");
  if (!isRecord(volumes) || !Object.hasOwn(volumes, "symmetry_bundled_pg")) {
    throw new Error("compose.bundled.yaml must declare the symmetry_bundled_pg volume");
  }
}

/** External mode: deployment-provided PostgreSQL 18, so no database container may appear. */
export function assertExternalCompose(document: unknown): void {
  if (serviceNames(document).join() !== "control,control-migrate,edge") {
    throw new Error(`compose.production.yaml must run control, control-migrate and edge, found ${serviceNames(document).join(", ")}`);
  }
  const environment = environmentOf(document, "control");
  if (text(environment["DATABASE_URL"]).trim() === "") {
    throw new Error("compose.production.yaml control must receive the external DATABASE_URL");
  }
}

export function assertDevelopmentCompose(document: unknown): void {
  const names = serviceNames(document);
  for (const service of ["control", "control-migrate", "postgres"]) {
    if (!names.includes(service)) throw new Error(`compose.yaml must declare ${service}, found ${names.join(", ")}`);
  }
  const image = text(at(document, "services", "postgres", "image"));
  if (!/^postgres:18(?:\.[0-9]+)?(?:-[a-z0-9-]+)?$/.test(image)) {
    throw new Error(`compose.yaml postgres image is ${JSON.stringify(image)}, want a PostgreSQL 18 image`);
  }
}

async function docker(context: HarnessContext, args: readonly string[], timeoutMs = 120_000): Promise<ProcessResult> {
  return context.run("docker", args, { cwd: context.root, timeoutMs });
}

async function dockerOk(
  context: HarnessContext,
  args: readonly string[],
  label: string,
  timeoutMs = 120_000,
): Promise<ProcessResult> {
  const result = await docker(context, args, timeoutMs);
  if (result.code !== 0 || result.timedOut) {
    const output = tail(`${result.stdout}\n${result.stderr}`.trim(), 4000);
    throw new Error(`${label} failed (exit ${result.code})${output ? `\n${output}` : ""}`);
  }
  return result;
}

function containerEnvironment(port: number): string[] {
  const values: Record<string, string> = {
    PHX_HOST: "127.0.0.1",
    PORT: "4000",
    SECRET_KEY_BASE: "solo-smoke-only-secret-key-base-0123456789abcdef0123456789abcdef",
    SYMMETRY_PUBLIC_ORIGIN: `http://127.0.0.1:${port}`,
    SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN: "1",
    ENTRA_TENANT_ID: TENANT_ID,
    ENTRA_CLIENT_ID: CLIENT_ID,
    SYMMETRY_CLOAK_PRIMARY_KEY_ID: "solo-smoke-primary",
    SYMMETRY_CLOAK_PRIMARY_KEY: ZERO_CLOAK_VALUE,
  };
  return Object.entries(values).map(([name, value]) => `--env=${name}=${value}`);
}

async function containerLogs(context: HarnessContext, container: string): Promise<string> {
  const result = await docker(context, ["logs", container], 60_000);
  return `${result.stdout}\n${result.stderr}`;
}

async function waitForHealthy(
  context: HarnessContext,
  container: string,
  base: string,
  timeoutMs: number,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const state = await docker(context, ["inspect", "--format", "{{.State.Status}} {{.State.Health.Status}}", container], 30_000);
    const value = state.stdout.trim();
    if (value.startsWith("exited")) {
      throw new Error(`solo container exited before becoming healthy (${value})`);
    }
    if (value === "running healthy") {
      try {
        const response = await fetchWithTimeout(`${base}/healthz`, {}, 5_000);
        if (response.ok) return;
      } catch {
        // The published port may not answer until the release finishes booting.
      }
    }
    await Bun.sleep(POLL_INTERVAL_MS);
  }
  throw new Error(`solo container did not become healthy within ${Math.round(timeoutMs / 1000)}s`);
}

async function waitForExit(context: HarnessContext, container: string, timeoutMs: number): Promise<number> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const status = await dockerOk(context, ["inspect", "--format", "{{.State.Status}}", container], "container status", 30_000);
    if (status.stdout.trim() === "exited") {
      const code = await dockerOk(context, ["inspect", "--format", "{{.State.ExitCode}}", container], "exit code", 30_000);
      return Number(code.stdout.trim());
    }
    await Bun.sleep(500);
  }
  throw new Error(`solo container did not terminate within ${Math.round(timeoutMs / 1000)}s after a managed child was killed`);
}

async function execCapture(context: HarnessContext, container: string, args: readonly string[]): Promise<string> {
  const result = await dockerOk(context, ["exec", container, ...args], `docker exec ${args.join(" ")}`, 60_000);
  return result.stdout.trim();
}

function psql(context: HarnessContext, container: string, sql: string): Promise<string> {
  return execCapture(context, container, [
    "psql",
    "-h", PG_SOCKET,
    "-p", PG_PORT,
    "-U", DATABASE_USER,
    "-d", DATABASE,
    "-v", "ON_ERROR_STOP=1",
    "-q",
    "-tAc", sql,
  ]);
}

async function assertAsset(base: string, assetPath: string, wantType: string): Promise<void> {
  const response = await fetchWithTimeout(`${base}${assetPath}`, {}, 30_000);
  if (response.status !== 200) throw new Error(`${assetPath} answered ${response.status}, want 200`);
  const contentType = response.headers.get("content-type") ?? "";
  if (!contentType.includes(wantType)) {
    throw new Error(`${assetPath} answered 200 as ${contentType}, want a ${wantType} content type`);
  }
}

async function assertPortal(base: string): Promise<void> {
  const portal = await fetchWithTimeout(`${base}/portal`, {}, 30_000);
  if (!portal.ok) throw new Error(`/portal answered ${portal.status}, want 200`);
  if (!portal.body.includes('<div id="root"></div>')) throw new Error("/portal is not the built Solid shell");
  const asset = portal.body.match(/\/portal\/assets\/[^"]*\.js/)?.[0];
  const style = portal.body.match(/\/portal\/assets\/[^"]*\.css/)?.[0];
  if (!asset || !style) throw new Error("/portal does not reference built Solid JavaScript and CSS assets");
  await assertAsset(base, asset, "javascript");
  await assertAsset(base, style, "text/css");
}

async function assertHttpSurface(base: string, version: string, protocol: string): Promise<void> {
  const healthz = await fetchWithTimeout(`${base}/healthz`, {}, 30_000);
  if (!healthz.ok) throw new Error(`/healthz answered ${healthz.status}, want 200`);
  healthzVersion(healthz.body, version);
  await assertPortal(base);

  const retired = await fetchWithTimeout(
    `${base}/api/v1/runs`,
    { method: "POST", headers: { "content-type": "application/json" }, body: "not-json" },
    30_000,
  );
  if (retired.status !== 410) throw new Error(`/api/v1/* answered ${retired.status}, want 410`);
  requireText(jsonObject(retired.body, "/api/v1/*")["error"], "protocol_retired", "/api/v1/* error");

  const auth = await fetchWithTimeout(
    `${base}/api/v2/auth/config`,
    { headers: { "x-symmetry-protocol-version": protocol } },
    30_000,
  );
  if (!auth.ok) throw new Error(`/api/v2/auth/config answered ${auth.status}, want 200`);
  const authBody = jsonObject(auth.body, "/api/v2/auth/config");
  requireText(text(at(authBody, "schema_version")), "symmetry.v2.auth_config", "/api/v2/auth/config schema");
  requireText(text(at(authBody, "tenant_id")), TENANT_ID, "/api/v2/auth/config tenant_id");
  requireText(text(at(authBody, "client_id")), CLIENT_ID, "/api/v2/auth/config client_id");
  requireText(text(at(authBody, "enroll_scope")), `api://${CLIENT_ID}/Instance.Enroll`, "/api/v2/auth/config enroll_scope");
  requireIncludes(text(at(authBody, "authority_url")), TENANT_ID, "/api/v2/auth/config authority_url");
}

async function assertBundledDatabase(context: HarnessContext, container: string, network: string): Promise<void> {
  requireMatches(await execCapture(context, container, ["postgres", "--version"]), /^postgres \(PostgreSQL\) 18\./, "bundled PostgreSQL major version");
  requireMatches(await psql(context, container, "show server_version"), /^18\./, "served PostgreSQL version");
  requireText(await psql(context, container, "show listen_addresses"), "127.0.0.1", "PostgreSQL must listen on loopback only");
  requireText(await psql(context, container, "show port"), PG_PORT, "PostgreSQL port");
  requireText(await psql(context, container, "select current_database()"), DATABASE, "database name");
  requireMatches(await psql(context, container, "select count(*) from schema_migrations"), /^[1-9][0-9]*$/, "applied migrations");
  requireText(await execCapture(context, container, ["id", "-u"]), "65532", "runtime uid");
  requireText(await execCapture(context, container, ["id", "-g"]), "65532", "runtime gid");
  const writable = await docker(context, ["exec", container, "/usr/bin/test", "-w", "/app/bin/symmetry_control"], 60_000);
  if (writable.code === 0) throw new Error("the /app release must be immutable to the runtime user");

  const ports = (await dockerOk(context, ["port", container], "docker port", 30_000)).stdout;
  requireIncludes(ports, "4000/tcp -> 127.0.0.1:", "control port must be published on loopback");
  requireExcludes(ports, PG_PORT, "PostgreSQL must not be published");

  const epmd = await docker(
    context,
    ["exec", container, "/bin/bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/4369"],
    30_000,
  );
  if (epmd.code === 0) throw new Error("solo container listens on 4369; the release started with Erlang distribution");

  const address = (
    await dockerOk(context, ["inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", container], "container address", 30_000)
  ).stdout.trim();
  if (!/^\d+\.\d+\.\d+\.\d+$/.test(address)) throw new Error(`solo container has no usable network address: ${JSON.stringify(address)}`);
  const probe = await docker(
    context,
    ["run", "--rm", "--network", network, "--entrypoint", "pg_isready", PG_IMAGE, "-h", address, "-p", PG_PORT, "-t", "5"],
    120_000,
  );
  const probeOutput = `${probe.stdout}\n${probe.stderr}`;
  requireText(String(probe.code), "2", `PostgreSQL reachability probe for ${address}:${PG_PORT} (pg_isready exit code)`);
  requireIncludes(probeOutput, "no response", `PostgreSQL reachable on ${address}:${PG_PORT} from another container`);
}

export async function buildSoloImage(context: HarnessContext): Promise<string> {
  const image = soloImageName(context);
  await dockerOk(
    context,
    ["build", "--file", "docker/solo.Dockerfile", "--tag", image, "."],
    "solo image build",
    2_400_000,
  );
  const config = await dockerOk(context, ["image", "inspect", "--format", "{{json .Config}}", image], "solo image config", 60_000);
  assertSoloImageConfig(config.stdout);
  return image;
}

export async function runSoloLifecycle(context: HarnessContext, options: SoloLifecycleOptions = {}): Promise<string> {
  const image = options.image ?? soloImageName(context);
  const port = soloPort(context, options.port);
  const version = controlVersion(context.root);
  const protocol = protocolVersion(context.root);
  const explicitLogDir = options.logDir ?? context.env.SYMMETRY_SOLO_LOG_DIR;
  const retainLogs = Boolean(explicitLogDir);
  const logDir = explicitLogDir ?? mkdtempSync(path.join(tmpdir(), "symmetry-solo-"));
  mkdirSync(logDir, { recursive: true });
  const base = `http://127.0.0.1:${port}`;
  const healthTimeoutMs = options.healthTimeoutMs ?? HEALTH_TIMEOUT_MS;

  const network = unique("symmetry-solo-net");
  const volume = unique("symmetry-solo-data");
  const container = unique("symmetry-solo");
  const runArgs = (): string[] => [
    "run", "--detach",
    "--name", container,
    "--network", network,
    "--publish", `127.0.0.1:${port}:4000`,
    "--volume", `${volume}:${SOLO_VOLUME}`,
    ...containerEnvironment(port),
    image,
  ];

  let succeeded = false;
  try {
    const inspect = await docker(context, ["image", "inspect", image], 60_000);
    if (inspect.code !== 0) throw new Error(`solo image ${image} is missing; run the containers.solo-image check first`);
    await dockerOk(context, ["network", "create", network], "docker network create", 60_000);
    await dockerOk(context, ["volume", "create", volume], "docker volume create", 60_000);
    await dockerOk(context, runArgs(), "start solo container", 120_000);

    await waitForHealthy(context, container, base, healthTimeoutMs);
    await assertHttpSurface(base, version, protocol);
    await assertBundledDatabase(context, container, network);

    const teamID = await psql(
      context,
      container,
      "insert into teams (slug, name) values ('solo-smoke', 'Solo Smoke') returning id",
    );
    if (!UUIDV7.test(teamID)) throw new Error(`teams insert returned ${JSON.stringify(teamID)}, want a uuidv7()`);
    writeFileSync(path.join(logDir, "cold-boot.log"), await containerLogs(context, container));

    // Docker's default stop grace period is 10s: the supervisor must finish its ordered shutdown
    // (release, then PostgreSQL) without Docker escalating to SIGKILL.
    await dockerOk(context, ["stop", container], "graceful stop with Docker's default grace period", 240_000);
    const stopCode = await dockerOk(context, ["inspect", "--format", "{{.State.ExitCode}}", container], "graceful stop exit", 30_000);
    requireText(stopCode.stdout.trim(), "0", "graceful stop must exit 0");
    const stopLogs = await containerLogs(context, container);
    writeFileSync(path.join(logDir, "graceful-stop.log"), stopLogs);
    requireIncludes(stopLogs, "database system is shut down", "PostgreSQL was not shut down gracefully");
    requireExcludes(stopLogs, "was interrupted", "PostgreSQL crashed instead of shutting down");
    requireIncludes(stopLogs, "solo: shutdown complete", "the supervisor did not finish its shutdown sequence");

    await dockerOk(context, ["start", container], "restart solo container", 120_000);
    await waitForHealthy(context, container, base, healthTimeoutMs);
    await assertHttpSurface(base, version, protocol);
    requireText(await psql(context, container, `select name from teams where id = '${teamID}'`), "Solo Smoke", "durable row after restart");
    const restartLogs = await containerLogs(context, container);
    requireIncludes(restartLogs, "database system was shut down at", "restart did not observe a clean shutdown");
    requireExcludes(restartLogs, "was interrupted", "restart required crash recovery");
    requireOccurrences(restartLogs, "running database migrations", 2, "restart did not run the release migrations again before serving");
    requireIncludes(restartLogs, "tls=disable", "restart did not connect to the loopback bundled database");

    await dockerOk(context, ["stop", "--time", "60", container], "stop before recreation", 240_000);
    await dockerOk(context, ["rm", container], "remove solo container", 60_000);
    await dockerOk(context, runArgs(), "recreate solo container", 120_000);
    await waitForHealthy(context, container, base, healthTimeoutMs);
    const recreateLogs = await containerLogs(context, container);
    writeFileSync(path.join(logDir, "recreate.log"), recreateLogs);
    requireIncludes(recreateLogs, "solo: reusing PostgreSQL 18 data directory", "recreated container did not reuse the persisted cluster");
    requireExcludes(recreateLogs, "solo: initializing PostgreSQL 18 data directory", "recreated container re-initialized the cluster");
    requireIncludes(recreateLogs, "running database migrations", "recreated container did not run the release migrations before serving");
    requireText(await psql(context, container, `select name from teams where id = '${teamID}'`), "Solo Smoke", "durable row after recreation");
    await assertHttpSurface(base, version, protocol);

    await dockerOk(context, ["exec", container, "pkill", "-KILL", "-x", "beam.smp"], "kill symmetry_control", 60_000);
    const controlExit = await waitForExit(context, container, 60_000);
    if (controlExit === 0) throw new Error("container exited 0 after its control process was killed");
    const controlCrashLogs = await containerLogs(context, container);
    writeFileSync(path.join(logDir, "control-crash.log"), controlCrashLogs);
    requireIncludes(controlCrashLogs, "solo: symmetry_control exited", "supervisor did not report the control crash");
    requireIncludes(controlCrashLogs, "database system is shut down", "control crash did not shut PostgreSQL down in order");

    await dockerOk(context, ["start", container], "restart after control crash", 120_000);
    await waitForHealthy(context, container, base, healthTimeoutMs);
    const postmasterPID = await execCapture(context, container, ["head", "-n", "1", "/var/lib/symmetry/pgdata/18/postmaster.pid"]);
    if (!/^[1-9][0-9]*$/.test(postmasterPID)) {
      throw new Error(`unexpected postmaster.pid value: ${JSON.stringify(postmasterPID)}`);
    }
    await dockerOk(context, ["exec", container, "kill", "-KILL", postmasterPID], "kill postgres postmaster", 60_000);
    const postgresExit = await waitForExit(context, container, 60_000);
    if (postgresExit === 0) throw new Error("container exited 0 after its PostgreSQL process was killed");
    const postgresCrashLogs = await containerLogs(context, container);
    writeFileSync(path.join(logDir, "postgres-crash.log"), postgresCrashLogs);
    requireIncludes(postgresCrashLogs, "solo: PostgreSQL exited", "supervisor did not report the PostgreSQL crash");

    succeeded = true;
    return retainLogs ? `solo lifecycle passed (transcript: ${logDir})` : "solo lifecycle passed";
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    const logs = await docker(context, ["logs", container], 30_000).catch(() => null);
    const transcript = logs ? `${logs.stdout}\n${logs.stderr}` : "";
    if (logs) writeFileSync(path.join(logDir, "failure.log"), transcript);
    const excerpt = tail(transcript.trim(), 4000);
    throw new Error(`${message}${excerpt ? `\n${excerpt}` : ""} (logs: ${logDir})`);
  } finally {
    await docker(context, ["rm", "--force", container], 120_000).catch(() => undefined);
    await docker(context, ["volume", "rm", "--force", volume], 60_000).catch(() => undefined);
    await docker(context, ["network", "rm", network], 60_000).catch(() => undefined);
    if (succeeded && !retainLogs) rmSync(logDir, { recursive: true, force: true });
  }
}

async function composeConfig(
  context: HarnessContext,
  files: readonly string[],
  envFile: string | null,
  label: string,
): Promise<unknown> {
  const args = ["compose"];
  for (const file of files) args.push("-f", file);
  if (envFile) args.push("--env-file", envFile);
  args.push("config");
  const result = await context.run("docker", args, { cwd: context.root, env: CLEAN_COMPOSE_ENV, timeoutMs: 120_000 });
  if (result.code !== 0 || result.timedOut) {
    throw new Error(`${label} compose config failed (exit ${result.code})\n${tail(`${result.stdout}\n${result.stderr}`.trim(), 4000)}`);
  }
  return Bun.YAML.parse(result.stdout);
}

export async function runComposeModeAudit(context: HarnessContext): Promise<string> {
  const probe = await context.run("docker", ["compose", "version"], { cwd: context.root, timeoutMs: 60_000 });
  if (probe.code !== 0) throw new Error(`docker compose plugin is unavailable\n${tail(`${probe.stdout}\n${probe.stderr}`.trim(), 2000)}`);

  assertExternalCompose(await composeConfig(context, ["compose.production.yaml"], ".env.production.example", "external"));
  assertBundledCompose(
    await composeConfig(context, ["compose.production.yaml", "compose.bundled.yaml"], ".env.production.example", "bundled"),
  );
  assertSoloCompose(await composeConfig(context, ["compose.solo.yaml"], ".env.solo.example", "solo"));
  assertDevelopmentCompose(await composeConfig(context, ["compose.yaml"], null, "development"));
  return "solo, bundled-PG, external-PG and development Compose modes resolve";
}

const soloChecks: Check[] = [
  {
    id: "containers.solo-image",
    title: "build docker/solo.Dockerfile",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      const image = await buildSoloImage(context);
      return { status: "PASS", detail: image };
    },
  },
  {
    id: "containers.solo-supervisor",
    title: "go vet and go test the symmetry-solo supervisor",
    group: "containers",
    async run(context) {
      const cwd = path.join(context.root, "docker", "solo", "supervisor");
      const vet = await context.run("go", ["vet", "./..."], { cwd, timeoutMs: 600_000 });
      if (vet.code !== 0) throw new Error(`go vet failed\n${tail(`${vet.stdout}\n${vet.stderr}`.trim(), 4000)}`);
      const test = await context.run("go", ["test", "-count=1", "./..."], { cwd, timeoutMs: 600_000 });
      if (test.code !== 0) throw new Error(`go test failed\n${tail(`${test.stdout}\n${test.stderr}`.trim(), 4000)}`);
      return { status: "PASS", detail: "go vet + go test" };
    },
  },
  {
    id: "containers.compose-modes",
    title: "solo, bundled-PG, external-PG and development Compose modes resolve",
    group: "containers",
    async run(context) {
      return { status: "PASS", detail: await runComposeModeAudit(context) };
    },
  },
  {
    id: "containers.solo-lifecycle",
    title: "single-container solo lifecycle, persistence, security surface and fail-closed crashes",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      return { status: "PASS", detail: await runSoloLifecycle(context) };
    },
  },
];

export default soloChecks;
