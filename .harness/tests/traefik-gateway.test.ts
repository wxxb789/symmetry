import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "bun:test";
import {
  assertByoProxyOverlay,
  assertCspPinsFrontend,
  assertForwardedHeadersNotInsecure,
  assertProductionEdge,
  assertRenderedRouters,
  assertRenderedStore,
  assertServedCspHashes,
  assertSharedPolicy,
  assertStaticConfig,
  cspDirective,
  inlineScriptHashes,
  TRAEFIK_IMAGE,
  TLS_MODES,
} from "../checks/traefik-gateway.ts";
import {
  composeArguments,
  edgeConfigurationErrors,
  parseHttpWire,
  phoenixAuthSubprotocol,
  SECURITY_HEADERS,
  stackEnvText,
  websocketAccept,
  websocketHandshake,
} from "../lib/traefik-edge.ts";
import { TRAEFIK_TLS_MODES } from "../../scripts/release/live-entra-smoke.ts";

const INLINE_SCRIPT = "\n      // theme boot\n      console.log('boot');\n    ";
const SCRIPT_HASH = `sha256-${createHash("sha256").update(INLINE_SCRIPT, "utf8").digest("base64")}`;
const HTML = `<!doctype html><html><head><script>${INLINE_SCRIPT}</script><script type="module" src="/src/main.tsx"></script></head><body><div id="root"></div></body></html>`;

function csp(scriptSrc = `'self' '${SCRIPT_HASH}'`): string {
  return [
    "default-src 'self'",
    "base-uri 'self'",
    `script-src ${scriptSrc}`,
    "style-src 'self' 'unsafe-inline'",
    "object-src 'none'",
  ].join("; ");
}

