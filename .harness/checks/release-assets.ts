import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { verifyWorkflowActionPins } from "../lib/ci-parity.ts";
import { at, isRecord, records, strings, text } from "../lib/shape.ts";
import type { Check } from "../lib/types.ts";

export interface ReleaseAuditResult {
  failures: string[];
  summary: string;
}

export function auditRelease(repoRoot: string): ReleaseAuditResult {
  const failures: string[] = [];
  const check = (condition: unknown, message: string): void => {
    if (!condition) failures.push(message);
  };

  const read = (relativePath: string): string => readFileSync(resolve(repoRoot, relativePath), "utf8");
  const parse = (relativePath: string): Record<string, unknown> => {
    const document: unknown = Bun.YAML.parse(read(relativePath));
    check(isRecord(document), `${relativePath} is not a YAML mapping`);
    return isRecord(document) ? document : {};
  };

  const jobSteps = (job: unknown): Array<Record<string, unknown>> => records(at(job, "steps"));
  const stepRuns = (job: unknown): string => jobSteps(job).map((step) => text(step.run)).join("\n");
  const collectStrings = (node: unknown, out: string[] = []): string[] => {
    if (typeof node === "string") {
      out.push(node);
    } else if (Array.isArray(node)) {
      for (const entry of node) collectStrings(entry, out);
    } else if (isRecord(node)) {
      for (const entry of Object.values(node)) collectStrings(entry, out);
    }
    return out;
  };

  const release = parse(".github/workflows/release.yml");
  failures.push(...verifyWorkflowActionPins("release.yml", release));
  const triggers = release.on;
  check(isRecord(triggers), "release.yml must declare on:");
  const triggerRecord = isRecord(triggers) ? triggers : {};
  const tagTriggers = at(triggerRecord, "push", "tags");
  check(Array.isArray(tagTriggers) && strings(tagTriggers).includes("v*"), "release.yml must trigger on v* tags");
  check(!at(triggerRecord, "push", "branches"), "release.yml must not trigger on branch pushes");
  check(Object.hasOwn(triggerRecord, "workflow_dispatch"), "release.yml must allow a manual dry run");
  check(at(release, "permissions", "contents") === "read", "release.yml top-level permissions must be contents: read");
  const permissions = at(release, "permissions");
  check(
    isRecord(permissions) && Object.keys(permissions).join() === "contents",
    "release.yml top-level permissions must grant nothing beyond contents",
  );

  const secretsUsed = [
    ...new Set(
      collectStrings(release).flatMap((value) =>
        [...value.matchAll(/\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}/g)]
          .map((match) => match[1])
          .filter((name): name is string => name !== undefined),
      ),
    ),
  ];
  check(secretsUsed.length > 0, "release.yml must authenticate GHCR with the standard GitHub token");
  check(
    secretsUsed.every((name) => name === "GITHUB_TOKEN"),
    `release.yml may only use GITHUB_TOKEN, found ${[...new Set(secretsUsed)].join(", ")}`,
  );

  const targets = new Set(
    records(at(release, "jobs", "binaries", "strategy", "matrix", "include")).map(
      (entry) => `${text(entry.goos)}/${text(entry.goarch)}`,
    ),
  );
  for (const target of ["linux/amd64", "darwin/arm64", "windows/amd64"]) {
    check(targets.has(target), `release.yml is missing the ${target} symmetryd target`);
  }
  const binariesRuns = stepRuns(at(release, "jobs", "binaries"));
  for (const flag of ["-X main.version=", "-X main.commit=", "-X main.buildDate="]) {
    check(binariesRuns.includes(flag), `release.yml binaries job does not inject ${flag}`);
  }

  const publishSteps = jobSteps(at(release, "jobs", "publish"));
  const publishRuns = publishSteps.map((step) => text(step.run)).join("\n");
  check(/sha256sum\s+symmetryd_\*\s*>\s+SHA256SUMS/.test(publishRuns), "release.yml does not produce SHA256SUMS");
  check(/sha256sum\s+-c\s+SHA256SUMS/.test(publishRuns), "release.yml does not verify SHA256SUMS before publishing");
  check(
    publishRuns.includes("--prerelease"),
    "release.yml must publish pre-release tags as GitHub pre-releases",
  );
  const releaseStep = publishSteps.find((step) => text(step.run).includes("gh release create"));
  check(releaseStep !== undefined, "release.yml publish does not create a GitHub Release");
  if (releaseStep) {
    const releaseRun = text(releaseStep.run);
    const releaseEnv = at(releaseStep, "env");
    const checkoutStep = publishSteps.some((step) => text(step.uses).startsWith("actions/checkout"));
    check(
      text(at(releaseEnv, "GH_REPO")) === "${{ github.repository }}" ||
        checkoutStep ||
        releaseRun.includes("--repo"),
      "release.yml publish step must supply repository context (env GH_REPO: ${{ github.repository }}, a checkout step, or --repo) because gh release has no git remote in a download-only job",
    );
  }
  const archiveTargets = [...targets].map((target) => target.replace("/", "_"));
  const archiveStep = publishSteps.find((step) =>
    archiveTargets.some((archive) => text(step.run).includes(archive)),
  );
  check(archiveStep !== undefined, "release.yml publish does not verify the target archives");
  if (archiveStep) {
    const run = text(archiveStep.run);
    for (const archive of archiveTargets) {
      check(run.includes(archive), `release.yml publish archive check is missing ${archive}`);
    }
    check(
      run.includes("missing symmetryd archive"),
      "release.yml publish must fail when an expected symmetryd archive is missing",
    );
  }
  check(
    at(release, "env", "CONTROL_IMAGE") === "ghcr.io/wxxb789/symmetry-control",
    "release.yml does not publish the symmetry-control image to GHCR",
  );
  check(
    at(release, "env", "DAEMON_IMAGE") === "ghcr.io/wxxb789/symmetryd",
    "release.yml does not publish the symmetryd image to GHCR",
  );
  check(at(release, "jobs", "containers", "permissions", "packages") === "write", "release.yml containers need packages: write");
  check(at(release, "jobs", "publish", "permissions", "contents") === "write", "release.yml publish needs contents: write");

  const releaseJobs = at(release, "jobs");
  const releaseSteps = (isRecord(releaseJobs) ? Object.entries(releaseJobs) : []).flatMap(([jobID, job]) =>
    jobSteps(job).map((step) => ({ jobID, step })),
  );
  const publishGate = text(at(release, "jobs", "publish", "if"));
  check(
    publishGate.includes("event_name == 'push'") && publishGate.includes("ref_type == 'tag'"),
    "release.yml must publish GitHub Releases only from a tag push",
  );
  const imageBuilds = releaseSteps.filter(({ step }) => text(step.uses).startsWith("docker/build-push-action"));
  check(imageBuilds.length === 2, `release.yml must build the control and daemon images, found ${imageBuilds.length}`);
  const builtDockerfiles = imageBuilds.map(({ step }) => text(at(step, "with", "file")));
  for (const { jobID, step } of imageBuilds) {
    const push = text(at(step, "with", "push"));
    check(
      push.includes("event_name == 'push'") && push.includes("ref_type == 'tag'"),
      `release.yml ${jobID}/${text(step.name) || "image"} must push images only from a tag push, found push: ${push}`,
    );
  }
  for (const dockerfile of ["docker/control.Dockerfile", "docker/daemon.Dockerfile"]) {
    check(builtDockerfiles.includes(dockerfile), `release.yml does not build ${dockerfile}`);
  }
  const containersRuns = stepRuns(at(release, "jobs", "containers"));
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
  const loginStep = jobSteps(at(release, "jobs", "containers")).find((step) =>
    text(step.uses).startsWith("docker/login-action"),
  );
  check(loginStep !== undefined, "release.yml containers must log in to GHCR");
  const loginGate = text(at(loginStep, "if"));
  check(
    loginGate.includes("event_name == 'push'") && loginGate.includes("ref_type == 'tag'"),
    "release.yml GHCR login must run only for tag pushes",
  );
  const daemonBuild = imageBuilds.find(({ step }) => text(at(step, "with", "file")) === "docker/daemon.Dockerfile");
  const daemonBuildArgs = text(at(daemonBuild?.step, "with", "build-args"));
  for (const arg of ["VERSION=", "COMMIT=", "BUILD_DATE="]) {
    check(daemonBuildArgs.includes(arg), `release.yml daemon image build is missing build-arg ${arg}`);
  }
  const runSteps = releaseSteps.filter(({ step }) => typeof step.run === "string");
  check(runSteps.length > 0, "release.yml declares no run step");
  for (const { jobID, step } of runSteps) {
    check(
      !text(step.run).includes("${{"),
      `release.yml ${jobID}/${text(step.name) || "run"} interpolates a workflow expression into run:, pass it through env:`,
    );
  }

  const ci = parse(".github/workflows/ci.yml");
  const ciTriggers = at(ci, "on");
  const pullRequest = at(ciTriggers, "pull_request");
  check(pullRequest === null || Array.isArray(pullRequest) || isRecord(pullRequest), "ci.yml must run on pull_request");
  const pushBranches = at(ciTriggers, "push", "branches");
  check(Array.isArray(pushBranches) && strings(pushBranches).includes("main"), "ci.yml must run on main pushes");
  const ciJobs = at(ci, "jobs");
  const containerJob = (isRecord(ciJobs) ? Object.values(ciJobs) : []).find((job) =>
    stepRuns(job).includes("bun run .harness/check.ts --group containers"),
  );
  check(containerJob !== undefined, "ci.yml must route the container builds and release smoke through --group containers");
  if (containerJob) {
    check(
      stepRuns(containerJob).includes(".harness/check.ts"),
      "ci.yml containers job must invoke the .harness/check.ts entrypoint",
    );
    check(
      text(at(containerJob, "env", "SYMMETRY_SMOKE_SKIP_BUILD")) === "1" &&
        Boolean(at(containerJob, "env", "SYMMETRY_CONTROL_IMAGE")) &&
        Boolean(at(containerJob, "env", "SYMMETRY_DAEMON_IMAGE")),
      "ci.yml containers must smoke the images it built instead of rebuilding them inside the smoke",
    );
  }

  const envExample = read(".env.production.example");
  const documented = new Map<string, { value: string; commented: boolean }>();
  const envLine = /^\s*#?\s*(?:export\s+)?([A-Z][A-Z0-9_]*)\s*=\s*(.*)$/;
  for (const line of envExample.split(/\r?\n/)) {
    const match = envLine.exec(line);
    if (!match) continue;
    const name = match[1];
    if (name === undefined) continue;
    documented.set(name, { value: (match[2] ?? "").replace(/^["']|["']$/g, ""), commented: /^\s*#/.test(line) });
  }

  const compose = parse("compose.production.yaml");
  const composeVars = new Set<string>();
  const collectInterpolations = (node: unknown): void => {
    if (typeof node === "string") {
      for (const match of node.matchAll(/\$\{([A-Za-z_][A-Za-z0-9_]*)/g)) {
        const name = match[1];
        if (name !== undefined) composeVars.add(name);
      }
    } else if (Array.isArray(node)) {
      node.forEach(collectInterpolations);
    } else if (isRecord(node)) {
      Object.values(node).forEach(collectInterpolations);
    }
  };
  collectInterpolations(compose);

  for (const name of composeVars) {
    check(documented.has(name), `.env.production.example is missing compose variable ${name}`);
  }

  const runtimeText = read("control/config/runtime.exs");
  const runtimeVars = new Set<string>();
  for (const match of runtimeText.matchAll(/System\.(?:get_env|fetch_env!)\("([A-Z0-9_]+)"/g)) {
    const name = match[1];
    if (name !== undefined) runtimeVars.add(name);
  }
  for (const match of runtimeText.matchAll(/"([A-Z][A-Z0-9_]+)"\s*\n?\s*\|>\s*System\.get_env/g)) {
    const name = match[1];
    if (name !== undefined) runtimeVars.add(name);
  }
  check(runtimeVars.size >= 20, "runtime.exs environment extraction returned too few variables");

  const imageManaged: Record<string, true> = { PHX_SERVER: true, PORT: true, SYMMETRY_CONTRACTS_DIR: true };
  // Documented so operators know production refuses them, but never forwarded.
  const documentedOnly: Record<string, true> = { SYMMETRY_DEV_AUTH_BYPASS: true, SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN: true };
  // Test-only: runtime.exs honors the flag only under MIX_ENV=test, so neither the
  // production template nor compose may carry it.
  const testOnly: Record<string, true> = { SYMMETRY_TEST_ALLOW_HTTP_WEBHOOK: true };
  const controlEnvironment = at(compose, "services", "control", "environment");
  const migrateEnvironment = at(compose, "services", "control-migrate", "environment");
  const forwardsIn = (environment: unknown) => (name: string): boolean =>
    isRecord(environment) && Object.hasOwn(environment, name) && text(environment[name]).includes(`\${${name}`);
  const controlForwards = forwardsIn(controlEnvironment);
  const migrateForwards = forwardsIn(migrateEnvironment);

  for (const name of runtimeVars) {
    if (Object.hasOwn(imageManaged, name) || name.startsWith("POSTGRES_")) continue;
    if (Object.hasOwn(testOnly, name)) {
      check(!documented.has(name), `.env.production.example must not document the test-only variable ${name}`);
      check(!controlForwards(name), `compose.production.yaml must not forward the test-only variable ${name}`);
      continue;
    }
    check(documented.has(name), `.env.production.example does not document runtime variable ${name}`);
    if (Object.hasOwn(documentedOnly, name)) {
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
    "PGSSLMODE",
    "SYMMETRY_DB_AUTH_PROVIDER",
  ];
  for (const name of required) {
    const entry = documented.get(name);
    check(entry !== undefined && !entry.commented && entry.value.trim() !== "", `.env.production.example must set ${name}`);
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

  return {
    failures,
    summary: `release assets: OK (${composeVars.size} compose vars, ${runtimeVars.size} runtime vars, ${targets.size} targets)`,
  };
}

const checks: Check[] = [
  {
    id: "release.assets",
    title: "release workflows, artifact matrix and production env parity",
    group: "release",
    run(context) {
      const { failures, summary } = auditRelease(context.root);
      if (failures.length > 0) throw new Error(failures.join("\n"));
      return { status: "PASS", detail: summary };
    },
  },
];

export default checks;
