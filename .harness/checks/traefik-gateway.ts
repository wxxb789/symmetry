import { createHash } from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { dockerProblem } from "../lib/docker.ts";
import { tail } from "../lib/process.ts";
import { at, isRecord, records, strings, text } from "../lib/shape.ts";
import {
  composeArguments,
  freePort,
  mintSmokeCertificates,
  SMOKE_HOST,
  edgeConfigurationErrors,
  tlsExchange,
  runByoProxySmoke,
  runTraefikEdgeSmoke,
} from "../lib/traefik-edge.ts";
import type { Check, HarnessContext, ProcessResult } from "../lib/types.ts";

export const TRAEFIK_IMAGE = "traefik:v3.8.2";
export const TLS_MODES = ["custom-cert", "acme-http", "acme-dns", "tailscale"] as const;
export type TlsMode = (typeof TLS_MODES)[number];
export const PRODUCTION_EDGE_CONFIGS = ["edge-routers", ...TLS_MODES] as const;
const CONTROL_UPSTREAM = "http://control:4000";
const ACME_STORAGE = "/data/acme.json";
const ROUTER_CONF = "/etc/traefik/dynamic/100-routers.yaml";
const TLS_STORE_CONF = "/etc/traefik/dynamic/000-tls.yaml";

function requireText(actual: unknown, expected: unknown, label: string): void {
  if (actual !== expected) throw new Error(`${label} is ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`);
}

function requireIncludes(haystack: string, needle: string, label: string): void {
  if (!haystack.includes(needle)) throw new Error(`${label} is missing ${JSON.stringify(needle)}`);
}

function requireExcludes(haystack: string, needle: string, label: string): void {
  if (haystack.includes(needle)) throw new Error(`${label} unexpectedly contains ${JSON.stringify(needle)}`);
}

/** Every inline `<script>` in the portal shell, hashed exactly as a CSP `script-src` source. */
export function inlineScriptHashes(html: string): string[] {
  const hashes: string[] = [];
  for (const match of html.matchAll(/<script(?<attributes>[^>]*)>(?<body>[\s\S]*?)<\/script>/g)) {
    if (/\bsrc\s*=/i.test(match.groups?.attributes ?? "")) continue;
    hashes.push(`sha256-${createHash("sha256").update(match.groups?.body ?? "", "utf8").digest("base64")}`);
  }
  return hashes;
}

export function cspDirective(csp: string, directive: string): string | null {
  const match = new RegExp(`(?:^|;)\\s*${directive}\\s+([^;]+)`, "i").exec(csp);
  return match?.[1]?.trim() ?? null;
}

/** The CSP `script-src` hash list and the portal shell must agree in both directions. */
export function assertCspPinsFrontend(html: string, csp: string): void {
  const scriptSrc = cspDirective(csp, "script-src");
  if (scriptSrc === null) throw new Error("Content-Security-Policy has no script-src directive");
  requireExcludes(scriptSrc, "unsafe-inline", "Content-Security-Policy script-src");
  requireExcludes(scriptSrc, "unsafe-eval", "Content-Security-Policy script-src");
  const expected = inlineScriptHashes(html);
  if (expected.length !== 1) {
    throw new Error(`frontend/index.html must contain exactly one inline theme-boot script, found ${String(expected.length)}`);
  }
  for (const hash of expected) {
    if (!scriptSrc.includes(`'${hash}'`)) {
      throw new Error(`Content-Security-Policy script-src must pin the portal inline script hash '${hash}'`);
    }
  }
  for (const hash of scriptSrc.match(/sha256-[A-Za-z0-9+/=]+/g) ?? []) {
    if (!expected.includes(hash)) throw new Error(`Content-Security-Policy carries a stale inline script hash ${hash}`);
  }
}

/** Rejects any static or dynamic option that would trust client-supplied forwarded headers. */
export function assertForwardedHeadersNotInsecure(document: unknown, label: string): void {
  const visit = (node: unknown, trail: string): void => {
    if (Array.isArray(node)) {
      node.forEach((entry, index) => visit(entry, `${trail}[${String(index)}]`));
      return;
    }
    if (!isRecord(node)) return;
    for (const [key, value] of Object.entries(node)) {
      const here = trail === "" ? key : `${trail}.${key}`;
      if (key === "insecure" && value !== false) throw new Error(`${label} must never set forwardedHeaders.insecure (${here})`);
      visit(value, here);
    }
  };
  visit(document, "");
}

