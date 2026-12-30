import { randomUUID } from "node:crypto";
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { tail } from "../lib/process.ts";
import { mintCertificateAuthority, mintServerCertificate } from "../lib/tls-certs.ts";
import type { Check, HarnessContext, ProcessResult } from "../lib/types.ts";

const PG_IMAGE = "postgres:18.6-alpine";
const PG_USER = "symmetry";
const PG_DATABASE = "symmetry_control";
const TRUSTED_HOST = "pg-tls.internal";
const MISMATCHED_HOST = "pg-tls.wrong";
const PLAIN_HOST = "pg-tls-plain.internal";
const CA_MOUNT = "/certs/ca.crt";
const TOKEN_MOUNT = "/db-token/token";

const MIGRATE = "SymmetryControl.Release.migrate()";
const TLS_PROBE = [
  "Application.load(:symmetry_control)",
  "Ecto.Migrator.with_repo(SymmetryControl.Repo, fn repo ->",
  '  %{rows: [[tls]]} = Ecto.Adapters.SQL.query!(repo, "select ssl from pg_stat_ssl where pid = pg_backend_pid()", [])',
  '  IO.puts("query_tls=" <> to_string(tls))',
  "end)",
].join("; ");

interface Fixture {
  context: HarnessContext;
  root: string;
  workDir: string;
  image: string;
  network: string;
  container: string;
  plainContainer: string;
  controlImage: string;
  password: string;
  trustedHost: string;
  mismatchedHost: string;
  trustedCaDir: string;
  untrustedCaDir: string;
  corruptCaPath: string;
  tokenDir: string;
}

interface ClientSpec {
  host: string;
  sslMode?: string;
  caFile?: string;
  urlSsl?: boolean;
  split?: boolean;
  password?: string;
  authProvider?: "token_file" | "http";
  caEnvPath?: string;
  tokenUrl?: string;
}

interface ClientOutcome {
  code: number | null;
  output: string;
}

function unique(name: string): string {
  return `symmetry-${name}-${randomUUID().slice(0, 8)}`;
}

async function docker(context: HarnessContext, args: readonly string[], timeoutMs = 120_000): Promise<ProcessResult> {
  return context.run("docker", args, { timeoutMs });
}

async function dockerOk(context: HarnessContext, args: readonly string[], label: string, timeoutMs = 120_000): Promise<ProcessResult> {
  const result = await docker(context, args, timeoutMs);
  if (result.code !== 0 || result.timedOut) {
    const output = tail(`${result.stdout}\n${result.stderr}`.trim(), 4000);
    throw new Error(`${label} failed (exit ${result.code})${output ? `\n${output}` : ""}`);
  }
  return result;
}

function migrationCount(root: string): number {
  const directory = path.join(root, "control", "priv", "repo", "migrations");
  const files = readdirSync(directory).filter((name) => /^\d+_.*\.exs$/.test(name));
  if (files.length === 0) throw new Error("control/priv/repo/migrations has no migration files");
  return files.length;
}

async function waitForPostgres(fixture: Fixture, container = fixture.container, expectSsl = true): Promise<void> {
  const deadline = Date.now() + 90_000;
  while (Date.now() < deadline) {
    const result = await docker(
      fixture.context,
      [
        "exec",
        "--env",
        `PGPASSWORD=${fixture.password}`,
        container,
        "psql",
        "-h",
        "127.0.0.1",
        "-U",
        PG_USER,
        "-d",
        PG_DATABASE,
        "-tAc",
        "show ssl",
      ],
      15_000,
    );
    if (result.code === 0) {
      const actual = result.stdout.trim();
      if (expectSsl && actual !== "on") throw new Error(`postgres:18 started without SSL (show ssl returned ${actual})`);
      if (!expectSsl && actual !== "off") throw new Error(`plaintext postgres:18 started with SSL (show ssl returned ${actual})`);
      return;
    }
    await Bun.sleep(500);
  }
  const logs = await docker(fixture.context, ["logs", container], 15_000);
  throw new Error(`postgres:18 did not become ready\n${tail(`${logs.stdout}\n${logs.stderr}`.trim(), 4000)}`);
}

