import { createHash, randomBytes, randomUUID } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { connect as netConnect, Server, type Socket } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { connect as tlsConnect } from "node:tls";
import { assertServedCspHashes } from "./csp.ts";
import { tail } from "./process.ts";
import { assertOpenssl, mintCertificateAuthority, mintServerCertificate } from "./tls-certs.ts";
import type { HarnessContext, ProcessResult } from "./types.ts";

export const SMOKE_HOST = "symmetry.smoke.test";
export const TENANT_ID = "55555555-6666-4777-8888-999999999999";
export const CLIENT_ID = "77777777-8888-4999-8aaa-bbbbbbbbbbbb";
/** The five edge headers every proxied response must carry; the CSP is asserted separately. */
export const SECURITY_HEADERS = {
  "strict-transport-security": "max-age=63072000; includeSubDomains",
  "x-content-type-options": "nosniff",
  "x-frame-options": "DENY",
  "referrer-policy": "strict-origin-when-cross-origin",
} as const;
const BASIC_AUTH = `Basic ${Buffer.from("smoke:smoke").toString("base64")}`;

const HEALTH_TIMEOUT_MS = 420_000;
const POLL_INTERVAL_MS = 2_000;
const RESPONSE_IDLE_MS = 3_000;
const MAX_RESPONSE_BYTES = 4 * 1024 * 1024;

export interface HttpWireResponse {
  status: number;
  statusText: string;
  headers: Map<string, string>;
  body: Buffer;
}

export interface ExchangeResult {
  response: HttpWireResponse | null;
  protocol: string;
  authorized: boolean;
  error: string | null;
}

export interface ExchangeRequest {
  port: number;
  host: string;
  servername?: string;
  ca: string | null;
  request: string;
  rejectUnauthorized: boolean;
  minVersion?: "TLSv1.1" | "TLSv1.2" | "TLSv1.3";
  maxVersion?: "TLSv1.1" | "TLSv1.2" | "TLSv1.3";
}

export interface SmokeCertificates {
  certFile: string;
  keyFile: string;
  ca: string;
}

function headerEnd(buffer: Buffer): number {
  const end = buffer.indexOf("\r\n\r\n");
  if (end >= 0) return end + 4;
  const lf = buffer.indexOf("\n\n");
  return lf >= 0 ? lf + 2 : -1;
}

function decodeChunked(body: Buffer): Buffer {
  const chunks: Buffer[] = [];
  let offset = 0;
  while (offset < body.length) {
    const lineEnd = body.indexOf("\r\n", offset);
    if (lineEnd < 0) break;
    const size = Number.parseInt((body.subarray(offset, lineEnd).toString("latin1").split(";")[0] ?? "").trim(), 16);
    if (!Number.isInteger(size) || size <= 0) break;
    const start = lineEnd + 2;
    if (start + size > body.length) break;
    chunks.push(body.subarray(start, start + size));
    offset = start + size + 2;
  }
  return Buffer.concat(chunks);
}

/** Parses one HTTP/1.x response off the wire, including chunked transfer encoding. */
export function parseHttpWire(wire: Buffer): HttpWireResponse {
  const end = headerEnd(wire);
  if (end < 0) throw new Error(`incomplete HTTP response: ${JSON.stringify(wire.subarray(0, 200).toString("latin1"))}`);
  const lines = wire.subarray(0, end).toString("latin1").split(/\r?\n/);
  const statusMatch = /^HTTP\/1\.[01] (\d{3})(?: (.*))?$/.exec((lines[0] ?? "").trim());
  if (!statusMatch?.[1]) throw new Error(`unrecognized HTTP status line: ${JSON.stringify(lines[0] ?? "")}`);
  const headers = new Map<string, string>();
  for (const line of lines.slice(1)) {
    if (line.trim() === "") continue;
    const separator = line.indexOf(":");
    if (separator <= 0) continue;
    headers.set(line.slice(0, separator).trim().toLowerCase(), line.slice(separator + 1).trim());
  }
  let body = wire.subarray(end);
  if (/\bchunked\b/i.test(headers.get("transfer-encoding") ?? "")) body = decodeChunked(body);
  else if (headers.has("content-length")) {
    const length = Number.parseInt(headers.get("content-length") ?? "0", 10);
    if (Number.isInteger(length) && length >= 0) body = body.subarray(0, length);
  }
  return { status: Number.parseInt(statusMatch[1], 10), statusText: (statusMatch[2] ?? "").trim(), headers, body };
}

interface TlsEvidence {
  getProtocol?: () => string;
  getPeerCertificate?: () => { raw?: Buffer };
  authorized?: boolean;
}

/** Bun's node:tls socket is not an `instanceof` the imported TLSSocket, so read TLS evidence structurally. */
function tlsEvidence(socket: Socket): TlsEvidence {
  return socket as unknown as TlsEvidence;
}