export function assertStaticConfig(mode: TlsMode, document: unknown): void {
  const label = `docker/traefik/${mode}.yaml`;
  if (!isRecord(document)) throw new Error(`${label} is not a YAML mapping`);
  requireText(at(document, "entryPoints", "web", "address"), ":80", `${label} web address`);
  requireText(at(document, "entryPoints", "websecure", "address"), ":443", `${label} websecure address`);
  requireText(at(document, "entryPoints", "ping", "address"), "127.0.0.1:8080", `${label} ping address`);
  requireText(at(document, "ping", "entryPoint"), "ping", `${label} ping entryPoint`);
  requireText(at(document, "providers", "file", "directory"), "/etc/traefik/dynamic", `${label} file provider directory`);
  if (at(document, "entryPoints", "web", "http", "redirections") !== undefined) {
    throw new Error(`${label} must not redirect at the entrypoint; the https-redirect router owns the single redirect`);
  }
  if (at(document, "entryPoints", "websecure", "http", "tls") !== undefined) {
    throw new Error(`${label} must not pin entrypoint TLS options; the symmetry router selects them`);
  }
  const resolvers = at(document, "certificatesResolvers");
  if (mode === "custom-cert") {
    if (resolvers !== undefined && resolvers !== null) {
      throw new Error(`${label} must not declare a certificate resolver; operator files are the only source`);
    }
  } else {
    const resolver = at(resolvers, "symmetry");
    if (!isRecord(resolver)) throw new Error(`${label} must declare certificatesResolvers.symmetry`);
    if (mode === "tailscale") {
      if (!isRecord(at(resolver, "tailscale"))) throw new Error(`${label} must configure the tailscale resolver`);
    } else {
      requireText(at(resolver, "acme", "storage"), ACME_STORAGE, `${label} ACME storage`);
      if (mode === "acme-http") requireText(at(resolver, "acme", "httpChallenge", "entryPoint"), "web", `${label} httpChallenge entryPoint`);
      if (mode === "acme-dns" && text(at(resolver, "acme", "dnsChallenge", "provider")).trim() === "") {
        throw new Error(`${label} must name a dnsChallenge provider`);
      }
    }
  }
  assertForwardedHeadersNotInsecure(document, label);
}

export function assertSharedPolicy(document: unknown, frontendHtml: string): void {
  const label = "docker/traefik/dynamic/policy.yaml";
  if (!isRecord(document)) throw new Error(`${label} is not a YAML mapping`);
  const redirectRouter = at(document, "http", "routers", "https-redirect");
  if (!isRecord(redirectRouter)) throw new Error(`${label} must declare the https-redirect router`);
  if (!strings(at(redirectRouter, "entryPoints")).includes("web")) throw new Error(`${label} https-redirect must run on the web entrypoint`);
  requireText(
    at(redirectRouter, "rule"),
    "!PathPrefix(`/.well-known/acme-challenge/`)",
    `${label} https-redirect rule must exempt the ACME HTTP-01 challenge path`,
  );
  if (!strings(at(redirectRouter, "middlewares")).includes("https-redirect")) {
    throw new Error(`${label} https-redirect router must use the https-redirect middleware`);
  }
  requireText(at(redirectRouter, "service"), "control", `${label} https-redirect service`);
  requireText(at(document, "http", "middlewares", "https-redirect", "redirectScheme", "scheme"), "https", `${label} redirect scheme`);
  if (at(document, "http", "middlewares", "https-redirect", "redirectScheme", "permanent") !== true) {
    throw new Error(`${label} https-redirect must be permanent, never a temporary redirect`);
  }

  const headers = at(document, "http", "middlewares", "symmetry-headers", "headers");
  if (!isRecord(headers)) throw new Error(`${label} must declare the symmetry-headers middleware`);
  requireText(at(headers, "stsSeconds"), 63072000, `${label} Strict-Transport-Security max-age`);
  if (at(headers, "stsIncludeSubdomains") !== true) throw new Error(`${label} Strict-Transport-Security must include subdomains`);
  if (at(headers, "stsPreload") === true) throw new Error(`${label} must not opt into HSTS preload`);
  if (at(headers, "contentTypeNosniff") !== true) throw new Error(`${label} must set X-Content-Type-Options: nosniff`);
  if (at(headers, "frameDeny") !== true) throw new Error(`${label} must set X-Frame-Options: DENY`);
  requireText(at(headers, "referrerPolicy"), "strict-origin-when-cross-origin", `${label} Referrer-Policy`);
  const csp = text(at(headers, "contentSecurityPolicy"));
  if (csp === "") throw new Error(`${label} must set Content-Security-Policy`);
  assertCspPinsFrontend(frontendHtml, csp);

  const servers = records(at(document, "http", "services", "control", "loadBalancer", "servers"));
  if (servers.length !== 1) throw new Error(`${label} must declare exactly one control server, found ${String(servers.length)}`);
  requireText(servers[0]?.url, CONTROL_UPSTREAM, `${label} control upstream`);
  requireText(at(document, "tls", "options", "symmetry", "minVersion"), "VersionTLS12", `${label} TLS minVersion`);

  const middlewares = at(document, "http", "middlewares");
  for (const bodyAltering of ["buffering", "compress"] as const) {
    const installed = isRecord(middlewares) && Object.values(middlewares).some((entry) => isRecord(entry) && Object.hasOwn(entry, bodyAltering));
    if (installed) throw new Error(`${label} must not install a ${bodyAltering} middleware: raw webhook bodies and WebSocket frames stay untouched`);
  }
  assertForwardedHeadersNotInsecure(document, label);
}

