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

function jobSteps(job) {
  return Array.isArray(job?.steps) ? job.steps : [];
}

function stepRuns(job) {
  return jobSteps(job)
    .map((step) => (typeof step.run === "string" ? step.run : ""))
    .join("\n");
}

function collectStrings(node, out = []) {
  if (typeof node === "string") {
    out.push(node);
  } else if (Array.isArray(node)) {
    for (const entry of node) collectStrings(entry, out);
  } else if (node && typeof node === "object") {
    for (const entry of Object.values(node)) collectStrings(entry, out);
  }
  return out;
}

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

const secretsUsed = [
  ...new Set(
    collectStrings(release).flatMap((value) =>
      [...value.matchAll(/\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}/g)].map((match) => match[1]),
    ),
  ),
];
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
const binariesRuns = stepRuns(release.jobs?.binaries);
for (const flag of ["-X main.version=", "-X main.commit=", "-X main.buildDate="]) {
  check(binariesRuns.includes(flag), `release.yml binaries job does not inject ${flag}`);
}

const publishRuns = stepRuns(release.jobs?.publish);
check(/sha256sum\s+symmetryd_\*\s*>\s+SHA256SUMS/.test(publishRuns), "release.yml does not produce SHA256SUMS");
check(/sha256sum\s+-c\s+SHA256SUMS/.test(publishRuns), "release.yml does not verify SHA256SUMS before publishing");
check(
  publishRuns.includes("--prerelease"),
  "release.yml must publish pre-release tags as GitHub pre-releases",
);
const publishSteps = jobSteps(release.jobs?.publish);
const releaseStep = publishSteps.find((step) => String(step.run ?? "").includes("gh release create"));
check(Boolean(releaseStep), "release.yml publish does not create a GitHub Release");
if (releaseStep) {
  const releaseRun = String(releaseStep.run);
  const releaseEnv = releaseStep.env ?? {};
  const checkoutStep = publishSteps.some((step) => String(step.uses ?? "").startsWith("actions/checkout"));
  check(
    String(releaseEnv.GH_REPO ?? "") === "${{ github.repository }}" ||
      checkoutStep ||
      releaseRun.includes("--repo"),
    "release.yml publish step must supply repository context (env GH_REPO: ${{ github.repository }}, a checkout step, or --repo) because gh release has no git remote in a download-only job",
  );
}
const archiveTargets = [...targets].map((target) => target.replace("/", "_"));
const archiveStep = jobSteps(release.jobs?.publish).find((step) =>
  archiveTargets.some((archive) => String(step.run ?? "").includes(archive)),
);
check(Boolean(archiveStep), "release.yml publish does not verify the target archives");
if (archiveStep) {
  const run = String(archiveStep.run);
  for (const archive of archiveTargets) {
    check(run.includes(archive), `release.yml publish archive check is missing ${archive}`);
  }
  check(
    run.includes("missing symmetryd archive"),
    "release.yml publish must fail when an expected symmetryd archive is missing",
  );
}
check(
  release.env?.CONTROL_IMAGE === "ghcr.io/wxxb789/symmetry-control",
  "release.yml does not publish the symmetry-control image to GHCR",
);
check(
  release.env?.DAEMON_IMAGE === "ghcr.io/wxxb789/symmetryd",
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
const builtDockerfiles = imageBuilds.map(({ step }) => String(step.with?.file ?? ""));
for (const { jobID, step } of imageBuilds) {
  const push = String(step.with?.push ?? "");
  check(
    push.includes("event_name == 'push'") && push.includes("ref_type == 'tag'"),
    `release.yml ${jobID}/${step.name ?? "image"} must push images only from a tag push, found push: ${push}`,
  );
}
for (const dockerfile of ["docker/control.Dockerfile", "docker/daemon.Dockerfile"]) {
  check(builtDockerfiles.includes(dockerfile), `release.yml does not build ${dockerfile}`);
}
const containersRuns = stepRuns(release.jobs?.containers);
for (const imageVar of ["CONTROL_IMAGE", "DAEMON_IMAGE"]) {
  check(
    containersRuns.includes(`\${${imageVar}}:\${version}`),
    `release.yml does not tag the ${imageVar} GHCR image with the release version`,
  );
  check(
    containersRuns.includes(`\${${imageVar}}:latest`),
    `release.yml does not tag the ${imageVar} GHCR image as :latest for stable releases`,
  );
}
const loginStep = jobSteps(release.jobs?.containers).find((step) =>
  String(step.uses ?? "").startsWith("docker/login-action"),
);
check(Boolean(loginStep), "release.yml containers must log in to GHCR");
const loginGate = String(loginStep?.if ?? "");
check(
  loginGate.includes("event_name == 'push'") && loginGate.includes("ref_type == 'tag'"),
  "release.yml GHCR login must run only for tag pushes",
);
const daemonBuild = imageBuilds.find(({ step }) => String(step.with?.file ?? "") === "docker/daemon.Dockerfile");
const daemonBuildArgs = String(daemonBuild?.step.with?.["build-args"] ?? "");
for (const arg of ["VERSION=", "COMMIT=", "BUILD_DATE="]) {
  check(daemonBuildArgs.includes(arg), `release.yml daemon image build is missing build-arg ${arg}`);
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
const containerJob = Object.values(ci.jobs ?? {}).find((job) => stepRuns(job).includes("docker/control.Dockerfile"));
check(Boolean(containerJob), "ci.yml must build docker/control.Dockerfile");
if (containerJob) {
  check(
    stepRuns(containerJob).includes("docker/daemon.Dockerfile"),
    "ci.yml must build docker/daemon.Dockerfile",
  );
  check(
    stepRuns(containerJob).includes("scripts/ci/smoke-release.sh"),
    "ci.yml must run the full-stack release smoke",
  );
  check(
    String(containerJob.env?.SYMMETRY_SMOKE_SKIP_BUILD ?? "") === "1" &&
      Boolean(containerJob.env?.SYMMETRY_CONTROL_IMAGE) &&
      Boolean(containerJob.env?.SYMMETRY_DAEMON_IMAGE),
    "ci.yml containers must smoke the images it built instead of rebuilding them inside the smoke",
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
const migrateEnvironment = compose.services?.["control-migrate"]?.environment ?? {};
const forwardsIn = (environment) => (name) =>
  Object.hasOwn(environment, name) && String(environment[name]).includes(`\${${name}`);
const controlForwards = forwardsIn(controlEnvironment);
const migrateForwards = forwardsIn(migrateEnvironment);

for (const name of runtimeVars) {
  if (imageManaged.has(name) || name.startsWith("POSTGRES_")) continue;
  if (testOnly.has(name)) {
    check(!documented.has(name), `.env.production.example must not document the test-only variable ${name}`);
    check(!controlForwards(name), `compose.production.yaml must not forward the test-only variable ${name}`);
    continue;
  }
  check(documented.has(name), `.env.production.example does not document runtime variable ${name}`);
  if (documentedOnly.has(name)) {
    check(!controlForwards(name), `compose.production.yaml must not forward the development-only ${name}`);
    continue;
  }
  check(controlForwards(name), `compose.production.yaml control service does not forward ${name}`);
  check(migrateForwards(name), `compose.production.yaml control-migrate service does not forward ${name}`);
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