function exchange(connect: () => Socket, request: string, secure: boolean): Promise<ExchangeResult> {
  const { promise, resolve } = Promise.withResolvers<ExchangeResult>();
  let wire = Buffer.alloc(0);
  let settled = false;
  let idleTimer: NodeJS.Timeout | undefined;
  let protocol = "";
  let authorized = false;
  const socket = connect();
  const tls = tlsEvidence(socket);
  const finish = (error: string | null): void => {
    if (settled) return;
    settled = true;
    clearTimeout(deadline);
    clearTimeout(idleTimer);
    let response: HttpWireResponse | null = null;
    let failure = error;
    if (wire.length > 0) {
      try {
        response = parseHttpWire(wire);
      } catch (parseError) {
        failure ??= parseError instanceof Error ? parseError.message : String(parseError);
      }
    }
    socket.destroy();
    resolve({ response, protocol, authorized, error: failure });
  };
  const deadline = setTimeout(() => finish("timed out waiting for a response"), RESPONSE_IDLE_MS * 4);
  socket.setNoDelay(true);
  socket.on("data", (chunk: Buffer) => {
    wire = Buffer.concat([wire, chunk]);
    if (wire.length > MAX_RESPONSE_BYTES) finish("response exceeded the smoke size limit");
    else if (headerEnd(wire) >= 0) {
      clearTimeout(deadline);
      // Frameless responses (101, 204) are complete once the connection idles.
      idleTimer ??= setTimeout(() => finish(null), Math.max(RESPONSE_IDLE_MS / 3, 400));
    }
  });
  socket.on("error", (error: Error) => finish(error.message));
  socket.on("close", () => finish(null));
  const onReady = (): void => {
    protocol = tls.getProtocol?.() ?? "";
    authorized = tls.authorized === true;
    socket.write(request);
  };
  socket.once(secure ? "secureConnect" : "connect", onReady);
  return promise;
}

export function tlsExchange(request: ExchangeRequest): Promise<ExchangeResult> {
  return exchange(
    () =>
      tlsConnect({
        host: request.host,
        port: request.port,
        servername: request.servername,
        ca: request.ca ?? undefined,
        rejectUnauthorized: request.rejectUnauthorized,
        minVersion: request.minVersion,
        maxVersion: request.maxVersion,
        ALPNProtocols: ["http/1.1"],
      }),
    request.request,
    true,
  );
}

/** One HTTP request over plain TCP; the caller sets the Host header. */
export function tcpExchange(port: number, request: string): Promise<ExchangeResult> {
  return exchange(() => netConnect({ host: "127.0.0.1", port }), request, false);
}

export function httpRequest(method: string, target: string, host: string, headers: Record<string, string> = {}, body = ""): string {
  const lines = [`${method} ${target} HTTP/1.1`, `Host: ${host}`];
  for (const [name, value] of Object.entries(headers)) lines.push(`${name}: ${value}`);
  if (body !== "") lines.push(`Content-Length: ${Buffer.byteLength(body)}`);
  lines.push("Connection: close", "", body);
  return lines.join("\r\n");
}

/** RFC 6455 GUID appended to `Sec-WebSocket-Key` to derive `Sec-WebSocket-Accept`. */
export const WEBSOCKET_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

export interface WebSocketHandshake {
  request: string;
  key: string;
}

/** Phoenix's `connect_info: [:auth_token]` subprotocol carrier for a bearer token. */
export function phoenixAuthSubprotocol(token: string): string {
  return `base64url.bearer.phx.${Buffer.from(token).toString("base64").replace(/=+$/, "")}`;
}

/**
 * A complete RFC 6455 opening handshake. The bearer travels in Phoenix's
 * `base64url.bearer.phx.<base64>` subprotocol because the endpoint enables `connect_info:
 * [:auth_token]`. No Origin is sent: production configures no `check_origin` allowlist, so any
 * Origin is rejected before the upgrade and would hide whether the proxy forwarded the handshake.
 */
export function websocketHandshake(target: string, host: string, token?: string): WebSocketHandshake {
  const key = randomBytes(16).toString("base64");
  const lines = [
    `GET ${target} HTTP/1.1`,
    `Host: ${host}`,
    "Upgrade: websocket",
    "Connection: Upgrade",
    `Sec-WebSocket-Key: ${key}`,
    "Sec-WebSocket-Version: 13",
  ];
  if (token !== undefined) lines.push(`Sec-WebSocket-Protocol: ${phoenixAuthSubprotocol(token)}`);
  lines.push("", "");
  return { request: lines.join("\r\n"), key };
}

/** `Sec-WebSocket-Accept` the server must answer for the opening handshake key. */
export function websocketAccept(key: string): string {
  return createHash("sha1").update(`${key}${WEBSOCKET_GUID}`).digest("base64");
}

/** A CA plus a server certificate for the smoke host, minted with the openssl CLI. */
export function mintSmokeCertificates(directory: string, host: string): SmokeCertificates {
  assertOpenssl();
  const authority = mintCertificateAuthority(directory, "traefik-smoke-ca");
  const server = mintServerCertificate(directory, "traefik-smoke-server", authority, [host]);
  return { certFile: server.cert, keyFile: server.key, ca: readFileSync(authority.cert, "utf8") };
}

export function requireText(actual: unknown, expected: unknown, label: string): void {
  if (actual !== expected) throw new Error(`${label} is ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`);
}

