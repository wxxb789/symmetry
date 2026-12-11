import { createHash, randomBytes, sign as signWithKey, timingSafeEqual } from "node:crypto";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer as createHttpServer } from "node:http";
import { createServer as createSecureServer } from "node:https";
import type { IncomingMessage, ServerResponse } from "node:http";
import { connect as connectTcp, createServer as createNetServer, type Server, type Socket } from "node:net";
import { join } from "node:path";
import { ENTRA_CLIENT_ID, ENTRA_HOST, ENTRA_REQUIRED_GROUP_ID, ENTRA_TENANT_ID } from "./config.ts";

/**
 * Ephemeral Microsoft Entra v2 identity provider for the isolated E2E network.
 *
 * Speaks only the five surfaces the unmodified production stack calls: JWKS discovery,
 * the browser PKCE authorize redirect, the authorization-code token exchange, the RFC 8628
 * device authorization grant, and the device-code token poll. No production code is relaxed:
 * the harness serves `https://login.microsoftonline.com` over the Compose network alias.
 */

const HTTPS_PORT = 443;
const API_PORT = 4099;
const PROXY_PORT = 4098;
const DEVICE_CODE_TTL_SECONDS = 300;

const certDir = requiredEnv("E2E_CERT_DIR");
const redirectUri = requiredEnv("E2E_REDIRECT_URI");
const issuerBase = `https://${ENTRA_HOST}`;
const tenantIssuer = `${issuerBase}/${ENTRA_TENANT_ID}/v2.0`;

type Persona = "alice" | "bob" | "carol" | "overage";

interface PersonaClaims {
  readonly oid: string;
  readonly sub: string;
  readonly email: string;
  readonly name: string;
  readonly groups: readonly string[];
  readonly overage: boolean;
}

const PERSONAS: Record<Persona, PersonaClaims> = {
  alice: {
    oid: "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa",
    sub: "alice-e2e-subject",
    email: "alice@symmetry.test",
    name: "Alice Example",
    groups: [ENTRA_REQUIRED_GROUP_ID],
    overage: false,
  },
  bob: {
    oid: "bbbbbbbb-1111-4111-8111-bbbbbbbbbbbb",
    sub: "bob-e2e-subject",
    email: "bob@symmetry.test",
    name: "Bob Example",
    groups: [ENTRA_REQUIRED_GROUP_ID],
    overage: false,
  },
  carol: {
    oid: "cccccccc-1111-4111-8111-cccccccccccc",
    sub: "carol-e2e-subject",
    email: "carol@symmetry.test",
    name: "Carol Example",
    groups: [],
    overage: false,
  },
  overage: {
    oid: "dddddddd-1111-4111-8111-dddddddddddd",
    sub: "overage-e2e-subject",
    email: "overage@symmetry.test",
    name: "Overage Example",
    groups: [],
    overage: true,
  },
};

interface AuthorizationRecord {
  readonly codeChallenge: string;
  readonly nonce: string;
  readonly redirectUri: string;
  readonly persona: Persona;
}

interface DeviceCodeRecord {
  readonly userCode: string;
  readonly expiresAt: number;
  persona: Persona | null;
}

let activePersona: Persona = "alice";
const authorizations = new Map<string, AuthorizationRecord>();
const deviceCodes = new Map<string, DeviceCodeRecord>();

const signingKeyPem = readFileSync(join(certDir, "signing.key"), "utf8");
const jwksBody = readFileSync(join(certDir, "jwks.json"), "utf8");
const signingKeyId = readSigningKeyId(jwksBody);

function requiredEnv(name: string): string {
  const value = process.env[name];
  if (value === undefined || value.trim() === "") throw new Error(`${name} is required for mock-entra`);
  return value;
}