export function assertRenderedRouters(content: string, host: string): void {
  const document: unknown = Bun.YAML.parse(content);
  const router = at(document, "http", "routers", "symmetry");
  if (!isRecord(router)) throw new Error("compose config edge-routers must declare http.routers.symmetry");
  requireText(at(router, "rule"), `Host(\`${host}\`)`, "edge-routers router rule");
  if (!strings(at(router, "entryPoints")).includes("websecure")) throw new Error("edge-routers router must run on the websecure entrypoint");
  requireText(at(router, "service"), "control@file", "edge-routers service");
  if (!strings(at(router, "middlewares")).includes("symmetry-headers@file")) throw new Error("edge-routers router must use symmetry-headers@file");
  requireText(at(router, "tls", "options"), "symmetry@file", "edge-routers TLS options");
  assertForwardedHeadersNotInsecure(document, "compose config edge-routers");
}

export function assertRenderedStore(mode: TlsMode, content: string, host: string): void {
  const document: unknown = Bun.YAML.parse(content);
  if (mode === "custom-cert") {
    const certificates = records(at(document, "tls", "certificates"));
    if (certificates.length !== 1) throw new Error("compose config custom-cert must declare exactly one certificate pair");
    requireText(certificates[0]?.certFile, "/run/symmetry/tls/tls.crt", "custom-cert certFile");
    requireText(certificates[0]?.keyFile, "/run/symmetry/tls/tls.key", "custom-cert keyFile");
    if (at(document, "tls", "stores") !== undefined) {
      throw new Error("compose config custom-cert must not declare a TLS store: the certificate map selects by SNI");
    }
    return;
  }
  const generated = at(document, "tls", "stores", "default", "defaultGeneratedCert");
  if (!isRecord(generated)) throw new Error(`compose config ${mode} must declare tls.stores.default.defaultGeneratedCert`);
  requireText(at(generated, "resolver"), "symmetry", `${mode} default certificate resolver`);
  requireText(at(generated, "domain", "main"), host, `${mode} default certificate domain`);
  assertForwardedHeadersNotInsecure(document, `compose config ${mode}`);
}

