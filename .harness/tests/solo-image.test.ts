import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, test } from "bun:test";
import {
  assertBundledCompose,
  assertDevelopmentCompose,
  assertExternalCompose,
  assertSoloCompose,
  assertSoloImageConfig,
  composeDurationSeconds,
  controlVersion,
  healthzVersion,
} from "../checks/solo-image.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const tempDirs: string[] = [];

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop();
    if (dir) rmSync(dir, { recursive: true, force: true });
  }
});

function tempDirectory(): string {
  const directory = mkdtempSync(path.join(tmpdir(), "symmetry-solo-"));
  tempDirs.push(directory);
  return directory;
}

function imageConfig(overrides: Record<string, unknown> = {}): string {
  return JSON.stringify({
    User: "65532:65532",
    Env: ["PATH=/usr/local/bin", "RELEASE_DISTRIBUTION=none"],
    Volumes: { "/var/lib/symmetry": {} },
    ExposedPorts: { "4000/tcp": {} },
    Healthcheck: { Test: ["CMD", "symmetry-solo", "healthcheck"] },
    StopSignal: "SIGTERM",
    Entrypoint: ["/usr/local/bin/symmetry-solo"],
    Cmd: ["run"],
    ...overrides,
  });
}

const databaseEnvironment = {
  DATABASE_URL: "",
  PGHOST: "postgres",
  PGPORT: "5432",
  PGDATABASE: "symmetry_control",
  PGUSER: "symmetry",
  PGPASSWORD: "bundled-password",
  PGSSLMODE: "disable",
  PGSSLROOTCERT: "",
  SYMMETRY_DB_AUTH_PROVIDER: "static",
};

function soloCompose(): Record<string, unknown> {
  return {
    services: {
      control: {
        image: "ghcr.io/wxxb789/symmetry-solo:latest",
        environment: {
          PHX_HOST: "localhost",
          SECRET_KEY_BASE: "solo-secret",
          SYMMETRY_PUBLIC_ORIGIN: "http://localhost:4000",
          ENTRA_TENANT_ID: "11111111-1111-1111-1111-111111111111",
          ENTRA_CLIENT_ID: "11111111-1111-1111-1111-111111111111",
          SYMMETRY_CLOAK_PRIMARY_KEY_ID: "solo-key",
          SYMMETRY_CLOAK_PRIMARY_KEY: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
        },
        volumes: [{ type: "volume", source: "symmetry_solo_data", target: "/var/lib/symmetry" }],
        ports: [{ mode: "ingress", host_ip: "127.0.0.1", target: 4000, published: "4000", protocol: "tcp" }],
        stop_grace_period: "1m0s",
      },
    },
    volumes: { symmetry_solo_data: null },
  };
}

function bundledCompose(): Record<string, unknown> {
  return {
    services: {
      control: { environment: { ...databaseEnvironment } },
      "control-migrate": {
        environment: { ...databaseEnvironment },
        depends_on: { postgres: { condition: "service_healthy" } },
      },
      postgres: {
        image: "postgres:18.6-alpine",
        healthcheck: { test: ["CMD-SHELL", "pg_isready"] },
        networks: { database: null },
        volumes: [{ type: "volume", source: "symmetry_bundled_pg", target: "/var/lib/postgresql" }],
      },
    },
    volumes: { symmetry_bundled_pg: null },
  };
}

function externalCompose(): Record<string, unknown> {
  return {
    services: {
      control: { environment: { DATABASE_URL: "postgresql://symmetry:secret@db.internal:5432/symmetry_control" } },
      "control-migrate": { environment: { DATABASE_URL: "postgresql://symmetry:secret@db.internal:5432/symmetry_control" } },
      edge: {},
    },
  };
}

test("controlVersion reads the release version from control/mix.exs and rejects ambiguous manifests", () => {
  const version = controlVersion(ROOT);
  assert.match(version, /^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/);
  assert.ok(readFileSync(path.join(ROOT, "control", "mix.exs"), "utf8").includes(`version: "${version}"`));
});