export function requireStatus(response: HttpWireResponse | null, expected: readonly number[], label: string): HttpWireResponse {
  if (response === null) throw new Error(`${label} returned no HTTP response`);
  if (!expected.includes(response.status)) {
    throw new Error(
      `${label} answered ${String(response.status)} ${response.statusText}, want ${expected.join(" or ")}: ${response.body.toString("utf8").slice(0, 400)}`,
    );
  }
  return response;
}

export function requireHeader(response: HttpWireResponse, name: string, expected: string): void {
  const actual = response.headers.get(name.toLowerCase());
  if (actual !== expected) throw new Error(`${name} is ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`);
}

export function requireIncludes(haystack: string, needle: string, label: string): void {
  if (!haystack.includes(needle)) throw new Error(`${label} is missing ${JSON.stringify(needle)}: ${haystack.slice(0, 400)}`);
}

export function requireExcludes(haystack: string, needle: string, label: string): void {
  if (haystack.includes(needle)) throw new Error(`${label} unexpectedly contains ${JSON.stringify(needle)}`);
}

export function controlVersion(root: string): string {
  const mix = readFileSync(path.join(root, "control", "mix.exs"), "utf8");
  const versions = [...mix.matchAll(/\bversion:\s*"([^"]+)"/g)].map((match) => match[1]);
  const version = versions.length === 1 ? versions[0] : undefined;
  if (version === undefined) throw new Error(`control/mix.exs must declare exactly one version, found ${JSON.stringify(versions)}`);
  return version;
}

/** The env file both smoke stacks share; every value is a smoke-only placeholder. */
export function stackEnvText(options: {
  controlImage: string;
  host: string;
  origin: string;
  certFile: string;
  keyFile: string;
  acmeDir: string;
  httpPort: number;
  httpsPort: number;
  bindPort: number;
  trustedProxies: string;
  subnet: string;
  tlsMode: string;
}): string {
  return [
    `SYMMETRY_CONTROL_IMAGE=${options.controlImage}`,
    `SYMMETRY_TLS_MODE=${options.tlsMode}`,
    `SYMMETRY_BACKEND_SUBNET=${options.subnet}`,
    `SYMMETRY_TLS_CERT_FILE=${options.certFile}`,
    `SYMMETRY_TLS_KEY_FILE=${options.keyFile}`,
    `SYMMETRY_TRAEFIK_ACME_DIR=${options.acmeDir}`,
    "SYMMETRY_BUNDLED_POSTGRES_PASSWORD=traefik-smoke-bundled-password",
    `PHX_HOST=${options.host}`,
    `SECRET_KEY_BASE=${"smoke-secret-key-base-".repeat(4)}`,
    `SYMMETRY_PUBLIC_ORIGIN=${options.origin}`,
    `ENTRA_TENANT_ID=${TENANT_ID}`,
    `ENTRA_CLIENT_ID=${CLIENT_ID}`,
    "SYMMETRY_CLOAK_PRIMARY_KEY_ID=traefik-smoke-primary",
    `SYMMETRY_CLOAK_PRIMARY_KEY=${Buffer.from(Array.from({ length: 32 }, (_, index) => index + 7)).toString("base64")}`,
    `SYMMETRY_WEBHOOK_TRUSTED_PROXIES=${options.trustedProxies}`,
    `SYMMETRY_HTTP_PORT=${options.httpPort}`,
    `SYMMETRY_HTTPS_PORT=${options.httpsPort}`,
    `SYMMETRY_BIND_PORT=${options.bindPort}`,
    "",
  ].join("\n");
}

export function composeArguments(project: string, files: readonly string[], envFile: string, rest: readonly string[]): string[] {
  const args = ["compose", "--project-name", project];
  for (const file of files) args.push("--file", file);
  args.push("--env-file", envFile, ...rest);
  return args;
}

function unique(prefix: string): string {
  return `${prefix}-${randomUUID().slice(0, 8)}`;
}

export function freePort(): Promise<number> {
  const { promise, resolve, reject } = Promise.withResolvers<number>();
  const probe = new Server();
  probe.once("error", reject);
  probe.listen(0, "127.0.0.1", () => {
    const address = probe.address();
    const port = typeof address === "object" && address !== null ? address.port : 0;
    probe.close(() => resolve(port));
  });
  return promise;
}

async function docker(context: HarnessContext, args: readonly string[], timeoutMs = 120_000): Promise<ProcessResult> {
  return context.run("docker", args, { cwd: context.root, timeoutMs });
}

async function dockerOk(context: HarnessContext, args: readonly string[], label: string, timeoutMs = 120_000): Promise<ProcessResult> {
  const result = await docker(context, args, timeoutMs);
  if (result.timedOut || result.code !== 0) {
    const output = tail(`${result.stdout}\n${result.stderr}`.trim(), 4000);
    throw new Error(`${label} failed (exit ${String(result.code)})${output ? `\n${output}` : ""}`);
  }
  return result;
}

async function compose(
  context: HarnessContext,
  project: string,
  files: readonly string[],
  envFile: string,
  rest: readonly string[],
  timeoutMs = 600_000,
): Promise<ProcessResult> {
  return context.run("docker", composeArguments(project, files, envFile, rest), { cwd: context.root, timeoutMs });
}