function readSigningKeyId(body: string): string {
  const parsed: unknown = JSON.parse(body);
  if (typeof parsed !== "object" || parsed === null || !("keys" in parsed) || !Array.isArray(parsed.keys)) {
    throw new Error("jwks.json is not a JWKS document");
  }
  const first: unknown = parsed.keys[0];
  if (typeof first !== "object" || first === null || !("kid" in first) || typeof first.kid !== "string") {
    throw new Error("jwks.json has no kid");
  }
  return first.kid;
}

function isPersona(value: unknown): value is Persona {
  return value === "alice" || value === "bob" || value === "carol" || value === "overage";
}

function identityClaims(persona: Persona): Record<string, unknown> {
  const value = PERSONAS[persona];
  const now = Math.floor(Date.now() / 1000);
  const claims: Record<string, unknown> = {
    ver: "2.0",
    tid: ENTRA_TENANT_ID,
    iss: tenantIssuer,
    aud: ENTRA_CLIENT_ID,
    oid: value.oid,
    sub: value.sub,
    name: value.name,
    email: value.email,
    preferred_username: value.email,
    iat: now - 30,
    nbf: now - 30,
    exp: now + 3600,
  };
  if (value.overage) {
    claims["_claim_names"] = { groups: "src1" };
    claims["_claim_sources"] = { src1: { endpoint: "https://graph.microsoft.com/v1.0/me/memberOf" } };
  } else {
    claims["groups"] = [...value.groups];
  }
  return claims;
}

function signJwt(claims: Record<string, unknown>): string {
  const header = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT", kid: signingKeyId })).toString("base64url");
  const payload = Buffer.from(JSON.stringify(claims)).toString("base64url");
  const signature = signWithKey("RSA-SHA256", Buffer.from(`${header}.${payload}`), signingKeyPem).toString("base64url");
  return `${header}.${payload}.${signature}`;
}

function idToken(persona: Persona, nonce: string): string {
  return signJwt({ ...identityClaims(persona), nonce });
}

function enrollmentAccessToken(persona: Persona): string {
  return signJwt({
    ...identityClaims(persona),
    azp: ENTRA_CLIENT_ID,
    scp: "Instance.Enroll",
  });
}

function pkceMatches(verifier: string, challenge: string): boolean {
  const computed = createHash("sha256").update(verifier).digest("base64url");
  const left = Buffer.from(computed);
  const right = Buffer.from(challenge);
  return left.length === right.length && timingSafeEqual(left, right);
}

function applyCors(res: ServerResponse): void {
  res.setHeader("access-control-allow-origin", "*");
  res.setHeader("access-control-allow-methods", "POST, OPTIONS");
  res.setHeader("access-control-allow-headers", "content-type, accept");
  res.setHeader("access-control-max-age", "600");
}

function respondJson(res: ServerResponse, status: number, body: unknown): void {
  const payload = Buffer.from(JSON.stringify(body));
  res.writeHead(status, { "content-type": "application/json", "content-length": String(payload.length) });
  res.end(payload);
}

function tokenError(res: ServerResponse, error: string, description: string): void {
  applyCors(res);
  respondJson(res, 400, { error, error_description: description });
}

async function readBody(req: IncomingMessage, limit = 64 * 1024): Promise<string> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of req) {
    const buffer = Buffer.from(chunk);
    size += buffer.length;
    if (size > limit) throw new Error("request body exceeds the mock-entra limit");
    chunks.push(buffer);
  }
  return Buffer.concat(chunks).toString("utf8");
}