test("controlVersion rejects a missing, duplicated or non-semver version", () => {
  assert.throws(() => controlVersion(tempDirectory()), Error);
  for (const manifest of [
    'defmodule X do\n  def project, do: [app: :x]\nend\n',
    'defmodule X do\n  def project, do: [version: "0.2.0", other: [version: "0.2.1"]]\nend\n',
    'defmodule X do\n  def project, do: [version: "next"]\nend\n',
  ]) {
    const root = tempDirectory();
    const controlDir = path.join(root, "control");
    mkdirSync(controlDir);
    writeFileSync(path.join(controlDir, "mix.exs"), manifest);
    assert.throws(() => controlVersion(root), /must declare exactly one version/);
  }
});

test("healthzVersion binds /healthz to the mix.exs version and status", () => {
  assert.equal(healthzVersion('{"status":"ok","version":"0.2.0"}', "0.2.0"), "0.2.0");
  assert.throws(() => healthzVersion('{"status":"ok","version":"0.2.1"}', "0.2.0"), /reports version/);
  assert.throws(() => healthzVersion('{"status":"ok"}', "0.2.0"), /did not report a version/);
  assert.throws(() => healthzVersion('{"status":"degraded","version":"0.2.0"}', "0.2.0"), /status/);
  assert.throws(() => healthzVersion("not-json", "0.2.0"), /did not return JSON/);
});

test("assertSoloImageConfig enforces the single-volume non-root contract", () => {
  assert.doesNotThrow(() => assertSoloImageConfig(imageConfig()));
  for (const [label, overrides] of [
    ["root user", { User: "0:0" }],
    ["extra volume", { Volumes: { "/var/lib/symmetry": {}, "/var/lib/postgresql": {} } }],
    ["published postgres", { ExposedPorts: { "4000/tcp": {}, "5432/tcp": {} } }],
    ["missing healthcheck", { Healthcheck: undefined }],
    ["unbounded stop signal", { StopSignal: "SIGKILL" }],
    ["shell entrypoint", { Entrypoint: ["/bin/sh", "-c", "symmetry-solo"] }],
    ["wrong command", { Cmd: ["start"] }],
    ["distributed release", { Env: ["PATH=/usr/local/bin", "RELEASE_DISTRIBUTION=sname"] }],
  ] as const) {
    assert.throws(() => assertSoloImageConfig(imageConfig(overrides)), Error, label);
  }
});

test("assertSoloCompose keeps the solo mode to one container, one volume and supervisor-owned database settings", () => {
  assert.doesNotThrow(() => assertSoloCompose(soloCompose()));

  const withDatabase = soloCompose();
  const withDatabaseEnvironment = (withDatabase["services"] as Record<string, Record<string, unknown>>)["control"]?.["environment"];
  if (typeof withDatabaseEnvironment !== "object" || withDatabaseEnvironment === null) throw new Error("fixture shape");
  (withDatabaseEnvironment as Record<string, unknown>)["DATABASE_URL"] = "${DATABASE_URL:-}";
  assert.throws(() => assertSoloCompose(withDatabase), /must not forward DATABASE_URL/);

  const secondService = soloCompose();
  (secondService["services"] as Record<string, unknown>)["postgres"] = { image: "postgres:18.6-alpine" };
  assert.throws(() => assertSoloCompose(secondService), /only the control service/);

  const noVolume = soloCompose();
  (noVolume["services"] as Record<string, Record<string, unknown>>)["control"]!["volumes"] = [];
  assert.throws(() => assertSoloCompose(noVolume), /mount exactly/);

  const exposesPostgres = soloCompose();
  (exposesPostgres["services"] as Record<string, Record<string, unknown>>)["control"]!["ports"] = [
    { host_ip: "127.0.0.1", target: 4000 },
    { host_ip: "127.0.0.1", target: 5432 },
  ];
  assert.throws(() => assertSoloCompose(exposesPostgres), /publish only the control port/);

  const wildcardBind = soloCompose();
  (wildcardBind["services"] as Record<string, Record<string, unknown>>)["control"]!["ports"] = [
    { host_ip: "0.0.0.0", target: 4000 },
  ];
  assert.throws(() => assertSoloCompose(wildcardBind), /default port binding must be loopback/);

  const missingRequired = soloCompose();
  const missingEnvironment = (missingRequired["services"] as Record<string, Record<string, unknown>>)["control"]?.["environment"];
  if (typeof missingEnvironment !== "object" || missingEnvironment === null) throw new Error("fixture shape");
  delete (missingEnvironment as Record<string, unknown>)["ENTRA_CLIENT_ID"];
  assert.throws(() => assertSoloCompose(missingRequired), /required ENTRA_CLIENT_ID/);

  const shortGrace = soloCompose();
  const shortGraceService = (shortGrace["services"] as Record<string, Record<string, unknown>>)["control"]!;
  shortGraceService["stop_grace_period"] = "10s";
  assert.throws(() => assertSoloCompose(shortGrace), /stop_grace_period/);

  const missingGrace = soloCompose();
  delete (missingGrace["services"] as Record<string, Record<string, unknown>>)["control"]!["stop_grace_period"];
  assert.throws(() => assertSoloCompose(missingGrace), /stop_grace_period/);
});