export function assertProductionEdge(document: unknown): void {
  const edge = at(document, "services", "edge");
  if (!isRecord(edge)) throw new Error("compose.production.yaml must declare the edge service");
  requireText(edge.image, TRAEFIK_IMAGE, "compose.production.yaml edge image");
  requireExcludes(text(edge.image), "latest", "compose.production.yaml edge image");
  const command = strings(edge.command);
  requireText(
    command.find((entry) => entry.startsWith("--configFile=")) ?? "",
    "--configFile=/etc/traefik/${SYMMETRY_TLS_MODE:-custom-cert}.yaml",
    "compose.production.yaml edge configFile",
  );
  requireText(
    command.find((entry) => entry.includes("forwardedHeaders.trustedIPs")) ?? "",
    "--entrypoints.websecure.forwardedHeaders.trustedIPs=${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}",
    "compose.production.yaml edge trustedIPs",
  );
  if (command.some((entry) => entry.includes("forwardedHeaders.insecure"))) {
    throw new Error("compose.production.yaml must never enable forwardedHeaders.insecure");
  }
  const envFile = records(at(edge, "env_file"))[0];
  requireText(text(envFile?.path), "${SYMMETRY_TRAEFIK_ENV_FILE:-./docker/traefik/edge.env}", "edge env_file");
  if (envFile?.required !== false) throw new Error("the edge env file must be optional (required: false)");

  const ports = strings(edge.ports).join("\n");
  requireIncludes(ports, "${SYMMETRY_HTTP_PORT:-80}:80", "compose.production.yaml edge ports");
  requireIncludes(ports, "${SYMMETRY_HTTPS_PORT:-443}:443", "compose.production.yaml edge ports");

  const mounts = records(edge.volumes);
  const mount = (target: string): Record<string, unknown> | undefined => mounts.find((entry) => text(entry.target) === target);
  for (const [target, variable] of [
    ["/etc/traefik/${SYMMETRY_TLS_MODE:-custom-cert}.yaml", "./docker/traefik/${SYMMETRY_TLS_MODE:-custom-cert}.yaml"],
    ["/etc/traefik/dynamic/policy.yaml", "./docker/traefik/dynamic/policy.yaml"],
  ] as const) {
    const entry = mount(target);
    requireText(entry?.source, variable, `compose.production.yaml edge ${target} mount`);
    if (entry?.read_only !== true) throw new Error(`the ${target} mount must be read-only`);
  }
  requireText(mount("/data")?.source, "${SYMMETRY_TRAEFIK_ACME_DIR:-./docker/traefik/acme}", "compose.production.yaml edge ACME mount");
  for (const [target, variable] of [
    ["/run/symmetry/tls/tls.crt", "${SYMMETRY_TLS_CERT_FILE:-./docker/traefik/certs/tls.crt}"],
    ["/run/symmetry/tls/tls.key", "${SYMMETRY_TLS_KEY_FILE:-./docker/traefik/certs/tls.key}"],
  ] as const) {
    const entry = mount(target);
    requireText(entry?.source, variable, `compose.production.yaml edge ${target} mount`);
    if (entry?.read_only !== true) throw new Error(`the ${target} mount must be read-only`);
  }

  const targets = new Map(records(edge.configs).map((entry) => [text(entry.target), text(entry.source)]));
  requireText(targets.get(ROUTER_CONF), "edge-routers", "compose.production.yaml routers config");
  requireText(targets.get(TLS_STORE_CONF), "${SYMMETRY_TLS_MODE:-custom-cert}", "compose.production.yaml TLS mode config");
  requireIncludes(strings(at(edge, "healthcheck", "test")).join(" "), "http://127.0.0.1:8080/ping", "compose.production.yaml edge healthcheck");
  if (!strings(at(edge, "networks")).includes("backend")) throw new Error("the edge must join the backend network");

  const configsSection = at(document, "configs");
  if (!isRecord(configsSection)) throw new Error("compose.production.yaml must declare the edge configs");
  for (const name of PRODUCTION_EDGE_CONFIGS) {
    if (!isRecord(configsSection[name])) throw new Error(`compose.production.yaml is missing the ${name} config`);
  }
  requireIncludes(text(at(configsSection, "edge-routers", "content")), "Host(`${PHX_HOST}`)", "edge-routers content");
  for (const mode of ["acme-http", "acme-dns", "tailscale"] as const) {
    requireText(
      text(at(configsSection, mode, "content")).trim(),
      text(at(configsSection, "acme-http", "content")).trim(),
      `compose.production.yaml ${mode} TLS store must match acme-http`,
    );
  }
}

