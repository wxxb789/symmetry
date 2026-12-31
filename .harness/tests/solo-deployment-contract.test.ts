import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  assertBundledCompose,
  assertDevelopmentCompose,
  assertExternalCompose,
  assertSoloCompose,
  assertSoloImageConfig,
  composeDurationSeconds,
  healthzVersion,
} from "../checks/solo-image.ts";
import { controlVersion } from "../lib/control-version.ts";
import { tempDirs } from "./support.ts";

const tempDir = tempDirs();
type Doc = any;

function rejects(assertion: (document: Doc) => void, baseline: Doc, cases: Array<[(document: Doc) => void, RegExp]>): void {
  assert.doesNotThrow(() => assertion(baseline));
  for (const [mutate, problem] of cases) {
    const document = structuredClone(baseline);
    mutate(document);
    assert.throws(() => assertion(document), problem, String(problem));
  }
}

test("the release version is the single semver version of control/mix.exs", () => {
  const read = (mix: string): string => controlVersion(tempDir({ "control/mix.exs": mix }));
  assert.equal(read('def project, do: [version: "1.2.3-rc.1"]'), "1.2.3-rc.1");
  for (const mix of ["[app: :x]", '[version: "1.2"]', '[version: "1.2.3"]\n[version: "1.2.3"]']) {
    assert.throws(() => read(mix), /exactly one semver version/, mix);
  }
});

test("healthz must be an ok JSON object reporting that version", () => {
  assert.equal(healthzVersion('{"status":"ok","version":"1.2.3"}', "1.2.3"), "1.2.3");
  const cases: Array<[string, RegExp]> = [
    ["<html>", /did not return JSON/],
    ["[]", /did not return a JSON object/],
    ['{"status":"down","version":"1.2.3"}', /status is "down"/],
    ['{"status":"ok"}', /did not report a version/],
    ['{"status":"ok","version":"1.2.4"}', /want "1\.2\.3"/],
  ];
  for (const [body, problem] of cases) assert.throws(() => healthzVersion(body, "1.2.3"), problem, body);
});

test("the solo image is non-root with one volume, one port, a healthcheck and no distribution", () => {
  const image = {
    User: "65532:65532",
    Env: ["PATH=/usr/local/bin", "RELEASE_DISTRIBUTION=none"],
    Volumes: { "/var/lib/symmetry": {} },
    ExposedPorts: { "4000/tcp": {} },
    Healthcheck: { Test: ["CMD", "symmetry-solo", "healthcheck"] },
    StopSignal: "SIGTERM",
    Entrypoint: ["/usr/local/bin/symmetry-solo"],
    Cmd: ["run"],
  };
  rejects((document) => assertSoloImageConfig(JSON.stringify(document)), image, [
    [(d) => (d.User = "0"), /non-root/],
    [(d) => (d.Volumes["/data"] = {}), /exactly the .* volume/],
    [(d) => (d.ExposedPorts["4369/tcp"] = {}), /only 4000\/tcp/],
    [(d) => delete d.Healthcheck, /healthcheck/],
    [(d) => (d.StopSignal = "SIGKILL"), /SIGTERM/],
    [(d) => (d.Entrypoint = ["/bin/sh", "-c"]), /entrypoint/],
    [(d) => (d.Cmd = ["sh"]), /command is/],
    [(d) => (d.Env = []), /RELEASE_DISTRIBUTION=none/],
  ]);
});

const required = [
  "PHX_HOST", "SECRET_KEY_BASE", "SYMMETRY_PUBLIC_ORIGIN", "ENTRA_TENANT_ID", "ENTRA_CLIENT_ID",
  "SYMMETRY_CLOAK_PRIMARY_KEY_ID", "SYMMETRY_CLOAK_PRIMARY_KEY",
];