async function composeOk(
  context: HarnessContext,
  project: string,
  files: readonly string[],
  envFile: string,
  rest: readonly string[],
  label: string,
  timeoutMs = 900_000,
): Promise<ProcessResult> {
  const result = await compose(context, project, files, envFile, rest, timeoutMs);
  if (result.timedOut || result.code !== 0) {
    const logs = await compose(context, project, files, envFile, ["logs", "--no-color", "--tail", "120"], 120_000).catch(() => null);
    const transcript = logs ? `${logs.stdout}\n${logs.stderr}` : "";
    const output = tail(`${result.stdout}\n${result.stderr}\n${transcript}`.trim(), 6000);
    throw new Error(`${label} failed (exit ${String(result.code)})${output ? `\n${output}` : ""}`);
  }
  return result;
}

async function containerFromProject(context: HarnessContext, project: string, service: string): Promise<string> {
  const result = await dockerOk(
    context,
    ["ps", "--filter", `label=com.docker.compose.project=${project}`, "--filter", `label=com.docker.compose.service=${service}`, "--format", "{{.Names}}"],
    `locating the ${service} container`,
    60_000,
  );
  const name = result.stdout.trim().split(/\r?\n/)[0] ?? "";
  if (name === "") throw new Error(`no running container for compose service ${service}`);
  return name;
}

async function waitForHealthy(port: number, label: string, timeoutMs = HEALTH_TIMEOUT_MS): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  let last = "no response";
  while (Date.now() < deadline) {
    const result = await tcpExchange(port, httpRequest("GET", "/healthz", `127.0.0.1:${String(port)}`));
    if (result.response?.status === 200) return;
    last = result.error ?? `status ${String(result.response?.status ?? "none")}`;
    await Bun.sleep(POLL_INTERVAL_MS);
  }
  throw new Error(`${label} did not answer /healthz within ${Math.round(timeoutMs / 1000)}s (${last})`);
}

async function waitForHealthcheck(context: HarnessContext, container: string, timeoutMs: number): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const state = await docker(context, ["inspect", "--format", "{{.State.Status}} {{.State.Health.Status}}", container], 30_000);
    const value = state.stdout.trim();
    if (value.startsWith("exited")) throw new Error(`container ${container} exited before becoming healthy`);
    if (value === "running healthy") return;
    await Bun.sleep(POLL_INTERVAL_MS);
  }
  throw new Error(`container ${container} did not become healthy within ${Math.round(timeoutMs / 1000)}s`);
}

/**
 * The official PostgreSQL image runs migrations on a socket-only temporary server before it
 * starts serving TCP, so a socket healthcheck can pass mid-init. Wait for the TCP listener
 * before compose starts control-migrate against the bundled cluster.
 */
async function waitForBundledPostgres(context: HarnessContext, project: string): Promise<void> {
  const container = await containerFromProject(context, project, "postgres");
  const deadline = Date.now() + HEALTH_TIMEOUT_MS;
  while (Date.now() < deadline) {
    const probe = await docker(context, ["exec", container, "pg_isready", "-h", "127.0.0.1", "-p", "5432", "-U", "symmetry"], 30_000);
    if (probe.code === 0) return;
    await Bun.sleep(POLL_INTERVAL_MS);
  }
  throw new Error(`the bundled PostgreSQL 18 container ${container} did not accept TCP connections in time`);
}

async function startEdgeStack(
  context: HarnessContext,
  project: string,
  files: readonly string[],
  envFile: string,
  label: string,
): Promise<void> {
  await composeOk(context, project, files, envFile, ["up", "--detach", "--no-build", "postgres"], `${label} (PostgreSQL 18)`, 900_000);
  await waitForBundledPostgres(context, project);
  await composeOk(context, project, files, envFile, ["up", "--detach", "--no-build"], label, 1_200_000);
}

/**
 * Mints the fixture rows for one live WebSocket credential in the throwaway bundled cluster.
 * Control stores only `SHA-256(token)`, so the smoke keeps the raw token and the production auth
 * path validates it; no test-only bypass is added to the control plane. The column list mirrors
 * the v2 baseline migration and fails loudly if that contract changes.
 */
async function provisionSocketCredential(
  context: HarnessContext,
  project: string,
  files: readonly string[],
  envFile: string,
  token: string,
): Promise<void> {
  const digest = createHash("sha256").update(token).digest("hex");
  const sql = [
    "WITH team AS (INSERT INTO teams (slug, name) VALUES ('traefik-smoke', 'Traefik smoke') RETURNING id),",
    "created_user AS (INSERT INTO users (team_id, entra_tid, entra_oid)",
    "  SELECT id, 'traefik-smoke-tenant', 'traefik-smoke-user' FROM team RETURNING id)",
    "INSERT INTO instances (owner_user_id, instance_kind, hostname, os, arch, machine_fingerprint, token_sha256, token_expires_at)",
    `  SELECT id, 'member', 'traefik-smoke', 'linux', 'x64', 'traefik-smoke', decode('${digest}', 'hex'), now() + interval '1 hour' FROM created_user;`,
  ].join("\n");
  await composeOk(
    context,
    project,
    files,
    envFile,
    ["exec", "-T", "postgres", "psql", "-U", "symmetry", "-d", "symmetry_control", "-v", "ON_ERROR_STOP=1", "-c", sql],
    "minting the WebSocket smoke credential",
    120_000,
  );
}