export function assertByoProxyOverlay(document: unknown): void {
  const label = "compose.byo-proxy.yaml";
  if (!isRecord(document)) throw new Error(`${label} is not a YAML mapping`);
  if (!strings(at(document, "services", "edge", "profiles")).includes("byo-proxy")) {
    throw new Error(`${label} must move the edge service behind the byo-proxy profile`);
  }
  const published = strings(at(document, "services", "control", "ports"));
  if (published.length !== 1) throw new Error(`${label} must publish exactly the control port, found ${String(published.length)}`);
  requireText(published[0], "127.0.0.1:${SYMMETRY_BIND_PORT:-4000}:4000", `${label} control port`);
}

export function auditTraefikConfiguration(context: HarnessContext): string {
  const read = (relative: string): unknown => Bun.YAML.parse(readFileSync(path.join(context.root, relative), "utf8"));
  for (const mode of TLS_MODES) assertStaticConfig(mode, read(`docker/traefik/${mode}.yaml`));
  assertSharedPolicy(read("docker/traefik/dynamic/policy.yaml"), readFileSync(path.join(context.root, "frontend", "index.html"), "utf8"));
  assertProductionEdge(read("compose.production.yaml"));
  assertByoProxyOverlay(read("compose.byo-proxy.yaml"));
  if (existsSync(path.join(context.root, "docker", "edge-nginx.conf"))) {
    throw new Error("docker/edge-nginx.conf must be deleted: Traefik is the default edge");
  }
  return `${String(TLS_MODES.length)} TLS modes, ${String(PRODUCTION_EDGE_CONFIGS.length)} compose configs, CSP hash pinned to frontend/index.html`;
}

type ComposeEntry = { label: string; files: readonly string[]; envFile: string; mode: TlsMode | null };

const COMPOSE_MATRIX: readonly ComposeEntry[] = [
  { label: "external PG 18", files: ["compose.production.yaml"], envFile: ".env.production.example", mode: "custom-cert" },
  { label: "bundled PG 18", files: ["compose.production.yaml", "compose.bundled.yaml"], envFile: ".env.production.example", mode: "acme-dns" },
  { label: "BYO reverse proxy", files: ["compose.production.yaml", "compose.byo-proxy.yaml"], envFile: ".env.production.example", mode: "custom-cert" },
  {
    label: "bundled PG 18 + BYO reverse proxy",
    files: ["compose.production.yaml", "compose.bundled.yaml", "compose.byo-proxy.yaml"],
    envFile: ".env.production.example",
    mode: "acme-http",
  },
  { label: "solo", files: ["compose.solo.yaml"], envFile: ".env.solo.example", mode: null },
];

async function composeResult(
  context: HarnessContext,
  files: readonly string[],
  envFile: string,
  rest: readonly string[],
  env: Record<string, string> = {},
): Promise<ProcessResult> {
  return context.run("docker", composeArguments("symmetry-traefik-audit", files, envFile, rest), {
    cwd: context.root,
    env,
    timeoutMs: 120_000,
  });
}

