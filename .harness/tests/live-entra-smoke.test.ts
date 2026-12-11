import assert from "node:assert/strict";
import test from "node:test";
import {
  parseArgs,
  parseEnvironmentFile,
  releaseTag,
  tagCommand,
  validateEnvironment,
  validateVersion,
} from "../../scripts/release/live-entra-smoke.ts";

const CLOAK_KEY = Buffer.from(Array.from({ length: 32 }, (_, index) => index + 1)).toString("base64");

function environment(overrides: Record<string, string> = {}): Map<string, string> {
  return new Map(
    Object.entries({
      DATABASE_URL: "postgresql://symmetry:secret@db.internal:5432/symmetry",
      PHX_HOST: "sym.example.com",
      SECRET_KEY_BASE: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      SYMMETRY_PUBLIC_ORIGIN: "https://sym.example.com:8443",
      ENTRA_TENANT_ID: "11111111-2222-4333-8444-555555555555",
      ENTRA_CLIENT_ID: "66666666-7777-4888-8999-aaaaaaaaaaaa",
      SYMMETRY_CLOAK_PRIMARY_KEY_ID: "release-2026-12",
      SYMMETRY_CLOAK_PRIMARY_KEY: CLOAK_KEY,
      SYMMETRY_TLS_CERT_FILE: "/etc/symmetry/tls/fullchain.pem",
      SYMMETRY_TLS_KEY_FILE: "/etc/symmetry/tls/privkey.pem",
      ...overrides,
    }),
  );
}

function problemKeys(values: ReadonlyMap<string, string>): string[] {
  return validateEnvironment(values).map((problem) => problem.key);
}

test("a valid production environment with a non-default HTTPS port is accepted", () => {
  assert.deepEqual(validateEnvironment(environment()), []);
});

test("PHX_HOST compares against the origin hostname, not host:port", () => {
  assert.deepEqual(problemKeys(environment({ PHX_HOST: "sym.example.com", SYMMETRY_PUBLIC_ORIGIN: "https://sym.example.com:9443" })), []);
  assert.deepEqual(problemKeys(environment({ PHX_HOST: "other.example.com" })), ["PHX_HOST"]);
});

test("the all-zero template Cloak key and wrong-length keys are rejected", () => {
  assert.deepEqual(problemKeys(environment({ SYMMETRY_CLOAK_PRIMARY_KEY: Buffer.alloc(32).toString("base64") })), [
    "SYMMETRY_CLOAK_PRIMARY_KEY",
  ]);
  assert.deepEqual(problemKeys(environment({ SYMMETRY_CLOAK_PRIMARY_KEY: Buffer.from("short").toString("base64") })), [
    "SYMMETRY_CLOAK_PRIMARY_KEY",
  ]);
  assert.deepEqual(problemKeys(environment({ SYMMETRY_CLOAK_PRIMARY_KEY: `${CLOAK_KEY.slice(0, -1)}!` })), [
    "SYMMETRY_CLOAK_PRIMARY_KEY",
  ]);
});

test("missing required production variables are reported", () => {
  const incomplete = new Map<string, string>([["PHX_HOST", "sym.example.com"]]);
  const keys = problemKeys(incomplete);
  for (const required of [
    "DATABASE_URL",
    "SECRET_KEY_BASE",
    "SYMMETRY_PUBLIC_ORIGIN",
    "ENTRA_TENANT_ID",
    "ENTRA_CLIENT_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY",
    "SYMMETRY_TLS_CERT_FILE",
    "SYMMETRY_TLS_KEY_FILE",
  ]) {
    assert.ok(keys.includes(required), `missing ${required} was not reported: ${keys.join(", ")}`);
  }
  assert.ok(!keys.includes("PHX_HOST"), "PHX_HOST was reported despite being present");
});

test("versions stay in the 0.x.y release line and the tag command is exact", () => {
  assert.equal(validateVersion("0.2.0"), "0.2.0");
  assert.equal(validateVersion("v0.2.1"), "0.2.1");
  assert.equal(releaseTag("0.2.0"), "v0.2.0");
  assert.throws(() => validateVersion("2.0.0"), /0\.x\.y/);
  assert.throws(() => validateVersion("v2.0.0-alpha.1"), /0\.x\.y/);
  assert.equal(tagCommand("0.2.0"), 'git tag -s v0.2.0 -m "Symmetry v0.2.0" && git push origin v0.2.0');
});

test("--dry-run --no-start parse without touching the network", () => {
  const parsed = parseArgs(["--dry-run", "--no-start", "--version", "v0.2.1"]);
  assert.equal(parsed.mode, "run");
  if (parsed.mode !== "run") return;
  assert.equal(parsed.options.version, "0.2.1");
  assert.equal(parsed.options.dryRun, true);
  assert.equal(parsed.options.start, false);
  assert.equal(parsed.options.enrollTimeoutSeconds, 900);
});

test("dotenv values keep later equals signs", () => {
  const values = parseEnvironmentFile("DATABASE_URL=postgresql://u:p@h:5432/db?sslmode=require\n# comment\n");
  assert.equal(values.get("DATABASE_URL"), "postgresql://u:p@h:5432/db?sslmode=require");
});