async function startFixture(context: HarnessContext): Promise<Fixture> {
  const workDir = mkdtempSync(path.join(tmpdir(), "symmetry-pg18-tls-"));
  const certDir = path.join(workDir, "certs");
  mkdirSync(certDir, { recursive: true });

  // No fixture owns the directory yet, so a missing or failing openssl removes it here.
  const [trustedAuthority, untrustedAuthority] = await (async () => {
    const trusted = await mintCertificateAuthority(certDir, "trusted-ca");
    const untrusted = await mintCertificateAuthority(certDir, "untrusted-ca");
    await mintServerCertificate(certDir, "server", trusted, [TRUSTED_HOST]);
    return [trusted, untrusted] as const;
  })().catch((error: unknown) => {
    rmSync(workDir, { recursive: true, force: true });
    throw error;
  });
  const password = `pg18tls-${randomUUID()}`;

  const trustedCaDir = path.join(workDir, "trusted-ca");
  const untrustedCaDir = path.join(workDir, "untrusted-ca");
  const tokenDir = path.join(workDir, "token");
  mkdirSync(trustedCaDir, { recursive: true });
  mkdirSync(untrustedCaDir, { recursive: true });
  mkdirSync(tokenDir, { recursive: true });
  copyFileSync(trustedAuthority.cert, path.join(trustedCaDir, "ca.crt"));
  copyFileSync(untrustedAuthority.cert, path.join(untrustedCaDir, "ca.crt"));
  writeFileSync(path.join(trustedCaDir, "ca-corrupt.crt"), "-----BEGIN CERTIFICATE-----\nZHVtbXk=\n-----END CERTIFICATE-----\n");
  writeFileSync(path.join(tokenDir, "token"), `${password}\n`);
  for (const dir of [workDir, trustedCaDir, untrustedCaDir, tokenDir]) {
    chmodSync(dir, 0o755);
  }
  for (const file of [
    path.join(trustedCaDir, "ca.crt"),
    path.join(trustedCaDir, "ca-corrupt.crt"),
    path.join(untrustedCaDir, "ca.crt"),
    path.join(tokenDir, "token"),
  ]) {
    chmodSync(file, 0o644);
  }

  const image = unique("pg18-tls");
  const network = unique("pg18-tls-net");
  const container = unique("pg18-tls-db");
  const plainContainer = unique("pg18-tls-plain");
  const dockerfile = path.join(certDir, "Dockerfile");
  writeFileSync(
    dockerfile,
    [
      `FROM ${PG_IMAGE}`,
      "COPY trusted-ca.crt /certs/ca.crt",
      "COPY server.crt /certs/server.crt",
      "COPY server.key /certs/server.key",
      "RUN chown -R postgres:postgres /certs && chmod 600 /certs/server.key && chmod 644 /certs/ca.crt /certs/server.crt",
      "",
    ].join("\n"),
  );

  const fixture: Fixture = {
    context,
    root: context.root,
    workDir,
    image,
    network,
    container,
    plainContainer,
    controlImage: context.env.SYMMETRY_CONTROL_IMAGE ?? "symmetry-control:ci",
    password,
    trustedHost: TRUSTED_HOST,
    mismatchedHost: MISMATCHED_HOST,
    trustedCaDir,
    untrustedCaDir,
    corruptCaPath: "/certs/ca-corrupt.crt",
    tokenDir,
  };

  try {
    const inspect = await docker(context, ["image", "inspect", fixture.controlImage], 30_000);
    if (inspect.code !== 0) throw new Error(`control image ${fixture.controlImage} does not exist; run the containers image build first`);

    await dockerOk(context, ["network", "create", network], "docker network create", 30_000);
    await dockerOk(context, ["build", "--tag", image, certDir], "postgres TLS image build", 600_000);
    await dockerOk(
      context,
      [
        "run",
        "--detach",
        "--name",
        container,
        "--network",
        network,
        "--network-alias",
        TRUSTED_HOST,
        "--network-alias",
        MISMATCHED_HOST,
        "--env",
        `POSTGRES_USER=${PG_USER}`,
        "--env",
        `POSTGRES_PASSWORD=${password}`,
        "--env",
        `POSTGRES_DB=${PG_DATABASE}`,
        image,
        "postgres",
        "-c",
        "ssl=on",
        "-c",
        "ssl_cert_file=/certs/server.crt",
        "-c",
        "ssl_key_file=/certs/server.key",
        "-c",
        "ssl_ca_file=/certs/ca.crt",
      ],
      "postgres TLS container start",
      120_000,
    );
    await waitForPostgres(fixture);

    await dockerOk(
      context,
      [
        "run",
        "--detach",
        "--name",
        plainContainer,
        "--network",
        network,
        "--network-alias",
        PLAIN_HOST,
        "--env",
        `POSTGRES_USER=${PG_USER}`,
        "--env",
        `POSTGRES_PASSWORD=${password}`,
        "--env",
        `POSTGRES_DB=${PG_DATABASE}`,
        image,
        "postgres",
        "-c",
        "ssl=off",
      ],
      "plaintext postgres container start",
      120_000,
    );
    await waitForPostgres(fixture, plainContainer, false);
    return fixture;
  } catch (error) {
    await cleanup(fixture);
    throw error;
  }
}