function staticConfig(mode: string): Record<string, unknown> {
  const document: Record<string, unknown> = {
    global: { checkNewVersion: false, sendAnonymousUsage: false },
    entryPoints: {
      web: { address: ":80", forwardedHeaders: { trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}" } },
      websecure: { address: ":443", forwardedHeaders: { trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}" } },
      ping: { address: "127.0.0.1:8080" },
    },
    ping: { entryPoint: "ping" },
    providers: { file: { directory: "/etc/traefik/dynamic", watch: true } },
    log: { level: "INFO", noColor: true },
  };
  if (mode === "acme-http") {
    document["certificatesResolvers"] = {
      symmetry: {
        acme: {
          email: "${SYMMETRY_TRAEFIK_ACME_EMAIL:-}",
          caServer: "${SYMMETRY_TRAEFIK_ACME_CA_SERVER:-https://acme-v02.api.letsencrypt.org/directory}",
          storage: "/data/acme.json",
          httpChallenge: { entryPoint: "web" },
        },
      },
    };
  }
  if (mode === "acme-dns") {
    document["certificatesResolvers"] = {
      symmetry: {
        acme: {
          email: "${SYMMETRY_TRAEFIK_ACME_EMAIL:-}",
          caServer: "${SYMMETRY_TRAEFIK_ACME_CA_SERVER:-https://acme-v02.api.letsencrypt.org/directory}",
          storage: "/data/acme.json",
          dnsChallenge: { provider: "${SYMMETRY_TRAEFIK_DNS_PROVIDER:-cloudflare}" },
        },
      },
    };
  }
  if (mode === "tailscale") document["certificatesResolvers"] = { symmetry: { tailscale: {} } };
  return document;
}

function staticConfigYaml(mode: string): string {
  const lines = [
    "global:",
    "  checkNewVersion: false",
    "  sendAnonymousUsage: false",
    "entryPoints:",
    "  web:",
    '    address: ":80"',
    "    forwardedHeaders:",
    '      trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}"',
    "  websecure:",
    '    address: ":443"',
    "    forwardedHeaders:",
    '      trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}"',
    "  ping:",
    '    address: "127.0.0.1:8080"',
    "ping:",
    "  entryPoint: ping",
    "providers:",
    "  file:",
    "    directory: /etc/traefik/dynamic",
    "    watch: true",
  ];
  if (mode === "acme-http") {
    lines.push(
      "certificatesResolvers:",
      "  symmetry:",
      "    acme:",
      '      email: "${SYMMETRY_TRAEFIK_ACME_EMAIL:-}"',
      '      caServer: "${SYMMETRY_TRAEFIK_ACME_CA_SERVER:-https://acme-v02.api.letsencrypt.org/directory}"',
      "      storage: /data/acme.json",
      "      httpChallenge:",
      "        entryPoint: web",
    );
  } else if (mode === "acme-dns") {
    lines.push(
      "certificatesResolvers:",
      "  symmetry:",
      "    acme:",
      '      email: "${SYMMETRY_TRAEFIK_ACME_EMAIL:-}"',
      '      caServer: "${SYMMETRY_TRAEFIK_ACME_CA_SERVER:-https://acme-v02.api.letsencrypt.org/directory}"',
      "      storage: /data/acme.json",
      "      dnsChallenge:",
      '        provider: "${SYMMETRY_TRAEFIK_DNS_PROVIDER:-cloudflare}"',
    );
  } else if (mode === "tailscale") {
    lines.push("certificatesResolvers:", "  symmetry:", "    tailscale: {}");
  }
  lines.push("log:", "  level: INFO", "  noColor: true", "");
  return lines.join("\n");
}

interface PolicyOptions {
  headers?: Record<string, unknown>;
  scriptSrc?: string;
  permanent?: boolean;
  sniStrict?: boolean;
  routers?: Record<string, unknown>;
  extraMiddleware?: Record<string, unknown>;
}

function policy(options: PolicyOptions = {}): Record<string, unknown> {
  return {
    http: {
      ...(options.routers ? { routers: options.routers } : {}),
      middlewares: {
        "https-redirect": { redirectScheme: { scheme: "https", permanent: options.permanent ?? true } },
        "symmetry-headers": {
          headers: {
            stsSeconds: 63072000,
            stsIncludeSubdomains: true,
            contentTypeNosniff: true,
            frameDeny: true,
            referrerPolicy: "strict-origin-when-cross-origin",
            contentSecurityPolicy: csp(options.scriptSrc),
            ...options.headers,
          },
        },
        ...options.extraMiddleware,
      },
      services: { control: { loadBalancer: { servers: [{ url: "http://control:4000" }] } } },
    },
    tls: { options: { default: { minVersion: "VersionTLS12", sniStrict: options.sniStrict ?? true } } },
  };
}

function routers(host: string, mode = "custom-cert"): string {
  const tlsLines = ["      tls:", "        options: default"];
  if (mode === "tailscale") tlsLines.push("        certResolver: symmetry");
  return [
    "http:",
    "  routers:",
    "    https-redirect:",
    "      entryPoints: [web]",
    `      rule: Host(\`${host}\`) && !PathPrefix(\`/.well-known/acme-challenge/\`)`,
    "      middlewares: [https-redirect@file]",
    "      service: control@file",
    "    symmetry:",
    `      rule: Host(\`${host}\`)`,
    "      entryPoints: [websecure]",
    "      service: control@file",
    "      middlewares: [symmetry-headers@file]",
    ...tlsLines,
    "",
  ].join("\n");
}

function store(mode: string, host: string): string {
  if (mode === "custom-cert") {
    return ["tls:", "  certificates:", "    - certFile: /run/symmetry/tls/tls.crt", "      keyFile: /run/symmetry/tls/tls.key", ""].join("\n");
  }
  if (mode === "tailscale") return ["# tailnet certificates come from the router certResolver", ""].join("\n");
  return [
    "tls:",
    "  stores:",
    "    default:",
    "      defaultGeneratedCert:",
    "        resolver: symmetry",
    "        domain:",
    `          main: ${host}`,
    "",
  ].join("\n");
}

test("inline script hashes match the CSP script-src source list in both directions", () => {
  assert.deepEqual(inlineScriptHashes(HTML), [SCRIPT_HASH]);
  assert.doesNotThrow(() => assertCspPinsFrontend(HTML, csp()));
  assert.throws(() => assertCspPinsFrontend(HTML, csp("'self' 'sha256-stalehash='")), /must pin the portal inline script hash/);
  assert.throws(() => assertCspPinsFrontend(HTML, csp(`'self' '${SCRIPT_HASH}' 'sha256-stalehash='`)), /stale inline script hash/);
  assert.throws(() => assertCspPinsFrontend(HTML, csp("'self' 'unsafe-inline'")), /unsafe-inline/);
  assert.throws(() => assertCspPinsFrontend(`${HTML}<script>inline()</script>`, csp()), /exactly one inline theme-boot script/);
});

test("the served CSP must carry exactly the portal inline-script hash", () => {
  assert.doesNotThrow(() => assertServedCspHashes(csp(), [SCRIPT_HASH]));
  assert.throws(() => assertServedCspHashes(csp(), ["sha256-b3RoZXItaGFzaA=="]), /hashes are/);
  assert.throws(() => assertServedCspHashes(csp(`'self' '${SCRIPT_HASH}' 'sha256-stale='`), [SCRIPT_HASH]), /hashes are/);
});

test("the WebSocket opening handshake carries upgrades and the RFC 6455 accept vector", () => {
  // RFC 6455 §1.3 example: the server accept value for this key.
  assert.equal(websocketAccept("dGhlIHNhbXBsZSBub25jZQ=="), "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=");
  const anonymous = websocketHandshake("/socket/websocket?vsn=2.0.0", "symmetry.smoke.test");
  assert.match(anonymous.request, /^Upgrade: websocket$/m);
  assert.match(anonymous.request, /^Connection: Upgrade$/m);
  assert.match(anonymous.request, /^Sec-WebSocket-Version: 13$/m);
  assert.doesNotMatch(anonymous.request, /^Sec-WebSocket-Protocol:/m);
  assert.doesNotMatch(anonymous.request, /^Origin:/m);
  const authenticated = websocketHandshake("/socket/websocket?vsn=2.0.0", "symmetry.smoke.test", "sym_inst_abc");
  assert.equal(
    /^Sec-WebSocket-Protocol: (.*)$/m.exec(authenticated.request)?.[1],
    phoenixAuthSubprotocol("sym_inst_abc"),
  );
  assert.doesNotMatch(phoenixAuthSubprotocol("sym_inst_abc"), /=/);
  assert.equal(Buffer.from(phoenixAuthSubprotocol("sym_inst_abc").split(".").pop() ?? "", "base64").toString("utf8"), "sym_inst_abc");
});

test("cspDirective reads one directive and ignores lookalikes", () => {
  assert.equal(cspDirective("script-src 'self'; style-src 'self'", "script-src"), "'self'");
  assert.equal(cspDirective("default-src 'self'; script-src-elem 'none'", "script-src"), null);
  assert.equal(cspDirective("default-src 'self'", "script-src"), null);
});

test("forwarded header trust is never insecure, at any depth", () => {
  assert.doesNotThrow(() => assertForwardedHeadersNotInsecure({ a: { b: [{ insecure: false }] } }, "fixture"));
  assert.throws(() => assertForwardedHeadersNotInsecure({ entryPoints: { web: { forwardedHeaders: { insecure: true } } } }, "fixture"), /never set/);
  assert.throws(() => assertForwardedHeadersNotInsecure([{ nested: { insecure: true } }], "fixture"), /never set/);
});

test("every TLS mode declares the shared entrypoints and only its own resolver", () => {
  for (const mode of TLS_MODES) assert.doesNotThrow(() => assertStaticConfig(mode, staticConfig(mode)));
  assert.throws(() => assertStaticConfig("acme-http", staticConfig("custom-cert")), /certificatesResolvers.symmetry/);
  assert.throws(() => assertStaticConfig("custom-cert", staticConfig("acme-http")), /must not declare a certificate resolver/);
  assert.throws(
    () => assertStaticConfig("acme-http", { ...staticConfig("acme-http"), certificatesResolvers: { symmetry: { acme: { storage: "/data/acme.json" } } } }),
    /httpChallenge entryPoint/,
  );
  assert.throws(
    () => assertStaticConfig("acme-dns", { ...staticConfig("acme-dns"), certificatesResolvers: { symmetry: { acme: { storage: "/data/acme.json", dnsChallenge: {} } } } }),
    /dnsChallenge provider/,
  );
  assert.throws(
    () =>
      assertStaticConfig("custom-cert", {
        ...staticConfig("custom-cert"),
        entryPoints: {
          web: { address: ":80", forwardedHeaders: { trustedIPs: "" }, http: { redirections: {} } },
          websecure: { address: ":443", forwardedHeaders: { trustedIPs: "" } },
          ping: { address: "127.0.0.1:8080" },
        },
      }),
    /must not redirect at the entrypoint/,
  );
  assert.throws(
    () =>
      assertStaticConfig("custom-cert", {
        ...staticConfig("custom-cert"),
        entryPoints: {
          web: { address: ":80", forwardedHeaders: { trustedIPs: "" } },
          websecure: { address: ":443", forwardedHeaders: { trustedIPs: "" } },
          ping: { address: "0.0.0.0:8080" },
        },
      }),
    /ping address/,
  );
  assert.throws(
    () =>
      assertStaticConfig("custom-cert", {
        ...staticConfig("custom-cert"),
        entryPoints: {
          web: { address: ":80" },
          websecure: { address: ":443", forwardedHeaders: { trustedIPs: "" } },
          ping: { address: "127.0.0.1:8080" },
        },
      }),
    /forwardedHeaders\.trustedIPs/,
  );
});

test("the shared policy pins HTTPS, headers, TLS and the control upstream", () => {
  assert.doesNotThrow(() => assertSharedPolicy(policy(), HTML));
  assert.throws(() => assertSharedPolicy(policy({ headers: { frameDeny: false } }), HTML), /X-Frame-Options/);
  assert.throws(() => assertSharedPolicy(policy({ headers: { stsPreload: true } }), HTML), /HSTS preload/);
  assert.throws(() => assertSharedPolicy(policy({ headers: { referrerPolicy: "no-referrer" } }), HTML), /Referrer-Policy/);
  assert.throws(() => assertSharedPolicy(policy({ scriptSrc: "'self'" }), HTML), /must pin the portal inline script hash/);
  assert.throws(() => assertSharedPolicy(policy({ permanent: false }), HTML), /never a temporary redirect/);
  assert.throws(() => assertSharedPolicy(policy({ sniStrict: false }), HTML), /sniStrict/);
  assert.throws(() => assertSharedPolicy(policy({ routers: { any: {} } }), HTML), /must not declare routers/);
  assert.throws(() => assertSharedPolicy(policy({ extraMiddleware: { buffer: { buffering: { maxRequestBodyBytes: 1 } } } }), HTML), /buffering middleware/);
  assert.throws(() => assertSharedPolicy(policy({ extraMiddleware: { gzip: { compress: true } } }), HTML), /compress middleware/);
});

test("rendered routers pin the exact Host and keep the security middleware", () => {
  assert.doesNotThrow(() => assertRenderedRouters("custom-cert", routers("symmetry.smoke.test"), "symmetry.smoke.test"));
  assert.doesNotThrow(() => assertRenderedRouters("tailscale", routers("symmetry.tailnet-smoke.ts.net", "tailscale"), "symmetry.tailnet-smoke.ts.net"));
  assert.throws(() => assertRenderedRouters("custom-cert", routers("symmetry.smoke.test"), "other.smoke.test"), /https-redirect rule/);
  assert.throws(
    () =>
      assertRenderedRouters(
        "custom-cert",
        routers("symmetry.smoke.test").replace("middlewares: [symmetry-headers@file]", "middlewares: []"),
        "symmetry.smoke.test",
      ),
    /symmetry-headers@file/,
  );
  assert.throws(
    () =>
      assertRenderedRouters(
        "custom-cert",
        routers("symmetry.smoke.test").replace("options: default", "options: symmetry@file"),
        "symmetry.smoke.test",
      ),
    /TLS options/,
  );
  // Tailscale only fetches for routers naming its resolver, so the trigger must never be dropped.
  assert.throws(
    () => assertRenderedRouters("tailscale", routers("symmetry.tailnet-smoke.ts.net"), "symmetry.tailnet-smoke.ts.net"),
    /tls\.certResolver/,
  );
  assert.throws(
    () => assertRenderedRouters("acme-http", routers("symmetry.smoke.test", "tailscale"), "symmetry.smoke.test"),
    /must not set tls\.certResolver/,
  );
});

test("the TLS store is the only mode-specific certificate source", () => {
  assert.doesNotThrow(() => assertRenderedStore("custom-cert", store("custom-cert", "symmetry.smoke.test"), "symmetry.smoke.test"));
  assert.doesNotThrow(() => assertRenderedStore("acme-http", store("acme-http", "symmetry.smoke.test"), "symmetry.smoke.test"));
  assert.doesNotThrow(() => assertRenderedStore("tailscale", store("tailscale", "symmetry.tailnet-smoke.ts.net"), "symmetry.tailnet-smoke.ts.net"));
  assert.throws(() => assertRenderedStore("acme-http", store("acme-http", "other.test"), "symmetry.smoke.test"), /default certificate domain/);
  assert.throws(
    () => assertRenderedStore("tailscale", store("acme-http", "symmetry.tailnet-smoke.ts.net"), "symmetry.tailnet-smoke.ts.net"),
    /must not declare TLS/,
  );
  // paerser refuses a document whose only element is an empty tls block, so tailscale renders none.
  assert.throws(() => assertRenderedStore("tailscale", "tls: {}\n", "symmetry.tailnet-smoke.ts.net"), /must not declare TLS/);
  assert.throws(
    () => assertRenderedStore("custom-cert", `${store("custom-cert", "symmetry.smoke.test")}  stores:\n    default: {}\n`, "symmetry.smoke.test"),
    /must not declare a TLS store/,
  );
});

test("the release script and the harness share one TLS mode list", () => {
  assert.deepEqual([...TRAEFIK_TLS_MODES], [...TLS_MODES]);
});

function productionCompose(): Record<string, unknown> {
  return {
    services: {
      edge: {
        image: TRAEFIK_IMAGE,
        command: ["--configFile=/etc/traefik/traefik.yaml"],
        env_file: [{ path: "${SYMMETRY_TRAEFIK_ENV_FILE:-./docker/traefik/edge.env}", required: false }],
        ports: ["${SYMMETRY_HTTP_PORT:-80}:80", "${SYMMETRY_HTTPS_PORT:-443}:443"],
        volumes: [
          { type: "bind", source: "./docker/traefik/dynamic/policy.yaml", target: "/etc/traefik/dynamic/policy.yaml", read_only: true },
          { type: "bind", source: "${SYMMETRY_TRAEFIK_ACME_DIR:-./docker/traefik/acme}", target: "/data" },
          { type: "bind", source: "${SYMMETRY_TAILSCALE_SOCKET_DIR:-./docker/traefik/tailscale}", target: "/var/run/tailscale", read_only: true },
          { type: "bind", source: "${SYMMETRY_TLS_CERT_FILE:-./docker/traefik/certs/tls.crt}", target: "/run/symmetry/tls/tls.crt", read_only: true },
          { type: "bind", source: "${SYMMETRY_TLS_KEY_FILE:-./docker/traefik/certs/tls.key}", target: "/run/symmetry/tls/tls.key", read_only: true },
        ],
        configs: [
          { source: "static-${SYMMETRY_TLS_MODE:-custom-cert}", target: "/etc/traefik/traefik.yaml" },
          { source: "routers-${SYMMETRY_TLS_MODE:-custom-cert}", target: "/etc/traefik/dynamic/100-routers.yaml" },
          { source: "${SYMMETRY_TLS_MODE:-custom-cert}", target: "/etc/traefik/dynamic/000-tls.yaml" },
        ],
        healthcheck: { test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/ping"] },
        networks: ["edge", "backend"],
      },
    },
    networks: {
      backend: { internal: true, ipam: { config: [{ subnet: "${SYMMETRY_BACKEND_SUBNET:-172.30.0.0/24}" }] } },
    },
    configs: {
      "static-custom-cert": { content: staticConfigYaml("custom-cert") },
      "static-acme-http": { content: staticConfigYaml("acme-http") },
      "static-acme-dns": { content: staticConfigYaml("acme-dns") },
      "static-tailscale": { content: staticConfigYaml("tailscale") },
      "routers-custom-cert": { content: routers("${PHX_HOST}") },
      "routers-acme-http": { content: routers("${PHX_HOST}") },
      "routers-acme-dns": { content: routers("${PHX_HOST}") },
      "routers-tailscale": { content: routers("${PHX_HOST}", "tailscale") },
      "custom-cert": { content: store("custom-cert", "unused") },
      "acme-http": { content: store("acme-http", "${PHX_HOST}") },
      "acme-dns": { content: store("acme-http", "${PHX_HOST}") },
      tailscale: { content: store("tailscale", "unused") },
    },
  };
}

function edgeService(document: Record<string, unknown>): Record<string, unknown> {
  const services = document["services"] as Record<string, Record<string, unknown>>;
  const edge = services["edge"];
  if (edge === undefined) throw new Error("fixture has no edge service");
  return edge;
}

function mutateCompose(change: (edge: Record<string, unknown>, configs: Record<string, Record<string, unknown>>) => void): Record<string, unknown> {
  const document = structuredClone(productionCompose());
  const configs = document["configs"] as Record<string, Record<string, unknown>>;
  change(edgeService(document), configs);
  return document;
}

test("the production compose edge stays pinned, read-only and BYO-safe", () => {
  assert.doesNotThrow(() => assertProductionEdge(productionCompose()));
  assert.throws(() => assertProductionEdge(mutateCompose((edge) => { edge["image"] = "traefik:latest"; })), /edge image/);
  assert.throws(() => assertProductionEdge(mutateCompose((edge) => { (edge["volumes"] as Array<Record<string, unknown>>)[0]!["read_only"] = false; })), /must be read-only/);
  assert.throws(() => assertProductionEdge(mutateCompose((edge) => { (edge["command"] as string[]).push("--entrypoints.websecure.forwardedHeaders.trustedIPs="); })), /edge command must be/);
  assert.throws(
    () => assertProductionEdge(mutateCompose((_edge, configs) => { configs["static-custom-cert"] = { content: staticConfigYaml("custom-cert").replace('trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}"', "insecure: true") }; })),
    /forwardedHeaders\.trustedIPs|never set/,
  );
  assert.throws(
    () => assertProductionEdge(mutateCompose((_edge, configs) => { configs["static-custom-cert"] = { content: staticConfigYaml("custom-cert").replace('trustedIPs: "${SYMMETRY_TRAEFIK_TRUSTED_IPS:-}"', 'trustedIPs: ""\n      insecure: true') }; })),
    /never set/,
  );
  assert.throws(
    () => assertProductionEdge(mutateCompose((_edge, configs) => { configs["acme-dns"] = { content: store("custom-cert", "unused") }; })),
    /must match acme-http/,
  );
  assert.throws(
    () =>
      assertProductionEdge(
        mutateCompose((edge) => {
          edge["volumes"] = (edge["volumes"] as Array<Record<string, unknown>>).filter((entry) => entry["target"] !== "/var/run/tailscale");
        }),
      ),
    /tailscale socket mount/,
  );
  assert.throws(
    () =>
      assertProductionEdge(
        mutateCompose((edge) => {
          (edge["configs"] as Array<Record<string, unknown>>)[1]!["source"] = "edge-routers";
        }),
      ),
    /routers config/,
  );
  const driftedSubnet = productionCompose();
  const backendNetwork = (driftedSubnet["networks"] as Record<string, unknown>)["backend"] as {
    ipam: { config: Array<Record<string, unknown>> };
  };
  backendNetwork.ipam.config[0]!["subnet"] = "10.0.0.0/8";
  assert.throws(() => assertProductionEdge(driftedSubnet), /backend subnet/);

  const byo = { services: { edge: { profiles: ["byo-proxy"] }, control: { ports: ["127.0.0.1:${SYMMETRY_BIND_PORT:-4000}:4000"] } } };
  assert.doesNotThrow(() => assertByoProxyOverlay(byo));
  assert.throws(() => assertByoProxyOverlay({ services: { edge: {}, control: { ports: ["0.0.0.0:4000:4000"] } } }), /behind the byo-proxy profile/);
});

test("parseHttpWire handles content-length, chunked and frameless responses", () => {
  assert.equal(parseHttpWire(Buffer.from("HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n")).status, 204);
  const chunked = Buffer.from("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n");
  assert.equal(parseHttpWire(chunked).body.toString("utf8"), "hello world");
  const upgrade = parseHttpWire(Buffer.from("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"));
  assert.equal(upgrade.status, 101);
  assert.equal(upgrade.body.length, 0);
  assert.throws(() => parseHttpWire(Buffer.from("HTTP/1.1 200 OK\r\n")), /incomplete HTTP response/);
  assert.throws(() => parseHttpWire(Buffer.from("garbage\r\n\r\n")), /unrecognized HTTP status line/);
});

test("composeArguments keeps the project, files and env file in one deterministic order", () => {
  assert.deepEqual(composeArguments("p1", ["compose.production.yaml", "compose.bundled.yaml"], ".env.production", ["up", "--detach"]), [
    "compose",
    "--project-name",
    "p1",
    "--file",
    "compose.production.yaml",
    "--file",
    "compose.bundled.yaml",
    "--env-file",
    ".env.production",
    "up",
    "--detach",
  ]);
});

test("the smoke env file carries every required production key and no placeholder", () => {
  const env = stackEnvText({
    controlImage: "symmetry-control:ci",
    host: "symmetry.smoke.test",
    origin: "https://symmetry.smoke.test:18443",
    certFile: "/tmp/tls.crt",
    keyFile: "/tmp/tls.key",
    acmeDir: "/tmp/acme",
    httpPort: 18080,
    httpsPort: 18443,
    bindPort: 14000,
    trustedProxies: "172.29.30.5/32",
    subnet: "172.29.30.0/24",
    tlsMode: "custom-cert",
  });
  for (const key of [
    "SYMMETRY_CONTROL_IMAGE",
    "SYMMETRY_TLS_MODE",
    "SYMMETRY_BACKEND_SUBNET",
    "SYMMETRY_TLS_CERT_FILE",
    "PHX_HOST",
    "SECRET_KEY_BASE",
    "SYMMETRY_PUBLIC_ORIGIN",
    "ENTRA_TENANT_ID",
    "ENTRA_CLIENT_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY",
    "SYMMETRY_WEBHOOK_TRUSTED_PROXIES",
  ]) {
    assert.match(env, new RegExp(`^${key}=.+$`, "m"));
  }
  assert.doesNotMatch(env, /change-me|example\./);
  assert.equal(Buffer.from(/^SYMMETRY_CLOAK_PRIMARY_KEY=(.+)$/m.exec(env)?.[1] ?? "", "base64").length, 32);
});

test("only Traefik error lines fail the edge check", () => {
  const transcript = [
    "2026-12-12T00:00:00Z INF Starting provider *file.Provider",
    '2026-12-12T00:00:01Z WRN TLS options "symmetry@file": post-quantum warning',
    "2026-12-12T00:00:02Z ERR error while parsing rule: unexpected token",
    "\x1b[90m2026-12-12T00:00:03Z\x1b[0m \x1b[31mERR\x1b[0m colored error line",
    '{"level":"error","message":"json error"}',
  ].join("\n");
  assert.deepEqual(edgeConfigurationErrors(transcript), [
    "2026-12-12T00:00:02Z ERR error while parsing rule: unexpected token",
    "2026-12-12T00:00:03Z ERR colored error line",
    '{"level":"error","message":"json error"}',
  ]);
  assert.deepEqual(edgeConfigurationErrors("all quiet"), []);
});

test("the edge must deliver every security header the check module expects", () => {
  assert.deepEqual(Object.keys(SECURITY_HEADERS).sort(), [
    "referrer-policy",
    "strict-transport-security",
    "x-content-type-options",
    "x-frame-options",
  ]);
  assert.equal(SECURITY_HEADERS["x-frame-options"], "DENY");
  assert.equal(SECURITY_HEADERS["referrer-policy"], "strict-origin-when-cross-origin");
  assert.match(SECURITY_HEADERS["strict-transport-security"], /^max-age=63072000; includeSubDomains$/);
});