function handleAuthorize(res: ServerResponse, url: URL): void {
  const params = url.searchParams;
  const clientId = params.get("client_id");
  const redirect = params.get("redirect_uri");
  const state = params.get("state");
  const nonce = params.get("nonce");
  const challenge = params.get("code_challenge");
  const method = params.get("code_challenge_method");
  const problems: string[] = [];
  if (clientId !== ENTRA_CLIENT_ID) problems.push("client_id");
  if (redirect !== redirectUri) problems.push("redirect_uri");
  if (params.get("response_type") !== "code") problems.push("response_type");
  if (state === null || state === "") problems.push("state");
  if (nonce === null || nonce === "") problems.push("nonce");
  if (challenge === null || challenge === "") problems.push("code_challenge");
  if (method !== "S256") problems.push("code_challenge_method");
  if (problems.length > 0 || state === null || nonce === null || challenge === null || redirect === null) {
    respondJson(res, 400, { error: "invalid_request", error_description: `authorize request failed: ${problems.join(", ")}` });
    return;
  }
  const code = randomBytes(24).toString("base64url");
  authorizations.set(code, { codeChallenge: challenge, nonce, redirectUri: redirect, persona: activePersona });
  const location = `${redirect}?code=${encodeURIComponent(code)}&state=${encodeURIComponent(state)}&session_state=${encodeURIComponent(activePersona)}`;
  res.writeHead(302, { location });
  res.end();
}

async function handleToken(req: IncomingMessage, res: ServerResponse): Promise<void> {
  applyCors(res);
  if (req.method === "OPTIONS") {
    res.writeHead(204);
    res.end();
    return;
  }
  const form = new URLSearchParams(await readBody(req));
  if (form.get("client_id") !== ENTRA_CLIENT_ID) {
    tokenError(res, "invalid_client", "client_id does not match the E2E app registration");
    return;
  }
  const grantType = form.get("grant_type");
  if (grantType === "authorization_code") {
    exchangeAuthorizationCode(form, res);
    return;
  }
  if (grantType === "urn:ietf:params:oauth:grant-type:device_code") {
    exchangeDeviceCode(form, res);
    return;
  }
  tokenError(res, "unsupported_grant_type", `unsupported grant_type ${String(grantType)}`);
}

function exchangeAuthorizationCode(form: URLSearchParams, res: ServerResponse): void {
  const code = form.get("code");
  const record = code === null ? undefined : authorizations.get(code);
  if (code === null || record === undefined) {
    tokenError(res, "invalid_grant", "authorization code is unknown or already redeemed");
    return;
  }
  if (form.get("redirect_uri") !== record.redirectUri) {
    tokenError(res, "invalid_grant", "redirect_uri does not match the authorize request");
    return;
  }
  const verifier = form.get("code_verifier");
  if (verifier === null || verifier === "" || !pkceMatches(verifier, record.codeChallenge)) {
    tokenError(res, "invalid_grant", "PKCE code_verifier does not match the stored S256 challenge");
    return;
  }
  authorizations.delete(code);
  respondJson(res, 200, {
    token_type: "Bearer",
    scope: "openid profile email",
    expires_in: 3600,
    id_token: idToken(record.persona, record.nonce),
  });
}

async function handleDeviceCode(req: IncomingMessage, res: ServerResponse): Promise<void> {
  applyCors(res);
  if (req.method === "OPTIONS") {
    res.writeHead(204);
    res.end();
    return;
  }
  const form = new URLSearchParams(await readBody(req));
  if (form.get("client_id") !== ENTRA_CLIENT_ID) {
    tokenError(res, "invalid_client", "client_id does not match the E2E app registration");
    return;
  }
  const deviceCode = randomBytes(24).toString("base64url");
  const userCode = `${randomBytes(2).toString("hex").toUpperCase()}-${randomBytes(2).toString("hex").toUpperCase()}`;
  deviceCodes.set(deviceCode, { userCode, expiresAt: Date.now() + DEVICE_CODE_TTL_SECONDS * 1000, persona: null });
  respondJson(res, 200, {
    device_code: deviceCode,
    user_code: userCode,
    verification_uri: `${issuerBase}/devicelogin`,
    verification_uri_complete: `${issuerBase}/devicelogin?code=${encodeURIComponent(userCode)}`,
    expires_in: DEVICE_CODE_TTL_SECONDS,
    interval: 1,
    message: "Approve the device code through the E2E mock control API.",
  });
}