test("solo compose is one container, one volume, a loopback port and no database settings", () => {
  const compose = {
    services: {
      control: {
        environment: Object.fromEntries(required.map((name) => [name, "value"])),
        volumes: [{ target: "/var/lib/symmetry" }],
        ports: [{ host_ip: "127.0.0.1", target: 4000 }],
        stop_grace_period: "1m0s",
      },
    },
    volumes: { symmetry_solo_data: null },
  };
  const control = (d: Doc): Doc => d.services.control;
  rejects(assertSoloCompose, compose, [
    [(d) => (d.services.postgres = {}), /only the control service/],
    [(d) => (control(d).environment.DATABASE_URL = ""), /must not forward DATABASE_URL/],
    [(d) => (control(d).environment.PGPASSWORD = "x"), /must not forward PGPASSWORD/],
    [(d) => (control(d).environment.SYMMETRY_DEV_AUTH_BYPASS = "0"), /SYMMETRY_DEV_AUTH_BYPASS/],
    ...required.map((name): [(d: Doc) => void, RegExp] => [(d) => (control(d).environment[name] = " "), new RegExp(`required ${name}`)]),
    [(d) => control(d).volumes.push({ target: "/x" }), /mount exactly/],
    [(d) => (control(d).ports[0].host_ip = "0.0.0.0"), /loopback/],
    [(d) => control(d).ports.push({ host_ip: "127.0.0.1", target: 5432 }), /only the control port/],
    [(d) => (d.volumes.other = null), /symmetry_solo_data volume/],
    [(d) => delete control(d).stop_grace_period, /stop_grace_period/],
    [(d) => (control(d).stop_grace_period = "59s"), /at least 60s/],
  ]);
  assert.equal(composeDurationSeconds("1h2m3.5s"), 3723.5);
  for (const invalid of ["", "90", "1d"]) assert.throws(() => composeDurationSeconds(invalid), /invalid Compose duration/);
});

test("bundled mode runs a persisted PostgreSQL 18 reached through split PG settings", () => {
  const environment = {
    DATABASE_URL: "", PGHOST: "postgres", PGDATABASE: "symmetry_control", PGUSER: "symmetry", PGPASSWORD: "p",
    PGSSLMODE: "disable", PGSSLROOTCERT: "", SYMMETRY_DB_AUTH_PROVIDER: "static",
  };
  const compose = {
    services: {
      control: { environment },
      "control-migrate": { environment, depends_on: { postgres: { condition: "service_healthy" } } },
      postgres: {
        image: "postgres:18.6-alpine",
        healthcheck: { test: ["CMD-SHELL", "pg_isready"] },
        networks: { database: null },
        volumes: [{ target: "/var/lib/postgresql" }],
      },
    },
    volumes: { symmetry_bundled_pg: null },
  };
  rejects(assertBundledCompose, compose, [
    [(d) => delete d.services.postgres, /must add a postgres service/],
    [(d) => (d.services.postgres.image = "postgres:17"), /PostgreSQL 18/],
    [(d) => (d.services.postgres.healthcheck.test = ["CMD", "true"]), /pg_isready/],
    [(d) => (d.services.postgres.networks = {}), /database network/],
    [(d) => (d.services.postgres.volumes = []), /persist/],
    [(d) => (d.services["control-migrate"].depends_on.postgres.condition = "service_started"), /healthy bundled postgres/],
    [(d) => (d.services.control.environment = { ...environment, DATABASE_URL: "postgresql://x" }), /DATABASE_URL must stay empty/],
    [(d) => (d.services.control.environment = { ...environment, PGPASSWORD: "" }), /PGPASSWORD/],
    [(d) => delete d.volumes.symmetry_bundled_pg, /symmetry_bundled_pg/],
  ]);
});

test("external mode has no database and requires the operator's DATABASE_URL", () => {
  const compose = { services: { control: { environment: { DATABASE_URL: "postgresql://db" } }, "control-migrate": {}, edge: {} } };
  rejects(assertExternalCompose, compose, [
    [(d: Doc) => (d.services.postgres = {}), /must run control, control-migrate and edge/],
    [(d: Doc) => (d.services.control.environment.DATABASE_URL = ""), /external DATABASE_URL/],
  ]);
});

test("the development stack runs PostgreSQL 18", () => {
  const compose = { services: { control: {}, "control-migrate": {}, postgres: { image: "postgres:18" } } };
  rejects(assertDevelopmentCompose, compose, [
    [(d: Doc) => delete d.services["control-migrate"], /must declare control-migrate/],
    [(d: Doc) => (d.services.postgres.image = "postgres:latest"), /PostgreSQL 18/],
  ]);
});
