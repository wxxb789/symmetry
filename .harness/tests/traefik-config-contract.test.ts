import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { TRAEFIK_TLS_MODES } from "../../scripts/release/live-entra-smoke.ts";
import {
  assertByoProxyOverlay,
  assertForwardedHeadersNotInsecure,
  assertProductionEdge,
  assertRenderedRouters,
  assertRenderedStore,
  assertSharedPolicy,
  assertStaticConfig,
  TLS_MODES,
  type TlsMode,
} from "../checks/traefik-gateway.ts";
import { ROOT } from "./support.ts";

// The committed configuration is the accepted baseline; each case breaks one rule of a copy.
type Doc = any;
const read = (relative: string): string => readFileSync(path.join(ROOT, relative), "utf8");
const production: Doc = Bun.YAML.parse(read("compose.production.yaml"));
const policy: Doc = Bun.YAML.parse(read("docker/traefik/dynamic/policy.yaml"));
const overlay: Doc = Bun.YAML.parse(read("compose.byo-proxy.yaml"));
const frontend = read("frontend/index.html");
const config = (name: string): string => production.configs[name].content;
const staticConfig = (mode: TlsMode): Doc => Bun.YAML.parse(config(`static-${mode}`));

/** `assertion` accepts the baseline and rejects every mutated copy of it. */
function rejects(assertion: (document: Doc) => void, baseline: Doc, cases: Array<[string, (document: Doc) => void, RegExp]>): void {
  assert.doesNotThrow(() => assertion(baseline));
  for (const [label, mutate, problem] of cases) {
    const document = structuredClone(baseline);
    mutate(document);
    assert.throws(() => assertion(document), problem, label);
  }
}

test("the release script and the harness share one TLS mode list", () => {
  assert.deepEqual([...TRAEFIK_TLS_MODES], [...TLS_MODES]);
});

test("forwarded-header trust is never insecure, at any depth", () => {
  assert.doesNotThrow(() => assertForwardedHeadersNotInsecure({ a: [{ insecure: false }] }, "x"));
  assert.throws(() => assertForwardedHeadersNotInsecure({ a: [{ b: { insecure: true } }] }, "x"), /a\[0\]\.b\.insecure/);
});

test("every TLS mode has the shared entrypoints and only its own certificate resolver", () => {
  for (const mode of TLS_MODES) {
    rejects((document) => assertStaticConfig(mode, document), staticConfig(mode), [
      ["public ping", (d) => (d.entryPoints.ping.address = ":8080"), /ping address/],
      ["no trustedIPs", (d) => delete d.entryPoints.websecure.forwardedHeaders.trustedIPs, /websecure must declare forwardedHeaders\.trustedIPs/],
      ["entrypoint redirect", (d) => (d.entryPoints.web.http = { redirections: {} }), /must not redirect at the entrypoint/],
      ["insecure headers", (d) => (d.entryPoints.web.forwardedHeaders.insecure = true), /never set forwardedHeaders\.insecure/],
      mode === "custom-cert"
        ? ["any resolver", (d) => (d.certificatesResolvers = { symmetry: {} }), /must not declare a certificate resolver/]
        : ["no resolver", (d) => delete d.certificatesResolvers, /must declare certificatesResolvers\.symmetry/],
    ]);
  }
  assert.throws(() => assertStaticConfig("tailscale", staticConfig("acme-http")), /tailscale resolver/);
  assert.throws(() => assertStaticConfig("acme-dns", staticConfig("acme-http")), /dnsChallenge provider/);
});