function exchangeDeviceCode(form: URLSearchParams, res: ServerResponse): void {
  const deviceCode = form.get("device_code");
  const record = deviceCode === null ? undefined : deviceCodes.get(deviceCode);
  if (deviceCode === null || record === undefined) {
    tokenError(res, "expired_token", "device code is unknown or expired");
    return;
  }
  if (Date.now() >= record.expiresAt) {
    deviceCodes.delete(deviceCode);
    tokenError(res, "expired_token", "device code expired before approval");
    return;
  }
  if (record.persona === null) {
    tokenError(res, "authorization_pending", "the operator has not approved the device code yet");
    return;
  }
  deviceCodes.delete(deviceCode);
  respondJson(res, 200, {
    token_type: "Bearer",
    scope: "api://placeholder/Instance.Enroll",
    expires_in: 3600,
    access_token: enrollmentAccessToken(record.persona),
  });
}

function serveJwks(res: ServerResponse): void {
  const payload = Buffer.from(jwksBody);
  res.writeHead(200, { "content-type": "application/json", "content-length": String(payload.length) });
  res.end(payload);
}

async function handleHttps(req: IncomingMessage, res: ServerResponse): Promise<void> {
  try {
    const url = new URL(req.url ?? "/", issuerBase);
    const segments = url.pathname.split("/").filter((part) => part !== "");
    if (segments.length < 2 || segments[0] !== ENTRA_TENANT_ID) {
      respondJson(res, 404, { error: "tenant_or_path_not_found" });
      return;
    }
    const [, first, second, third] = segments;
    if (first === "discovery" && second === "v2.0" && third === "keys" && req.method === "GET") {
      serveJwks(res);
      return;
    }
    if (first === "oauth2" && second === "v2.0") {
      if (third === "authorize" && req.method === "GET") {
        handleAuthorize(res, url);
        return;
      }
      if (third === "token") {
        await handleToken(req, res);
        return;
      }
      if (third === "devicecode") {
        await handleDeviceCode(req, res);
        return;
      }
    }
    respondJson(res, 404, { error: "path_not_found" });
  } catch (error) {
    if (!res.headersSent) respondJson(res, 500, { error: "mock_entra_error", error_description: String(error) });
    else res.end();
  }
}

function pendingDeviceCodes(): [string, DeviceCodeRecord][] {
  const pending: [string, DeviceCodeRecord][] = [];
  for (const entry of deviceCodes) {
    if (entry[1].persona === null && Date.now() < entry[1].expiresAt) pending.push(entry);
  }
  return pending;
}

function parseJsonObject(text: string): Record<string, unknown> | null {
  if (text.trim() === "") return {};
  const parsed: unknown = JSON.parse(text);
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return null;
  const result: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(parsed)) result[key] = value;
  return result;
}

async function handleApi(req: IncomingMessage, res: ServerResponse): Promise<void> {
  try {
    const url = new URL(req.url ?? "/", "http://mock-entra");
    if (req.method === "GET" && url.pathname === "/__e2e/healthz") {
      respondJson(res, 200, { status: "ok" });
      return;
    }
    if (req.method === "GET" && url.pathname === "/__e2e/state") {
      respondJson(res, 200, {
        persona: activePersona,
        pending_device_codes: pendingDeviceCodes().map((entry) => entry[1].userCode),
      });
      return;
    }
    if (req.method === "GET" && url.pathname === "/__e2e/device/pending") {
      respondJson(res, 200, { pending: pendingDeviceCodes().length });
      return;
    }
    if (req.method === "POST" && url.pathname === "/__e2e/persona") {
      const body = parseJsonObject(await readBody(req));
      const persona = body?.["persona"];
      if (!isPersona(persona)) {
        respondJson(res, 400, { error: "persona must be one of alice, bob, carol, overage" });
        return;
      }
      activePersona = persona;
      respondJson(res, 200, { persona: activePersona });
      return;
    }
    if (req.method === "POST" && url.pathname === "/__e2e/device/approve") {
      const body = parseJsonObject(await readBody(req));
      const requested = body?.["persona"];
      if (requested !== undefined && !isPersona(requested)) {
        respondJson(res, 400, { error: "persona must be one of alice, bob, carol, overage" });
        return;
      }
      const persona: Persona = requested === undefined ? activePersona : requested;
      const pending = pendingDeviceCodes();
      const first = pending[0];
      if (first === undefined) {
        respondJson(res, 409, { error: "no_pending_device_code" });
        return;
      }
      first[1].persona = persona;
      respondJson(res, 200, { user_code: first[1].userCode, persona });
      return;
    }
    respondJson(res, 404, { error: "not_found" });
  } catch (error) {
    if (!res.headersSent) respondJson(res, 500, { error: "mock_entra_control_error", error_description: String(error) });
    else res.end();
  }
}

