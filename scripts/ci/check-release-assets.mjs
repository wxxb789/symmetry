#!/usr/bin/env node
// Structural release-readiness checks: workflow triggers/permissions, the
// cross-platform artifact matrix, and production compose/runtime env parity.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { parse as parseYaml } from "yaml";

const repoRoot = fileURLToPath(new URL("../../", import.meta.url));
const failures = [];
function check(condition, message) {
  if (!condition) failures.push(message);
}

function read(path) {
  return readFileSync(resolve(repoRoot, path), "utf8");
}

function parse(path) {
  const document = parseYaml(read(path), { merge: true });
  check(document !== null && typeof document === "object", `${path} is not a YAML mapping`);
  return document;
}

function jobText(job) {
  return JSON.stringify(job ?? {});
}

const releaseText = read(".github/workflows/release.yml");
const release = parse(".github/workflows/release.yml");
const triggers = release.on;

check(triggers && typeof triggers === "object", "release.yml must declare on:");
check(
  Array.isArray(triggers?.push?.tags) && triggers.push.tags.includes("v*"),
  "release.yml must trigger on v* tags",
);
check(!triggers?.push?.branches, "release.yml must not trigger on branch pushes");
check(Object.hasOwn(triggers ?? {}, "workflow_dispatch"), "release.yml must allow a manual dry run");
check(release.permissions?.contents === "read", "release.yml top-level permissions must be contents: read");
check(
  Object.keys(release.permissions ?? {}).join() === "contents",
  "release.yml top-level permissions must grant nothing beyond contents",
);

const secretsUsed = [...releaseText.matchAll(/\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}/g)].map((match) => match[1]);
check(secretsUsed.length > 0, "release.yml must authenticate GHCR with the standard GitHub token");
check(
  secretsUsed.every((name) => name === "GITHUB_TOKEN"),
  `release.yml may only use GITHUB_TOKEN, found ${[...new Set(secretsUsed)].join(", ")}`,
);

const targets = new Set(
  (release.jobs?.binaries?.strategy?.matrix?.include ?? []).map((entry) => `${entry.goos}/${entry.goarch}`),
);
for (const target of ["linux/amd64", "darwin/arm64", "windows/amd64"]) {
  check(targets.has(target), `release.yml is missing the ${target} symmetryd target`);
}
for (const flag of ["-X main.version=", "-X main.commit=", "-X main.buildDate="]) {
  check(releaseText.includes(flag), `release.yml does not inject ${flag}`);
}

check(releaseText.includes("SHA256SUMS"), "release.yml does not produce SHA256SUMS");
check(releaseText.includes("sha256sum -c SHA256SUMS"), "release.yml does not verify SHA256SUMS before publishing");
check(
  releaseText.includes("ghcr.io/wxxb789/symmetry-control"),
  "release.yml does not publish the symmetry-control image to GHCR",
);
check(
  releaseText.includes("ghcr.io/wxxb789/symmetryd"),
  "release.yml does not publish the symmetryd image to GHCR",
);
check(release.jobs?.containers?.permissions?.packages === "write", "release.yml containers need packages: write");
check(release.jobs?.publish?.permissions?.contents === "write", "release.yml publish needs contents: write");

const releaseSteps = Object.entries(release.jobs ?? {}).flatMap(([jobID, job]) =>
  (Array.isArray(job?.steps) ? job.steps : []).map((step) => ({ jobID, step })),
);
const publishGate = String(release.jobs?.publish?.if ?? "");
check(
  publishGate.includes("event_name == 'push'") && publishGate.includes("ref_type == 'tag'"),
  "release.yml must publish GitHub Releases only from a tag push",
);
const imageBuilds = releaseSteps.filter(({ step }) => String(step.uses ?? "").startsWith("docker/build-push-action"));
check(imageBuilds.length === 2, `release.yml must build the control and daemon images, found ${imageBuilds.length}`);
for (const { jobID, step } of imageBuilds) {
  const push = String(step.with?.push ?? "");
  check(
    push.includes("event_name == 'push'") && push.includes("ref_type == 'tag'"),
    `release.yml ${jobID}/${step.name ?? "image"} must push images only from a tag push, found push: ${push}`,
  );
}
const runSteps = releaseSteps.filter(({ step }) => typeof step.run === "string");
check(runSteps.length > 0, "release.yml declares no run step");
for (const { jobID, step } of runSteps) {
  check(
    !step.run.includes("${{"),
    `release.yml ${jobID}/${step.name ?? "run"} interpolates a workflow expression into run:, pass it through env:`,
  );
}

const ci = parse(".github/workflows/ci.yml");
check(Array.isArray(ci.on?.pull_request) || typeof ci.on?.pull_request === "object", "ci.yml must run on pull_request");
check(
  Array.isArray(ci.on?.push?.branches) && ci.on.push.branches.includes("main"),
  "ci.yml must run on main pushes",
);
const containerJob = Object.values(ci.jobs ?? {}).find((job) => jobText(job).includes("docker/control.Dockerfile"));
check(Boolean(containerJob), "ci.yml must build docker/control.Dockerfile");
if (containerJob) {
  check(jobText(containerJob).includes("docker/daemon.Dockerfile"), "ci.yml must build docker/daemon.Dockerfile");
  check(
    jobText(containerJob).includes("scripts/ci/smoke-release.sh"),
    "ci.yml must run the full-stack release smoke",
  );
}