test("the shared policy pins HTTPS, headers, the CSP hash, TLS and the upstream, and alters no body", () => {
  const headers = (d: Doc): Doc => d.http.middlewares["symmetry-headers"].headers;
  rejects((document) => assertSharedPolicy(document, frontend), policy, [
    ["a router", (d) => (d.http.routers = {}), /must not declare routers/],
    ["temporary redirect", (d) => (d.http.middlewares["https-redirect"].redirectScheme.permanent = false), /must be permanent/],
    ["short HSTS", (d) => (headers(d).stsSeconds = 1), /max-age/],
    ["HSTS preload", (d) => (headers(d).stsPreload = true), /preload/],
    ["framing", (d) => (headers(d).frameDeny = false), /X-Frame-Options/],
    ["referrer", (d) => (headers(d).referrerPolicy = "unsafe-url"), /Referrer-Policy/],
    ["stale CSP hash", (d) => (headers(d).contentSecurityPolicy = "script-src 'self'"), /must pin/],
    ["lax SNI", (d) => (d.tls.options.default.sniStrict = false), /sniStrict/],
    ["buffering", (d) => (d.http.middlewares.big = { buffering: {} }), /buffering middleware/],
    ["compression", (d) => (d.http.middlewares.gzip = { compress: {} }), /compress middleware/],
  ]);
});

test("rendered routers pin the exact Host, the security middleware and the TLS options", () => {
  for (const mode of TLS_MODES) {
    rejects((document) => assertRenderedRouters(mode, JSON.stringify(document), "${PHX_HOST}"), Bun.YAML.parse(config(`routers-${mode}`)), [
      ["any host", (d) => (d.http.routers.symmetry.rule = "PathPrefix(`/`)"), /router rule/],
      ["no headers", (d) => (d.http.routers.symmetry.middlewares = []), /symmetry-headers@file/],
      ["other TLS options", (d) => (d.http.routers.symmetry.tls.options = "lax"), /TLS options/],
      mode === "tailscale"
        ? ["no resolver", (d) => delete d.http.routers.symmetry.tls.certResolver, /certResolver/]
        : ["a resolver", (d) => (d.http.routers.symmetry.tls.certResolver = "symmetry"), /must not set tls\.certResolver/],
    ]);
  }
});

test("the TLS store is the only per-mode certificate source", () => {
  for (const mode of TLS_MODES) assert.doesNotThrow(() => assertRenderedStore(mode, config(mode), "${PHX_HOST}"), mode);
  // No other mode's store satisfies a mode, except acme-dns sharing acme-http's.
  const shared = (from: TlsMode, to: TlsMode): boolean => from === to || (from.startsWith("acme") && to.startsWith("acme"));
  for (const from of TLS_MODES) {
    for (const to of TLS_MODES) {
      if (!shared(from, to)) assert.throws(() => assertRenderedStore(to, config(from), "${PHX_HOST}"), `${from} as ${to}`);
    }
  }
});

test("the production edge is pinned, mounted read-only and wired per mode", () => {
  const edge = (d: Doc): Doc => d.services.edge;
  const mount = (d: Doc, target: string): Doc => edge(d).volumes.find((entry: Doc) => entry.target === target);
  rejects(assertProductionEdge, production, [
    ["floating image", (d) => (edge(d).image = "traefik:latest"), /edge image/],
    ["extra flag", (d) => edge(d).command.push("--api.insecure=true"), /edge command must be/],
    ["writable certificate", (d) => (mount(d, "/run/symmetry/tls/tls.key").read_only = false), /tls\.key mount must be read-only/],
    ["writable tailscale socket", (d) => (mount(d, "/var/run/tailscale").read_only = false), /tailscale mount must be read-only/],
    ["diverging ACME store", (d) => (d.configs["acme-dns"].content = "tls: {}"), /acme-dns TLS store must match/],
    ["missing mode config", (d) => delete d.configs.tailscale, /missing the tailscale config/],
    ["other subnet", (d) => (d.networks.backend.ipam.config[0].subnet = "10.0.0.0/8"), /backend subnet/],
  ]);
});

test("the BYO overlay drops the edge behind a profile and publishes control on loopback only", () => {
  rejects(assertByoProxyOverlay, overlay, [
    ["edge still on", (d) => delete d.services.edge.profiles, /byo-proxy profile/],
    ["public control", (d) => (d.services.control.ports = ["0.0.0.0:4000:4000"]), /control port/],
  ]);
});