/**
 * Forward proxy published to the host so Playwright Chromium can reach the mock IdP without
 * `/etc/hosts`, `sudo`, or a privileged port 443 on the runner. TLS is only tunneled for the
 * pinned Entra host; the allowlisted browser-facing control ports are forwarded to the control
 * service on the shared Compose network (never back through the host gateway, which cannot
 * reach loopback-only published ports on native Linux Docker), and everything else is refused.
 */
function startConnectProxy(): Server {
  return createNetServer((client) => {
    let buffer = Buffer.alloc(0);
    const onData = (chunk: Buffer): void => {
      buffer = Buffer.concat([buffer, chunk]);
      if (buffer.length > 16 * 1024) {
        client.destroy();
        return;
      }
      const end = buffer.indexOf("\r\n\r\n");
      if (end === -1) return;
      client.off("data", onData);
      const head = buffer.subarray(0, end).toString("latin1");
      const requestLine = head.split("\r\n")[0] ?? "";
      const [method, target, version] = requestLine.split(" ");
      const remainder = buffer.subarray(end + 4);
      if (method === "CONNECT" && target !== undefined) {
        const upstream = resolveConnectTarget(target);
        if (upstream !== null) {
          tunnel(client, connectTcp(upstream.port, upstream.host), remainder, "HTTP/1.1 200 Connection Established\r\n\r\n");
          return;
        }
      }
      const absolute = method === undefined || target === undefined ? null : parseLoopbackTarget(target);
      if (method !== undefined && target !== undefined && version !== undefined && absolute !== null) {
        const headers = head.slice(head.indexOf("\r\n"));
        const rewritten = `${method} ${absolute.path} ${version}${headers}\r\n\r\n`;
        tunnel(client, connectTcp(controlUpstream.port, controlUpstream.host), Buffer.concat([Buffer.from(rewritten, "latin1"), remainder]), "");
        return;
      }
      client.end("HTTP/1.1 403 Forbidden\r\ncontent-length: 0\r\nconnection: close\r\n\r\n");
    };
    client.on("data", onData);
    client.on("error", () => client.destroy());
  });
}

function tunnel(client: Socket, upstream: Socket, initial: Buffer, acknowledgement: string): void {
  upstream.on("connect", () => {
    if (acknowledgement !== "") client.write(acknowledgement);
    if (initial.length > 0) upstream.write(initial);
    client.pipe(upstream);
    upstream.pipe(client);
  });
  upstream.on("error", () => client.destroy());
  upstream.on("close", () => client.destroy());
  client.on("error", () => upstream.destroy());
  client.on("close", () => upstream.destroy());
}

interface ProxyTarget {
  readonly host: string;
  readonly port: number;
}

interface AbsoluteTarget {
  readonly path: string;
}

function parseAllowedPorts(raw: string | undefined): ReadonlySet<number> {
  const ports = new Set<number>();
  for (const entry of (raw ?? "").split(",")) {
    const text = entry.trim();
    if (text === "") continue;
    const port = Number.parseInt(text, 10);
    if (Number.isInteger(port) && port > 0 && port <= 65535) ports.add(port);
  }
  return ports;
}