async function cleanup(fixture: Fixture): Promise<void> {
  await docker(fixture.context, ["rm", "--force", "--volumes", fixture.container], 60_000).catch(() => undefined);
  await docker(fixture.context, ["rm", "--force", "--volumes", fixture.plainContainer], 60_000).catch(() => undefined);
  await docker(fixture.context, ["network", "rm", fixture.network], 60_000).catch(() => undefined);
  await docker(fixture.context, ["image", "rm", "--force", fixture.image], 120_000).catch(() => undefined);
  rmSync(fixture.workDir, { recursive: true, force: true });
}

function baseEnvironment(): Record<string, string> {
  return {
    PHX_HOST: "localhost",
    SECRET_KEY_BASE: "ci-pg18-tls-secret-key-base-0123456789abcdef0123456789abcdef",
    SYMMETRY_PUBLIC_ORIGIN: "https://symmetry.example.test",
    ENTRA_TENANT_ID: "11111111-1111-1111-1111-111111111111",
    ENTRA_CLIENT_ID: "22222222-2222-2222-2222-222222222222",
    SYMMETRY_CLOAK_PRIMARY_KEY_ID: "ci-pg18-tls",
    SYMMETRY_CLOAK_PRIMARY_KEY: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
  };
}

function connectionEnvironment(spec: ClientSpec, password: string): Record<string, string> {
  const environment = baseEnvironment();
  const urlMode = spec.urlSsl === true && spec.sslMode !== undefined;

  if (spec.split === true) {
    environment["PGHOST"] = spec.host;
    environment["PGPORT"] = "5432";
    environment["PGDATABASE"] = PG_DATABASE;
    environment["PGUSER"] = PG_USER;
    if (spec.password !== undefined || spec.authProvider === undefined) environment["PGPASSWORD"] = spec.password ?? password;
    if (spec.sslMode !== undefined) environment["PGSSLMODE"] = spec.sslMode;
    if (spec.caFile !== undefined) environment["PGSSLROOTCERT"] = spec.caEnvPath ?? CA_MOUNT;
  } else {
    const userinfo = spec.password !== undefined ? `${PG_USER}:${encodeURIComponent(spec.password)}` : PG_USER;
    let url = `postgresql://${userinfo}@${spec.host}:5432/${PG_DATABASE}`;
    if (urlMode) {
      const query = new URLSearchParams({ sslmode: spec.sslMode ?? "" });
      if (spec.caFile !== undefined) query.set("sslrootcert", spec.caEnvPath ?? CA_MOUNT);
      url += `?${query.toString()}`;
    }
    environment["DATABASE_URL"] = url;
    if (!urlMode && spec.sslMode !== undefined) environment["PGSSLMODE"] = spec.sslMode;
    if (!urlMode && spec.caFile !== undefined) environment["PGSSLROOTCERT"] = spec.caEnvPath ?? CA_MOUNT;
  }

  if (spec.authProvider === "token_file") {
    environment["SYMMETRY_DB_AUTH_PROVIDER"] = "token_file";
    environment["SYMMETRY_DB_TOKEN_FILE"] = TOKEN_MOUNT;
  } else if (spec.authProvider === "http") {
    environment["SYMMETRY_DB_AUTH_PROVIDER"] = "http";
    environment["SYMMETRY_DB_TOKEN_URL"] = spec.tokenUrl ?? "http://127.0.0.1:1/token";
  }

  return environment;
}

async function runClient(fixture: Fixture, spec: ClientSpec, expression: string, mounts: readonly string[] = []): Promise<ClientOutcome> {
  const environment = connectionEnvironment(spec, fixture.password);
  const args = ["run", "--rm", "--network", fixture.network];
  for (const mount of mounts) args.push("--volume", mount);
  for (const [name, value] of Object.entries(environment)) args.push("--env", `${name}=${value}`);
  args.push(fixture.controlImage, "eval", expression);

  const result = await docker(fixture.context, args, 120_000);
  return { code: result.code, output: `${result.stdout}\n${result.stderr}` };
}

function caMount(fixture: Fixture, trusted: boolean): string {
  const source = trusted ? fixture.trustedCaDir : fixture.untrustedCaDir;
  return `${source}:/certs:ro`;
}