const envExample = read(".env.production.example");
const documented = new Map();
const envLine = /^\s*#?\s*(?:export\s+)?([A-Z][A-Z0-9_]*)\s*=\s*(.*)$/;
for (const line of envExample.split(/\r?\n/)) {
  const match = envLine.exec(line);
  if (!match) continue;
  documented.set(match[1], { value: match[2].replace(/^["']|["']$/g, ""), commented: /^\s*#/.test(line) });
}

const compose = parse("compose.production.yaml");
const composeVars = new Set();
function collectInterpolations(node) {
  if (typeof node === "string") {
    for (const match of node.matchAll(/\$\{([A-Za-z_][A-Za-z0-9_]*)/g)) composeVars.add(match[1]);
  } else if (Array.isArray(node)) {
    node.forEach(collectInterpolations);
  } else if (node && typeof node === "object") {
    Object.values(node).forEach(collectInterpolations);
  }
}
collectInterpolations(compose);

for (const name of composeVars) {
  check(documented.has(name), `.env.production.example is missing compose variable ${name}`);
}

const runtimeText = read("control/config/runtime.exs");
const runtimeVars = new Set();
for (const match of runtimeText.matchAll(/System\.(?:get_env|fetch_env!)\("([A-Z0-9_]+)"/g)) {
  runtimeVars.add(match[1]);
}
for (const match of runtimeText.matchAll(/"([A-Z][A-Z0-9_]+)"\s*\n?\s*\|>\s*System\.get_env/g)) {
  runtimeVars.add(match[1]);
}
check(runtimeVars.size >= 20, "runtime.exs environment extraction returned too few variables");

const imageManaged = new Set(["PHX_SERVER", "PORT", "SYMMETRY_CONTRACTS_DIR"]);
// Documented so operators know production refuses them, but never forwarded.
const documentedOnly = new Set(["SYMMETRY_DEV_AUTH_BYPASS", "SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN"]);
// Test-only: runtime.exs honors the flag only under MIX_ENV=test, so neither the
// production template nor compose may carry it.
const testOnly = new Set(["SYMMETRY_TEST_ALLOW_HTTP_WEBHOOK"]);
const controlEnvironment = compose.services?.control?.environment ?? {};
const forwards = (name) =>
  Object.hasOwn(controlEnvironment, name) && String(controlEnvironment[name]).includes(`\${${name}`);

for (const name of runtimeVars) {
  if (imageManaged.has(name) || name.startsWith("POSTGRES_")) continue;
  if (testOnly.has(name)) {
    check(!documented.has(name), `.env.production.example must not document the test-only variable ${name}`);
    check(!forwards(name), `compose.production.yaml must not forward the test-only variable ${name}`);
    continue;
  }
  check(documented.has(name), `.env.production.example does not document runtime variable ${name}`);
  if (documentedOnly.has(name)) {
    check(!forwards(name), `compose.production.yaml must not forward the development-only ${name}`);
    continue;
  }
  check(forwards(name), `compose.production.yaml control service does not forward ${name}`);
}

check(
  /allow_insecure_loopback:\s*config_env\(\) == :test\s+and\s+System\.get_env\("SYMMETRY_TEST_ALLOW_HTTP_WEBHOOK"\) == "1"/.test(
    runtimeText,
  ),
  "runtime.exs must honor SYMMETRY_TEST_ALLOW_HTTP_WEBHOOK only under MIX_ENV=test",
);

for (const name of documented.keys()) {
  check(
    composeVars.has(name) || runtimeVars.has(name),
    `.env.production.example documents ${name}, which neither compose.production.yaml nor runtime.exs reads`,
  );
}

const required = [
  "DATABASE_URL",
  "PHX_HOST",
  "SECRET_KEY_BASE",
  "SYMMETRY_PUBLIC_ORIGIN",
  "ENTRA_TENANT_ID",
  "ENTRA_CLIENT_ID",
  "SYMMETRY_CLOAK_PRIMARY_KEY_ID",
  "SYMMETRY_CLOAK_PRIMARY_KEY",
  "SYMMETRY_TLS_CERT_FILE",
  "SYMMETRY_TLS_KEY_FILE",
];
for (const name of required) {
  const entry = documented.get(name);
  check(entry && !entry.commented && entry.value.trim() !== "", `.env.production.example must set ${name}`);
}

const hostPath = /[A-Za-z]:\\|\/Users\/|\/home\/[A-Za-z0-9._-]+\//;
for (const [name, entry] of documented) {
  check(!hostPath.test(entry.value), `.env.production.example ${name} contains a host-specific path`);
}

check(
  documented.get("ENTRA_TENANT_ID")?.value === "00000000-0000-0000-0000-000000000000" &&
    documented.get("ENTRA_CLIENT_ID")?.value === "00000000-0000-0000-0000-000000000000",
  ".env.production.example Entra IDs must be placeholders",
);
check(
  (documented.get("SECRET_KEY_BASE")?.value ?? "").includes("change-me"),
  ".env.production.example SECRET_KEY_BASE must be a placeholder",
);
check(
  (documented.get("DATABASE_URL")?.value ?? "").includes("example."),
  ".env.production.example DATABASE_URL must use an example host",
);
const cloakKey = documented.get("SYMMETRY_CLOAK_PRIMARY_KEY")?.value ?? "";
check(
  Buffer.from(cloakKey, "base64").length === 32 && /^A{43}=$/.test(cloakKey),
  ".env.production.example SYMMETRY_CLOAK_PRIMARY_KEY must be the zero-key placeholder",
);

if (failures.length > 0) {
  console.error("release assets: FAIL");
  for (const failure of failures) console.error(`  - ${failure}`);
  process.exit(1);
}

console.log(
  `release assets: OK (${composeVars.size} compose vars, ${runtimeVars.size} runtime vars, ${targets.size} targets)`,
);