test("composeDurationSeconds parses the rendered stop grace period", () => {
  assert.equal(composeDurationSeconds("60s"), 60);
  assert.equal(composeDurationSeconds("1m0s"), 60);
  assert.equal(composeDurationSeconds("1m30s"), 90);
  assert.equal(composeDurationSeconds("1h0m0s"), 3600);
  assert.throws(() => composeDurationSeconds(""), /invalid Compose duration/);
  assert.throws(() => composeDurationSeconds("soon"), /invalid Compose duration/);
});

test("assertBundledCompose requires a PostgreSQL 18 container reached through split PG settings", () => {
  assert.doesNotThrow(() => assertBundledCompose(bundledCompose()));

  const downgraded = bundledCompose();
  (downgraded["services"] as Record<string, Record<string, unknown>>)["postgres"]!["image"] = "postgres:17-alpine";
  assert.throws(() => assertBundledCompose(downgraded), /PostgreSQL 18 image/);

  const urlConfigured = bundledCompose();
  const controlEnvironment = (urlConfigured["services"] as Record<string, Record<string, unknown>>)["control"]?.["environment"];
  if (typeof controlEnvironment !== "object" || controlEnvironment === null) throw new Error("fixture shape");
  (controlEnvironment as Record<string, unknown>)["DATABASE_URL"] = "postgresql://symmetry:pw@postgres:5432/symmetry_control";
  assert.throws(() => assertBundledCompose(urlConfigured), /DATABASE_URL must stay empty/);

  const unwaiting = bundledCompose();
  delete (unwaiting["services"] as Record<string, Record<string, unknown>>)["control-migrate"]!["depends_on"];
  assert.throws(() => assertBundledCompose(unwaiting), /must wait for a healthy bundled postgres/);

  const isolated = bundledCompose();
  (isolated["services"] as Record<string, Record<string, unknown>>)["postgres"]!["networks"] = { backend: null };
  assert.throws(() => assertBundledCompose(isolated), /database network/);

  const ephemeral = bundledCompose();
  (ephemeral["services"] as Record<string, Record<string, unknown>>)["postgres"]!["volumes"] = [];
  assert.throws(() => assertBundledCompose(ephemeral), /must persist/);
});

test("assertExternalCompose forbids a bundled database and requires the operator connection", () => {
  assert.doesNotThrow(() => assertExternalCompose(externalCompose()));

  const bundledDatabase = externalCompose();
  (bundledDatabase["services"] as Record<string, unknown>)["postgres"] = { image: "postgres:18.6-alpine" };
  assert.throws(() => assertExternalCompose(bundledDatabase), /control, control-migrate and edge/);

  const unconfigured = externalCompose();
  const controlEnvironment = (unconfigured["services"] as Record<string, Record<string, unknown>>)["control"]?.["environment"];
  if (typeof controlEnvironment !== "object" || controlEnvironment === null) throw new Error("fixture shape");
  (controlEnvironment as Record<string, unknown>)["DATABASE_URL"] = "";
  assert.throws(() => assertExternalCompose(unconfigured), /external DATABASE_URL/);
});

test("assertDevelopmentCompose keeps the trusted-local stack on PostgreSQL 18", () => {
  const development = {
    services: {
      postgres: { image: "postgres:18.6-alpine" },
      "control-migrate": {},
      control: {},
    },
  };
  assert.doesNotThrow(() => assertDevelopmentCompose(development));
  (development["services"] as Record<string, Record<string, unknown>>)["postgres"]!["image"] = "postgres:17-alpine";
  assert.throws(() => assertDevelopmentCompose(development), /PostgreSQL 18 image/);
});