export async function runComposeMatrix(context: HarnessContext): Promise<string> {
  const probe = await context.run("docker", ["compose", "version"], { cwd: context.root, timeoutMs: 60_000 });
  if (probe.code !== 0) throw new Error(`docker compose plugin is unavailable\n${tail(`${probe.stdout}\n${probe.stderr}`.trim(), 2000)}`);

  for (const entry of COMPOSE_MATRIX) {
    const env: Record<string, string> = entry.mode === null ? {} : { SYMMETRY_TLS_MODE: entry.mode };
    const result = await composeResult(context, entry.files, entry.envFile, ["config", "--quiet"], env);
    if (result.code !== 0 || result.timedOut) {
      throw new Error(`${entry.label} compose config failed\n${tail(`${result.stdout}\n${result.stderr}`.trim(), 4000)}`);
    }
    const services = await composeResult(context, entry.files, entry.envFile, ["config", "--services"], env);
    if (services.code !== 0) throw new Error(`${entry.label} compose services failed\n${tail(services.stderr.trim(), 2000)}`);
    const names = services.stdout.split(/\r?\n/).map((line) => line.trim()).filter((line) => line !== "");
    if (entry.files.includes("compose.byo-proxy.yaml")) {
      if (names.includes("edge")) throw new Error(`${entry.label} still starts the Traefik edge`);
      if (!names.includes("control")) throw new Error(`${entry.label} dropped the control service`);
    } else if (entry.mode !== null && !names.includes("edge")) {
      throw new Error(`${entry.label} does not start the Traefik edge by default`);
    }
  }

  for (const mode of TLS_MODES) {
    const result = await composeResult(context, ["compose.production.yaml"], ".env.production.example", ["config", "--format", "json"], {
      SYMMETRY_TLS_MODE: mode,
      PHX_HOST: SMOKE_HOST,
    });
    if (result.code !== 0) throw new Error(`${mode} compose rendering failed\n${tail(result.stderr.trim(), 2000)}`);
    const document: unknown = JSON.parse(result.stdout);
    requireText(strings(at(document, "services", "edge", "command"))[0], `--configFile=/etc/traefik/${mode}.yaml`, `${mode} edge command`);
    requireText(at(document, "services", "edge", "image"), TRAEFIK_IMAGE, `${mode} edge image`);
    const targets = new Map(records(at(document, "services", "edge", "configs")).map((entry) => [text(entry.target), text(entry.source)]));
    requireText(targets.get(ROUTER_CONF), "edge-routers", `${mode} routers config`);
    requireText(targets.get(TLS_STORE_CONF), mode, `${mode} TLS mode config`);
    assertRenderedRouters(text(at(document, "configs", "edge-routers", "content")), SMOKE_HOST);
    assertRenderedStore(mode, text(at(document, "configs", mode, "content")), SMOKE_HOST);
  }

  const invalid = await composeResult(context, ["compose.production.yaml"], ".env.production.example", ["config", "--quiet"], {
    SYMMETRY_TLS_MODE: "nginx",
  });
  if (invalid.code === 0) throw new Error("an unsupported SYMMETRY_TLS_MODE must fail compose resolution");
  requireIncludes(`${invalid.stdout}\n${invalid.stderr}`, "undefined config", "unsupported SYMMETRY_TLS_MODE error");

  return `compose matrix resolves: ${COMPOSE_MATRIX.map((entry) => entry.label).join(", ")}, ${String(TLS_MODES.length)} TLS modes, unsupported mode rejected`;
}

async function provisionAcmeVolume(context: HarnessContext, volume: string, permissions: string): Promise<void> {
  const created = await context.run("docker", ["volume", "create", volume], { cwd: context.root, timeoutMs: 60_000 });
  if (created.code !== 0) throw new Error(`docker volume create failed: ${created.stderr.trim()}`);
  const init = await context.run(
    "docker",
    ["run", "--rm", "--volume", `${volume}:/data`, "--entrypoint", "/bin/sh", TRAEFIK_IMAGE, "-c", `umask 077; : > /data/acme.json; chmod ${permissions} /data/acme.json`],
    { cwd: context.root, timeoutMs: 120_000 },
  );
  if (init.code !== 0) throw new Error(`provisioning acme.json failed: ${init.stderr.trim()}`);
}

async function modeLogs(context: HarnessContext, container: string): Promise<string> {
  const logs = await context.run("docker", ["logs", container], { cwd: context.root, timeoutMs: 60_000 });
  return `${logs.stdout}\n${logs.stderr}`;
}

async function waitForPing(context: HarnessContext, container: string): Promise<void> {
  const deadline = Date.now() + 60_000;
  let last = "";
  while (Date.now() < deadline) {
    // The ping entrypoint binds container loopback, so the probe runs inside the container.
    const result = await context.run("docker", ["exec", container, "wget", "-q", "-O", "-", "http://127.0.0.1:8080/ping"], {
      cwd: context.root,
      timeoutMs: 30_000,
    });
    if (result.code === 0 && result.stdout.trim() === "OK") return;
    last = result.code === 0 ? `body ${JSON.stringify(result.stdout.trim())}` : result.stderr.trim().slice(0, 200);
    await Bun.sleep(1_000);
  }
  throw new Error(`the Traefik ping entrypoint did not answer inside ${container} (${last})`);
}