function assertPortal(response: HttpWireResponse, label: string): { javascript: string; stylesheet: string } {
  const html = response.body.toString("utf8");
  requireIncludes(html, '<div id="root"></div>', `${label} body`);
  const javascript = /\/portal\/assets\/[^"']*\.js/.exec(html)?.[0];
  const stylesheet = /\/portal\/assets\/[^"']*\.css/.exec(html)?.[0];
  if (!javascript || !stylesheet) throw new Error(`${label} does not reference the built Solid JavaScript and CSS assets`);
  return { javascript, stylesheet };
}

/** Fails the edge check on any configuration or resolver error Traefik logged at startup. */
export function edgeConfigurationErrors(transcript: string): string[] {
  return transcript
    .split(/\r?\n/)
    // Strip ANSI SGR sequences so colored Traefik logs (`\x1b[31mERR\x1b[0m`) never slip past.
    .map((line) => line.replace(/\x1b\[[0-9;]*m/g, ""))
    // Traefik's text log format is `<timestamp> <LEVEL> <message>`; JSON logs carry level=error or "level":"error".
    .filter((line) => /(?:^|\s)ERR\s/.test(line) || line.includes("level=error") || line.includes('"level":"error"'))
    .map((line) => line.slice(0, 300));
}

function requireSecurityHeaders(response: HttpWireResponse, label: string, expectedCspHashes: readonly string[]): void {
  for (const [name, value] of Object.entries(SECURITY_HEADERS)) {
    requireHeader(response, name, value);
  }
  const csp = response.headers.get("content-security-policy") ?? "";
  requireIncludes(csp, "script-src", `${label} Content-Security-Policy`);
  requireExcludes(csp, "unsafe-eval", `${label} Content-Security-Policy`);
  try {
    assertServedCspHashes(csp, expectedCspHashes);
  } catch (error) {
    throw new Error(`${label} Content-Security-Policy ${error instanceof Error ? error.message : String(error)}`);
  }
}

/** Custom-cert end-to-end: the real compose stack behind Traefik v3 with ephemeral certificates. */
export async function runTraefikEdgeSmoke(
  context: HarnessContext,
  controlImage: string,
  expectedCspHashes: readonly string[],
): Promise<string> {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-traefik-edge-"));
  const project = unique("symmetry-traefik");
  const certificates = mintSmokeCertificates(path.join(directory, "tls"), SMOKE_HOST);
  const acmeDir = path.join(directory, "acme");
  mkdirSync(acmeDir, { recursive: true });
  const [httpPort, httpsPort, controlPort] = [await freePort(), await freePort(), await freePort()];
  const subnet = `172.29.${String(30 + Math.floor(Math.random() * 200))}.0/24`;
  const edgeIP = `${subnet.split(".").slice(0, 3).join(".")}.5`;
  const envFile = path.join(directory, ".env.smoke");
  writeFileSync(
    envFile,
    stackEnvText({
      controlImage,
      host: SMOKE_HOST,
      origin: `https://${SMOKE_HOST}:${String(httpsPort)}`,
      certFile: certificates.certFile,
      keyFile: certificates.keyFile,
      acmeDir,
      httpPort,
      httpsPort,
      bindPort: controlPort,
      trustedProxies: `${edgeIP}/32`,
      subnet,
      tlsMode: "custom-cert",
    }),
  );
  const overrideFile = path.join(directory, "compose.smoke.yaml");
  writeFileSync(
    overrideFile,
    [
      "services:",
      "  control:",
      "    ports:",
      `      - "127.0.0.1:${String(controlPort)}:4000"`,
      "  edge:",
      "    networks:",
      "      edge: {}",
      "      backend:",
      `        ipv4_address: ${edgeIP}`,
      "",
    ].join("\n"),
  );
  const files = ["compose.production.yaml", "compose.bundled.yaml", overrideFile];
  const version = controlVersion(context.root);
  const authority = `${SMOKE_HOST}:${String(httpsPort)}`;
  const get = (target: string, requestHost = authority, extra: Partial<ExchangeRequest> = {}): Promise<ExchangeResult> =>
    tlsExchange({
      port: httpsPort,
      host: "127.0.0.1",
      servername: SMOKE_HOST,
      ca: certificates.ca,
      rejectUnauthorized: true,
      request: httpRequest("GET", target, requestHost),
      ...extra,
    });
  let succeeded = false;
  try {
    await startEdgeStack(context, project, files, envFile, "starting the Traefik edge stack");
    const edge = await containerFromProject(context, project, "edge");
    await waitForHealthcheck(context, edge, HEALTH_TIMEOUT_MS);
    const control = await containerFromProject(context, project, "control");
    await waitForHealthcheck(context, control, HEALTH_TIMEOUT_MS);
    await waitForHealthy(controlPort, "control over loopback");
    const socketToken = `sym_inst_${randomBytes(32).toString("base64url")}`;
    await provisionSocketCredential(context, project, files, envFile, socketToken);

    const health = await get("/healthz");
    const healthResponse = requireStatus(health.response, [200], "TLS /healthz");
    const parsedHealth = JSON.parse(healthResponse.body.toString("utf8")) as Record<string, unknown>;
    if (parsedHealth.status !== "ok") throw new Error(`TLS /healthz status is ${JSON.stringify(parsedHealth.status)}, want "ok"`);
    if (parsedHealth.version !== version) throw new Error(`TLS /healthz reports version ${JSON.stringify(parsedHealth.version)}, want ${version}`);
    requireSecurityHeaders(healthResponse, "TLS /healthz", expectedCspHashes);

    const portal = requireStatus((await get("/portal")).response, [200], "TLS /portal");
    requireSecurityHeaders(portal, "TLS /portal", expectedCspHashes);
    const assets = assertPortal(portal, "TLS /portal");
    for (const [asset, type] of [
      [assets.javascript, "javascript"],
      [assets.stylesheet, "text/css"],
    ] as const) {
      const assetResponse = requireStatus((await get(asset)).response, [200], `TLS ${asset}`);
      requireIncludes(assetResponse.headers.get("content-type") ?? "", type, `${asset} content type`);
      requireSecurityHeaders(assetResponse, `TLS ${asset}`, expectedCspHashes);
    }

    const retired = requireStatus(
      (await get("/api/v1/runs", authority, { request: httpRequest("POST", "/api/v1/runs", authority, { "content-type": "application/json" }, "not-json") })).response,
      [410],
      "TLS /api/v1/runs",
    );
    requireIncludes(retired.body.toString("utf8"), "protocol_retired", "TLS /api/v1/runs body");
    requireSecurityHeaders(retired, "TLS /api/v1/runs", expectedCspHashes);

    // Phoenix 1.8 runs connect/3 *before* the adapter's handshake, so only a real 101 proves the
    // edge forwarded Upgrade/Connection. A live credential makes connect/3 succeed; the same
    // credential without the opening handshake then reaches the adapter and fails with 400.
    const socketPath = "/socket/websocket?vsn=2.0.0";
    const handshake = websocketHandshake(socketPath, authority, socketToken);
    const upgraded = requireStatus(
      (await get(socketPath, authority, { request: handshake.request })).response,
      [101],
      "TLS /socket upgrade",
    );
    requireHeader(upgraded, "upgrade", "websocket");
    requireHeader(upgraded, "sec-websocket-accept", websocketAccept(handshake.key));
    const upgradeStatus = upgraded.status;
    requireStatus(
      (
        await get(socketPath, authority, {
          request: httpRequest("GET", socketPath, authority, {
            "sec-websocket-key": handshake.key,
            "sec-websocket-version": "13",
            "sec-websocket-protocol": phoenixAuthSubprotocol(socketToken),
          }),
        })
      ).response,
      [400],
      "TLS /socket without upgrade headers",
    );
    // An anonymous handshake still fails control-plane authentication (never the proxy).
    requireStatus(
      (await get(socketPath, authority, { request: websocketHandshake(socketPath, authority).request })).response,
      [403],
      "TLS /socket anonymous upgrade",
    );

    const redirect = requireStatus((await tcpExchange(httpPort, httpRequest("GET", "/portal", authority))).response, [301], "HTTP /portal");
    const location = redirect.headers.get("location") ?? "";
    requireIncludes(location, `https://${SMOKE_HOST}`, "HTTP redirect Location");
    requireExcludes(location, "http://", "HTTP redirect Location");
    const postRedirect = requireStatus(
      (await tcpExchange(httpPort, httpRequest("POST", "/api/v2/webhooks/github", authority, {}, "{}"))).response,
      [308],
      "HTTP POST redirect",
    );
    const challenge = requireStatus(
      (await tcpExchange(httpPort, httpRequest("GET", "/.well-known/acme-challenge/smoke-token", authority))).response,
      [404],
      "HTTP ACME challenge path",
    );
    if (challenge.headers.has("location")) throw new Error("the ACME HTTP-01 challenge path was redirected to HTTPS");
    const unknownHttpHost = requireStatus(
      (await tcpExchange(httpPort, httpRequest("GET", "/portal", "evil.example"))).response,
      [404],
      "HTTP unknown Host",
    );
    if (unknownHttpHost.headers.has("location")) throw new Error("HTTP unknown Host must not be redirected (open redirect)");

    const webhookBody = JSON.stringify({
      subscriptionId: "traefik-smoke-subscription",
      notificationId: 1,
      eventType: "git.pullrequest.created",
      padding: "x".repeat(64 * 1024),
    });
    const forwarded = requireStatus(
      (
        await get("/api/v2/webhooks/azure-devops", authority, {
          // The client's own X-Forwarded-Proto must be discarded: Traefik terminates TLS and asserts https itself.
          request: httpRequest(
            "POST",
            "/api/v2/webhooks/azure-devops",
            authority,
            { "content-type": "application/json", "x-forwarded-proto": "http", authorization: BASIC_AUTH },
            webhookBody,
          ),
        })
      ).response,
      [404],
      "Azure DevOps webhook through the edge",
    );
    requireIncludes(forwarded.body.toString("utf8"), "unknown_subscription", "Azure DevOps webhook through the edge");

    const spoofed = requireStatus(
      (
        await tcpExchange(
          controlPort,
          httpRequest(
            "POST",
            "/api/v2/webhooks/azure-devops",
            `127.0.0.1:${String(controlPort)}`,
            { "content-type": "application/json", "x-forwarded-proto": "https", authorization: BASIC_AUTH },
            webhookBody,
          ),
        )
      ).response,
      [426],
      "spoofed X-Forwarded-Proto from an untrusted peer",
    );
    requireIncludes(spoofed.body.toString("utf8"), "https_required", "spoofed X-Forwarded-Proto body");

    const unknownHost = requireStatus((await get("/healthz", "evil.example")).response, [404], "unknown Host over TLS");
    requireExcludes(unknownHost.body.toString("utf8"), '"status":"ok"', "unknown Host over TLS body");

    for (const [label, negotiatedVersion] of [
      ["TLS 1.2", "TLSv1.2"],
      ["TLS 1.3", "TLSv1.3"],
    ] as const) {
      const negotiated = await get("/healthz", authority, {
        minVersion: negotiatedVersion,
        maxVersion: negotiatedVersion,
      });
      requireStatus(negotiated.response, [200], label);
      if (negotiated.protocol !== negotiatedVersion) throw new Error(`${label} negotiated ${negotiated.protocol || "nothing"}, want ${negotiatedVersion}`);
    }

    const tls11 = await get("/healthz", authority, {
      minVersion: "TLSv1.1",
      maxVersion: "TLSv1.1",
    });
    if (tls11.response !== null || tls11.error === null) {
      throw new Error("TLS 1.1 must be rejected during the handshake");
    }

    const unknownSNI = await tlsExchange({
      port: httpsPort,
      host: "127.0.0.1",
      servername: "other.smoke.test",
      ca: null,
      rejectUnauthorized: false,
      request: httpRequest("GET", "/healthz", "other.smoke.test"),
    });
    if (unknownSNI.response !== null || unknownSNI.error === null) {
      throw new Error("an unknown SNI must be rejected during the TLS handshake (sniStrict: true)");
    }
    const noSNI = await tlsExchange({
      port: httpsPort,
      host: "127.0.0.1",
      ca: null,
      rejectUnauthorized: false,
      request: httpRequest("GET", "/healthz", authority),
    });
    if (noSNI.response !== null || noSNI.error === null) {
      throw new Error("a TLS handshake without SNI must be rejected (sniStrict: true)");
    }

    const edgeLogs = await docker(context, ["logs", edge], 120_000);
    const transcript = `${edgeLogs.stdout}\n${edgeLogs.stderr}`;
    requireIncludes(transcript, "Starting provider *file.Provider", "edge logs");
    const errors = edgeConfigurationErrors(transcript);
    if (errors.length > 0) throw new Error(`the Traefik edge logged configuration errors: ${errors.join("; ")}`);

    succeeded = true;
    return `custom-cert edge passed: TLS 1.2/1.3, ${String(redirect.status)}/${String(postRedirect.status)} redirects, 5 security headers, WebSocket ${String(upgradeStatus)}, webhook trust on ${edgeIP}, unknown Host/SNI refused`;
  } catch (error) {
    const logs = await compose(context, project, files, envFile, ["logs", "--no-color", "--tail", "100"], 120_000).catch(() => null);
    const transcript = logs ? tail(`${logs.stdout}\n${logs.stderr}`, 6000) : "";
    const message = error instanceof Error ? error.message : String(error);
    throw new Error(`${message}${transcript ? `\n--- stack logs ---\n${transcript}` : ""}`);
  } finally {
    await compose(context, project, files, envFile, ["down", "--volumes", "--remove-orphans", "--timeout", "30"], 300_000).catch(() => undefined);
    if (succeeded && existsSync(directory)) rmSync(directory, { recursive: true, force: true });
  }
}

/** BYO reverse-proxy opt-out: no Traefik container, control on loopback, documented header contract. */
export async function runByoProxySmoke(context: HarnessContext, controlImage: string): Promise<string> {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-byo-proxy-"));
  const project = unique("symmetry-byo");
  const bindPort = await freePort();
  const envFile = path.join(directory, ".env.smoke");
  const subnet = `172.30.${String(30 + Math.floor(Math.random() * 200))}.0/24`;
  const proxyIP = `${subnet.split(".").slice(0, 3).join(".")}.9`;
  const certFile = path.join(directory, "unused.crt");
  const keyFile = path.join(directory, "unused.key");
  writeFileSync(certFile, "unused outside custom-cert mode\n");
  writeFileSync(keyFile, "unused outside custom-cert mode\n");
  writeFileSync(
    envFile,
    stackEnvText({
      controlImage,
      host: SMOKE_HOST,
      origin: `https://${SMOKE_HOST}`,
      certFile,
      keyFile,
      acmeDir: directory,
      httpPort: await freePort(),
      httpsPort: await freePort(),
      bindPort,
      trustedProxies: `${proxyIP}/32`,
      subnet,
      tlsMode: "custom-cert",
    }),
  );
  const files = ["compose.production.yaml", "compose.bundled.yaml", "compose.byo-proxy.yaml"];
  const version = controlVersion(context.root);
  let succeeded = false;
  try {
    const services = await composeOk(context, project, files, envFile, ["config", "--services"], "resolving the BYO overlay", 120_000);
    const resolved = services.stdout.split(/\r?\n/).map((line) => line.trim()).filter((line) => line !== "");
    if (resolved.includes("edge")) throw new Error(`compose.byo-proxy.yaml still starts the edge service: ${resolved.join(", ")}`);
    if (!resolved.includes("control")) throw new Error(`compose.byo-proxy.yaml dropped the control service: ${resolved.join(", ")}`);

    await startEdgeStack(context, project, files, envFile, "starting the BYO stack");
    const images = await docker(context, ["ps", "--all", "--filter", `label=com.docker.compose.project=${project}`, "--format", "{{.Image}}"], 60_000);
    if (images.stdout.split(/\r?\n/).some((image) => image.trim().startsWith("traefik:"))) {
      throw new Error("compose.byo-proxy.yaml started a Traefik container");
    }
    const control = await containerFromProject(context, project, "control");
    await waitForHealthcheck(context, control, HEALTH_TIMEOUT_MS);
    const published = (await dockerOk(context, ["port", control], "control port mapping", 60_000)).stdout.trim();
    if (!published.includes(`-> 127.0.0.1:${String(bindPort)}`)) {
      throw new Error(`control is published as ${JSON.stringify(published)}, want a 127.0.0.1:${String(bindPort)} binding`);
    }
    await waitForHealthy(bindPort, "control over the BYO loopback binding");

    const authority = `127.0.0.1:${String(bindPort)}`;
    const health = requireStatus((await tcpExchange(bindPort, httpRequest("GET", "/healthz", authority))).response, [200], "BYO /healthz");
    const healthBody = JSON.parse(health.body.toString("utf8")) as Record<string, unknown>;
    if (healthBody.status !== "ok" || healthBody.version !== version) {
      throw new Error(`BYO /healthz is ${health.body.toString("utf8").slice(0, 200)}, want status ok and version ${version}`);
    }
    assertPortal(requireStatus((await tcpExchange(bindPort, httpRequest("GET", "/portal", authority))).response, [200], "BYO /portal"), "BYO /portal");

    const body = JSON.stringify({ subscriptionId: "byo-smoke", notificationId: 2, eventType: "git.pullrequest.created" });
    const spoofed = requireStatus(
      (
        await tcpExchange(
          bindPort,
          httpRequest(
            "POST",
            "/api/v2/webhooks/azure-devops",
            authority,
            { "content-type": "application/json", "x-forwarded-proto": "https", authorization: BASIC_AUTH },
            body,
          ),
        )
      ).response,
      [426],
      "BYO webhook with a spoofed X-Forwarded-Proto from an untrusted peer",
    );
    requireIncludes(spoofed.body.toString("utf8"), "https_required", "BYO webhook body");

    // A container on the trusted proxy network is the only peer allowed to assert the transport.
    const network = (
      await dockerOk(
        context,
        [
          "network", "ls",
          "--filter", `label=com.docker.compose.project=${project}`,
          "--filter", "label=com.docker.compose.network=backend",
          "--format", "{{.Name}}",
        ],
        "locating the backend network",
        60_000,
      )
    ).stdout.trim().split(/\r?\n/)[0] ?? "";
    if (network === "") throw new Error("the BYO stack did not create the backend network");
    const trusted = await docker(
      context,
      [
        "run", "--rm", "--network", network, "--ip", proxyIP,
        "--entrypoint", "wget", "postgres:18.6-alpine",
        "-S", "-q", "-O", "-",
        "--header", "content-type: application/json",
        "--header", "x-forwarded-proto: https",
        "--header", `authorization: ${BASIC_AUTH}`,
        `--post-data=${body}`,
        "http://control:4000/api/v2/webhooks/azure-devops",
      ],
      120_000,
    );
    requireIncludes(
      `${trusted.stdout}${trusted.stderr}`,
      "404",
      `BYO webhook from the trusted proxy network ${proxyIP} (exit ${String(trusted.code)})`,
    );
    requireExcludes(
      `${trusted.stdout}${trusted.stderr}`,
      "https_required",
      `BYO webhook from the trusted proxy network ${proxyIP} was rejected by transport security`,
    );

    succeeded = true;
    return `byo-proxy passed: no Traefik container, control on 127.0.0.1:${String(bindPort)}, /healthz + /portal, spoofed X-Forwarded-Proto ${String(spoofed.status)} from an untrusted peer, trusted ${proxyIP} accepted`;
  } catch (error) {
    const logs = await compose(context, project, files, envFile, ["logs", "--no-color", "--tail", "100"], 120_000).catch(() => null);
    const transcript = logs ? tail(`${logs.stdout}\n${logs.stderr}`, 6000) : "";
    const message = error instanceof Error ? error.message : String(error);
    throw new Error(`${message}${transcript ? `\n--- stack logs ---\n${transcript}` : ""}`);
  } finally {
    await compose(context, project, files, envFile, ["down", "--volumes", "--remove-orphans", "--timeout", "30"], 300_000).catch(() => undefined);
    if (succeeded) rmSync(directory, { recursive: true, force: true });
  }
}