/** Host-published loopback ports the proxy may tunnel to; empty means no loopback forwarding. */
const allowedLoopbackPorts = parseAllowedPorts(process.env["E2E_ALLOWED_LOOPBACK_PORTS"]);

/** The in-network control service every allowlisted browser-facing loopback port maps to. */
const controlUpstream = parseControlUpstream(requiredEnv("E2E_CONTROL_UPSTREAM"));

function parseControlUpstream(value: string): ProxyTarget {
  const separator = value.lastIndexOf(":");
  const host = value.slice(0, separator);
  const port = Number.parseInt(value.slice(separator + 1), 10);
  if (separator <= 0 || host === "" || !Number.isInteger(port) || port <= 0 || port > 65535) {
    throw new Error(`E2E_CONTROL_UPSTREAM must look like host:port, got ${JSON.stringify(value)}`);
  }
  return { host, port };
}

/**
 * Tunnels only the pinned Entra authority (to this container's HTTPS listener) and the exact
 * configured browser-facing control ports (to the in-network control service). Anything else
 * is refused.
 * Playwright's proxy agent CONNECTs every request, including plain HTTP, so the browser's own
 * API client reaches the control origin through this tunnel.
 */
function resolveConnectTarget(target: string): ProxyTarget | null {
  const separator = target.lastIndexOf(":");
  if (separator <= 0) return null;
  const host = target.slice(0, separator);
  const port = Number.parseInt(target.slice(separator + 1), 10);
  if (!Number.isInteger(port) || port <= 0 || port > 65535) return null;
  if (host === ENTRA_HOST && port === HTTPS_PORT) return { host: "127.0.0.1", port: HTTPS_PORT };
  if ((host === "127.0.0.1" || host === "localhost") && allowedLoopbackPorts.has(port)) {
    return controlUpstream;
  }
  return null;
}

function parseLoopbackTarget(target: string): AbsoluteTarget | null {
  if (!target.startsWith("http://")) return null;
  let url: URL;
  try {
    url = new URL(target);
  } catch {
    return null;
  }
  if (url.hostname !== "127.0.0.1" && url.hostname !== "localhost") return null;
  const port = url.port === "" ? 80 : Number.parseInt(url.port, 10);
  if (!allowedLoopbackPorts.has(port)) return null;
  return { path: `${url.pathname}${url.search}` };
}

async function main(): Promise<void> {
  const httpsServer = createSecureServer(
    {
      key: readFileSync(join(certDir, "leaf.key")),
      cert: `${readFileSync(join(certDir, "leaf.crt"), "utf8").trimEnd()}\n${readFileSync(join(certDir, "ca.crt"), "utf8")}`,
    },
    (req, res) => {
      void handleHttps(req, res);
    },
  );
  const apiServer = createHttpServer((req, res) => {
    void handleApi(req, res);
  });
  const proxyServer = startConnectProxy();

  httpsServer.listen(HTTPS_PORT, "0.0.0.0");
  await once(httpsServer, "listening");
  apiServer.listen(API_PORT, "0.0.0.0");
  await once(apiServer, "listening");
  proxyServer.listen(PROXY_PORT, "0.0.0.0");
  await once(proxyServer, "listening");

  process.stdout.write(
    `mock-entra: https 0.0.0.0:${String(HTTPS_PORT)} (${ENTRA_HOST}), api 0.0.0.0:${String(API_PORT)}, connect 0.0.0.0:${String(PROXY_PORT)}\n`,
  );

  const shutdown = (): void => {
    httpsServer.close();
    apiServer.close();
    proxyServer.close();
    process.exit(0);
  };
  process.on("SIGTERM", shutdown);
  process.on("SIGINT", shutdown);
}

await main();