async function renderModeStore(context: HarnessContext, mode: TlsMode): Promise<string> {
  const rendered = await composeResult(context, ["compose.production.yaml"], ".env.production.example", ["config", "--format", "json"], {
    SYMMETRY_TLS_MODE: mode,
    PHX_HOST: SMOKE_HOST,
  });
  if (rendered.code !== 0) throw new Error(`rendering the ${mode} TLS store failed\n${tail(rendered.stderr.trim(), 2000)}`);
  const content = text(at(JSON.parse(rendered.stdout), "configs", mode, "content"));
  if (content.trim() === "") throw new Error(`compose.production.yaml has no rendered ${mode} TLS store`);
  return content;
}

async function renderRouters(context: HarnessContext): Promise<string> {
  const rendered = await composeResult(context, ["compose.production.yaml"], ".env.production.example", ["config", "--format", "json"], {
    SYMMETRY_TLS_MODE: "custom-cert",
    PHX_HOST: SMOKE_HOST,
  });
  if (rendered.code !== 0) throw new Error(`rendering the edge routers failed\n${tail(rendered.stderr.trim(), 2000)}`);
  const content = text(at(JSON.parse(rendered.stdout), "configs", "edge-routers", "content"));
  if (content.trim() === "") throw new Error("compose.production.yaml has no rendered edge-routers config");
  return content;
}