function assertSuccess(label: string, outcome: ClientOutcome, expectedTls?: boolean): void {
  if (outcome.code !== 0) {
    throw new Error(`${label} failed (exit ${outcome.code})\n${tail(outcome.output.trim(), 4000)}`);
  }
  if (expectedTls !== undefined) {
    const want = `query_tls=${expectedTls}`;
    if (!outcome.output.includes(want)) {
      throw new Error(`${label} did not report ${want}\n${tail(outcome.output.trim(), 4000)}`);
    }
  }
}

function assertSecretFree(label: string, outcome: ClientOutcome, secrets: readonly string[]): void {
  for (const secret of secrets) {
    if (secret.length > 0 && outcome.output.includes(secret)) {
      throw new Error(`${label} leaked a credential in its diagnostics`);
    }
  }
}

function assertFailure(label: string, outcome: ClientOutcome): void {
  if (outcome.code === 0) throw new Error(`${label} unexpectedly succeeded`);
  if (outcome.output.trim() === "") throw new Error(`${label} failed without a diagnostic`);
}

function assertMatches(label: string, outcome: ClientOutcome, expected: RegExp): void {
  if (!expected.test(outcome.output)) {
    throw new Error(`${label} did not report ${String(expected)}\n${tail(outcome.output.trim(), 4000)}`);
  }
}

async function assertFailFast(fixture: Fixture, spec: ClientSpec, expected: RegExp, label: string): Promise<void> {
  const outcome = await runClient(fixture, spec, MIGRATE, spec.caFile === undefined ? [] : [caMount(fixture, true)]);
  assertFailure(label, outcome);
  assertMatches(label, outcome, expected);
  assertSecretFree(label, outcome, [fixture.password]);
}

async function verifyTlsModes(fixture: Fixture): Promise<void> {
  const trusted = [caMount(fixture, true)];

  assertSuccess(
    "PGSSLMODE=disable",
    await runClient(fixture, { host: fixture.trustedHost, sslMode: "disable", password: fixture.password }, TLS_PROBE),
    false,
  );
  assertSuccess(
    "PGSSLMODE=prefer",
    await runClient(fixture, { host: fixture.trustedHost, sslMode: "prefer", password: fixture.password }, TLS_PROBE),
    true,
  );
  assertSuccess(
    "PGSSLMODE=prefer plaintext fallback",
    await runClient(fixture, { host: PLAIN_HOST, sslMode: "prefer", password: fixture.password }, TLS_PROBE),
    false,
  );
  assertSuccess(
    "PGSSLMODE=require",
    await runClient(fixture, { host: fixture.trustedHost, sslMode: "require", password: fixture.password }, TLS_PROBE),
    true,
  );
  assertSuccess(
    "PGSSLMODE=verify-ca with a mismatched hostname",
    await runClient(
      fixture,
      { host: fixture.mismatchedHost, sslMode: "verify-ca", caFile: fixture.trustedCaDir, password: fixture.password },
      TLS_PROBE,
      trusted,
    ),
    true,
  );
  assertSuccess(
    "PGSSLMODE=verify-full with a matching hostname",
    await runClient(
      fixture,
      { host: fixture.trustedHost, sslMode: "verify-full", caFile: fixture.trustedCaDir, password: fixture.password },
      TLS_PROBE,
      trusted,
    ),
    true,
  );

  const mismatched = await runClient(
    fixture,
    { host: fixture.mismatchedHost, sslMode: "verify-full", caFile: fixture.trustedCaDir, password: fixture.password },
    TLS_PROBE,
    trusted,
  );
  assertFailure("PGSSLMODE=verify-full with a mismatched hostname", mismatched);
  assertMatches("verify-full hostname mismatch", mismatched, /hostname_check_failed|bad_certificate/i);
  assertSecretFree("verify-full hostname mismatch", mismatched, [fixture.password]);

  const untrustedVerifyCa = await runClient(
    fixture,
    { host: fixture.trustedHost, sslMode: "verify-ca", caFile: fixture.untrustedCaDir, password: fixture.password },
    TLS_PROBE,
    [caMount(fixture, false)],
  );
  assertFailure("PGSSLMODE=verify-ca with an untrusted CA", untrustedVerifyCa);
  assertMatches("verify-ca untrusted CA", untrustedVerifyCa, /unknown_ca|bad_certificate/i);
  assertSecretFree("verify-ca untrusted CA", untrustedVerifyCa, [fixture.password]);

  const untrustedVerifyFull = await runClient(
    fixture,
    { host: fixture.trustedHost, sslMode: "verify-full", caFile: fixture.untrustedCaDir, password: fixture.password },
    TLS_PROBE,
    [caMount(fixture, false)],
  );
  assertFailure("PGSSLMODE=verify-full with an untrusted CA", untrustedVerifyFull);
  assertMatches("verify-full untrusted CA", untrustedVerifyFull, /unknown_ca|bad_certificate/i);
  assertSecretFree("verify-full untrusted CA", untrustedVerifyFull, [fixture.password]);

  const urlParams = await runClient(
    fixture,
    {
      host: fixture.trustedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      urlSsl: true,
      password: fixture.password,
    },
    TLS_PROBE,
    trusted,
  );
  assertSuccess("DATABASE_URL sslmode and sslrootcert", urlParams, true);

  const split = await runClient(
    fixture,
    { host: fixture.trustedHost, sslMode: "verify-full", caFile: fixture.trustedCaDir, split: true, password: fixture.password },
    TLS_PROBE,
    trusted,
  );
  assertSuccess("split PG* configuration", split, true);
}