export async function runTlsModeLoad(context: HarnessContext): Promise<string> {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-traefik-modes-"));
  const certificates = mintSmokeCertificates(path.join(directory, "tls"), SMOKE_HOST);
  const routersFile = path.join(directory, "routers.yaml");
  writeFileSync(routersFile, await renderRouters(context));
  const loaded: string[] = [];
  try {
    for (const mode of TLS_MODES) {
      const storeFile = path.join(directory, `${mode}.yaml`);
      writeFileSync(storeFile, await renderModeStore(context, mode));
      const container = `symmetry-traefik-${mode}-smoke`;
      const volume = `symmetry-traefik-${mode}-acme-${Date.now().toString(36)}`;
      const tlsPort = await freePort();
      const args = [
        "run", "--detach", "--name", container,
        "--publish", `127.0.0.1:${String(tlsPort)}:443`,
        "--volume", `${path.join(context.root, "docker", "traefik", `${mode}.yaml`)}:/etc/traefik/${mode}.yaml:ro`,
        "--volume", `${path.join(context.root, "docker", "traefik", "dynamic", "policy.yaml")}:/etc/traefik/dynamic/policy.yaml:ro`,
        "--volume", `${storeFile}:${TLS_STORE_CONF}:ro`,
        "--volume", `${routersFile}:${ROUTER_CONF}:ro`,
      ];
      if (mode === "custom-cert") {
        args.push("--volume", `${certificates.certFile}:/run/symmetry/tls/tls.crt:ro`, "--volume", `${certificates.keyFile}:/run/symmetry/tls/tls.key:ro`);
      } else {
        await provisionAcmeVolume(context, volume, "600");
        args.push("--volume", `${volume}:/data`);
      }
      if (mode === "acme-dns") args.push("--env", "CF_DNS_API_TOKEN=smoke-token");
      if (mode === "tailscale") args.push("--env", "TS_AUTHKEY=tskey-auth-smoke");
      args.push(TRAEFIK_IMAGE, `--configFile=/etc/traefik/${mode}.yaml`, "--entrypoints.websecure.forwardedHeaders.trustedIPs=");
      try {
        const started = await context.run("docker", args, { cwd: context.root, timeoutMs: 180_000 });
        if (started.code !== 0) throw new Error(`${mode} failed to start\n${tail(started.stderr.trim(), 3000)}`);
        await waitForPing(context, container);
        const logs = await modeLogs(context, container);
        requireIncludes(logs, "Starting provider *file.Provider", `${mode} logs`);
        const errors = edgeConfigurationErrors(logs);
        if (errors.length > 0) throw new Error(`${mode} logged configuration errors: ${errors.join("; ")}`);
        if (mode === "custom-cert") {
          const exchange = await tlsExchange({
            port: tlsPort,
            host: "127.0.0.1",
            servername: SMOKE_HOST,
            ca: certificates.ca,
            rejectUnauthorized: true,
            request: "GET /healthz HTTP/1.1\r\nHost: symmetry.smoke.test\r\nConnection: close\r\n\r\n",
            minVersion: "TLSv1.2",
          });
          if (!exchange.authorized) throw new Error(`custom-cert mode did not serve the configured certificate: ${exchange.error ?? "unknown"}`);
          const upstream = exchange.response?.status;
          if (upstream !== 502) throw new Error(`custom-cert mode upstream answered ${String(upstream)}, want 502 (unresolvable control host)`);
        }
        loaded.push(mode);
      } finally {
        await context.run("docker", ["rm", "--force", container], { cwd: context.root, timeoutMs: 60_000 }).catch(() => undefined);
        await context.run("docker", ["volume", "rm", "--force", volume], { cwd: context.root, timeoutMs: 60_000 }).catch(() => undefined);
      }
    }

    const container = "symmetry-traefik-acme-permissions";
    const volume = `symmetry-traefik-acme-perms-${Date.now().toString(36)}`;
    await provisionAcmeVolume(context, volume, "644");
    const storeFile = path.join(directory, "acme-permissions.yaml");
    writeFileSync(storeFile, await renderModeStore(context, "acme-http"));
    try {
      const started = await context.run(
        "docker",
        [
          "run", "--detach", "--name", container,
          "--volume", `${path.join(context.root, "docker", "traefik", "acme-http.yaml")}:/etc/traefik/acme-http.yaml:ro`,
          "--volume", `${path.join(context.root, "docker", "traefik", "dynamic", "policy.yaml")}:/etc/traefik/dynamic/policy.yaml:ro`,
          "--volume", `${storeFile}:${TLS_STORE_CONF}:ro`,
          "--volume", `${routersFile}:${ROUTER_CONF}:ro`,
          "--volume", `${volume}:/data`,
          TRAEFIK_IMAGE, "--configFile=/etc/traefik/acme-http.yaml",
        ],
        { cwd: context.root, timeoutMs: 180_000 },
      );
      if (started.code !== 0) throw new Error(`the acme.json permission probe failed to start\n${tail(started.stderr.trim(), 2000)}`);
      await Bun.sleep(4_000);
      requireIncludes(await modeLogs(context, container), "are too open", "acme.json permission enforcement");
    } finally {
      await context.run("docker", ["rm", "--force", container], { cwd: context.root, timeoutMs: 60_000 }).catch(() => undefined);
      await context.run("docker", ["volume", "rm", "--force", volume], { cwd: context.root, timeoutMs: 60_000 }).catch(() => undefined);
    }
    return `${loaded.join(", ")} load in ${TRAEFIK_IMAGE}; a world-readable acme.json is rejected`;
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

const checks: Check[] = [
  {
    id: "containers.traefik-gateway",
    title: "Traefik v3 edge configuration, TLS modes, CSP pinning and compose layering",
    group: "containers",
    run(context) {
      return { status: "PASS", detail: auditTraefikConfiguration(context) };
    },
  },
  {
    id: "containers.traefik-compose",
    title: "Traefik edge Compose matrix across TLS modes, bundled PG 18 and BYO proxy",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      return { status: "PASS", detail: await runComposeMatrix(context) };
    },
  },
  {
    id: "containers.traefik-tls-modes",
    title: "all four Traefik TLS modes load cleanly and enforce acme.json 0600",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      return { status: "PASS", detail: await runTlsModeLoad(context) };
    },
  },
  {
    id: "containers.traefik-edge",
    title: "Traefik v3 custom-cert edge: TLS, redirects, headers, WebSocket, webhook trust",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      return { status: "PASS", detail: await runTraefikEdgeSmoke(context, context.env.SYMMETRY_CONTROL_IMAGE ?? "symmetry-control:ci") };
    },
  },
  {
    id: "containers.byo-proxy",
    title: "BYO reverse-proxy opt-out: no Traefik, loopback control, trusted-proxy webhook contract",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      return { status: "PASS", detail: await runByoProxySmoke(context, context.env.SYMMETRY_CONTROL_IMAGE ?? "symmetry-control:ci") };
    },
  },
];

export default checks;