async function verifyFailFast(fixture: Fixture): Promise<void> {
  await assertFailFast(
    fixture,
    { host: fixture.trustedHost, sslMode: "bogus", password: fixture.password },
    /PGSSLMODE/,
    "invalid PGSSLMODE",
  );

  await assertFailFast(
    fixture,
    {
      host: fixture.trustedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      caEnvPath: "/certs/missing.pem",
      password: fixture.password,
    },
    /PGSSLROOTCERT/,
    "missing CA bundle",
  );

  await assertFailFast(
    fixture,
    {
      host: fixture.trustedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      caEnvPath: fixture.corruptCaPath,
      password: fixture.password,
    },
    /PGSSLROOTCERT.*X\.509/i,
    "corrupt CA bundle",
  );
}

async function verifyDynamicAuth(fixture: Fixture, migrations: number): Promise<void> {
  const mounts = [caMount(fixture, true), `${fixture.tokenDir}:/db-token:ro`];
  const outcome = await runClient(
    fixture,
    {
      host: fixture.trustedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      authProvider: "token_file",
    },
    MIGRATE,
    mounts,
  );
  assertSuccess("token_file migration over verify-full", outcome);

  const applied = await dockerOk(
    fixture.context,
    ["exec", fixture.container, "psql", "-U", PG_USER, "-d", PG_DATABASE, "-tAc", "select count(*) from schema_migrations"],
    "schema_migrations count",
  );
  const count = Number.parseInt(applied.stdout.trim(), 10);
  if (count !== migrations) {
    throw new Error(`Release.migrate() applied ${count} of ${migrations} migrations over verify-full TLS`);
  }
}

async function verifyRedactionAndProviderFailure(fixture: Fixture): Promise<void> {
  const redactionUrlPassword = `redact-${randomUUID()}`;
  const redaction = await runClient(
    fixture,
    {
      host: fixture.mismatchedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      password: redactionUrlPassword,
    },
    TLS_PROBE,
    [caMount(fixture, true)],
  );
  assertFailure("verify-full failure with a URL password", redaction);
  assertSecretFree("verify-full URL password redaction", redaction, [redactionUrlPassword]);

  const provider = await runClient(
    fixture,
    {
      host: fixture.trustedHost,
      sslMode: "verify-full",
      caFile: fixture.trustedCaDir,
      authProvider: "http",
      tokenUrl: "http://127.0.0.1:1/token",
    },
    TLS_PROBE,
    [caMount(fixture, true)],
  );
  assertFailure("unreachable token provider", provider);
  if (!/token endpoint request failed/.test(provider.output)) {
    throw new Error(`token provider failure did not surface an actionable diagnostic\n${tail(provider.output.trim(), 4000)}`);
  }
  assertSecretFree("token provider failure", provider, [fixture.password]);
}

const check: Check = {
  id: "containers.pg18-tls",
  title: "PostgreSQL 18 TLS modes, migrations and dynamic auth against an ephemeral TLS container",
  group: "containers",
  requires: "docker",
  async run(context) {
    const migrations = migrationCount(context.root);
    const fixture = await startFixture(context);
    try {
      await verifyTlsModes(fixture);
      await verifyFailFast(fixture);
      await verifyDynamicAuth(fixture, migrations);
      await verifyRedactionAndProviderFailure(fixture);
      return { status: "PASS", detail: `postgres:18 TLS: 5 modes and plaintext fallback, ${migrations} migrations over verify-full, token_file auth` };
    } finally {
      await cleanup(fixture);
    }
  },
};

const postgresTlsChecks: Check[] = [check];

export default postgresTlsChecks;
