import { readFileSync, readdirSync } from "node:fs";
import { resolve } from "node:path";
import { verifyParsedReleaseFormalGate, verifyWorkflowActionPins } from "../lib/ci-parity.ts";
import { at, isRecord, records, strings, text } from "../lib/shape.ts";
import type { Check } from "../lib/types.ts";
import { assertCspPinsFrontend, TRAEFIK_IMAGE, TLS_MODES } from "./traefik-gateway.ts";

export interface ReleaseAuditResult {
  failures: string[];
  summary: string;
}

export interface RuntimeToolchainInput {
  dockerfiles: Record<string, string>;
  mixExs: string;
  goMod: string;
}

const RUNTIME_FORBIDDEN = /\b(?:quint|jvm|java|javac|jdk|jre|temurin|openjdk|apalache|tla2tools|tlc)\b|\.jar\b/i;

interface DockerStage {
  name: string;
  from: string;
  index: number;
  lines: string[];
}

function expandDockerArgs(value: string, args: ReadonlyMap<string, string>): string {
  return value.replace(
    /\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)/g,
    (match, braced: string | undefined, bare: string | undefined) => {
      const name = braced ?? bare ?? "";
      return args.has(name) ? args.get(name) ?? match : match;
    },
  );
}

function dockerfileStages(dockerfile: string): DockerStage[] {
  const args = new Map<string, string>();
  const stages: DockerStage[] = [];
  let current: DockerStage | null = null;
  for (const line of dockerfile.split(/\r?\n/)) {
    const from = /^\s*FROM\s+(.+)$/i.exec(line);
    if (from) {
      if (current) stages.push(current);
      const expanded = expandDockerArgs(from[1] ?? "", args);
      const alias = /\bAS\s+([A-Za-z0-9_.-]+)\s*$/i.exec(expanded);
      const tokens = expanded.trim().split(/\s+/);
      let image = "";
      for (const token of tokens) {
        if (token.startsWith("--")) continue;
        if (/^AS$/i.test(token)) break;
        image = token;
        break;
      }
      current = {
        name: alias?.[1] ?? `stage-${String(stages.length)}`,
        from: image,
        index: stages.length,
        lines: [expanded],
      };
    } else if (current) {
      current.lines.push(line);
    } else {
      const arg = /^\s*ARG\s+([A-Za-z_][A-Za-z0-9_]*)(?:=(.*))?\s*$/i.exec(line);
      if (!arg) continue;
      const name = arg[1] ?? "";
      const rawDefault = (arg[2] ?? "").trim().replace(/^"(.*)"$/, "$1").replace(/^'(.*)'$/, "$1");
      if (rawDefault.length > 0) args.set(name, expandDockerArgs(rawDefault, args));
      else if (!args.has(name)) args.set(name, "");
    }
  }
  if (current) stages.push(current);
  return stages;
}

function inheritedStages(stages: readonly DockerStage[], runtime: DockerStage): DockerStage[] {
  const byName = new Map(stages.map((stage) => [stage.name.toLowerCase(), stage]));
  const chain: DockerStage[] = [];
  const seen = new Set<number>();
  const visit = (stage: DockerStage): void => {
    if (seen.has(stage.index)) return;
    seen.add(stage.index);
    chain.push(stage);
    const parent = byName.get(stage.from.toLowerCase());
    if (parent && parent.index < stage.index) visit(parent);
  };
  visit(runtime);
  return chain;
}

function logicalInstructionLines(lines: readonly string[]): string[] {
  const out: string[] = [];
  let buffer = "";
  for (const raw of lines) {
    const trimmed = raw.trim();
    if (trimmed === "" || trimmed.startsWith("#")) continue;
    if (trimmed.endsWith("\\")) {
      buffer += `${trimmed.slice(0, -1).trim()} `;
      continue;
    }
    out.push(`${buffer}${trimmed}`);
    buffer = "";
  }
  if (buffer.trim().length > 0) out.push(buffer.trim());
  return out;
}

function copyFromSources(stage: DockerStage): string[] {
  const sources: string[] = [];
  for (const line of logicalInstructionLines(stage.lines)) {
    const copy = /^COPY\s+(.*)$/i.exec(line);
    if (!copy || copy[1] === undefined) continue;
    for (const token of copy[1].trim().split(/\s+/)) {
      if (!token.startsWith("--")) break;
      if (!token.startsWith("--from=")) continue;
      const source = token.slice("--from=".length).replace(/^["']|["']$/g, "");
      if (source.length > 0) sources.push(source);
    }
  }
  return sources;
}

function resolveCopySourceStage(
  stages: readonly DockerStage[],
  byName: ReadonlyMap<string, DockerStage>,
  current: DockerStage,
  source: string,
): DockerStage | undefined {
  const numeric = /^\d+$/.test(source) ? stages[Number(source)] : undefined;
  if (numeric && numeric.index < current.index) return numeric;
  const named = byName.get(source.toLowerCase());
  if (named && named.index < current.index) return named;
  return undefined;
}

function runtimeDependencyStages(stages: readonly DockerStage[], runtime: DockerStage): DockerStage[] {
  const byName = new Map(stages.map((stage) => [stage.name.toLowerCase(), stage]));
  const seen = new Set<number>();
  const ordered: DockerStage[] = [];
  const queue: DockerStage[] = [];
  const enqueue = (stage: DockerStage): void => {
    if (seen.has(stage.index)) return;
    seen.add(stage.index);
    ordered.push(stage);
    queue.push(stage);
  };
  enqueue(runtime);
  while (queue.length > 0) {
    const current = queue.shift();
    if (!current) continue;
    for (const inherited of inheritedStages(stages, current)) enqueue(inherited);
    for (const source of copyFromSources(current)) {
      const resolved = resolveCopySourceStage(stages, byName, current, source);
      if (resolved) enqueue(resolved);
    }
  }
  return ordered;
}

export function auditRuntimeToolchain({ dockerfiles, mixExs, goMod }: RuntimeToolchainInput): string[] {
  const failures: string[] = [];
  for (const [file, dockerfile] of Object.entries(dockerfiles).sort(([a], [b]) => a.localeCompare(b))) {
    const stages = dockerfileStages(dockerfile);
    stages.forEach((stage, index) => {
      const runtime = index === stages.length - 1 || /^runtime$/i.test(stage.name);
      if (!runtime) return;
      const chainText = runtimeDependencyStages(stages, stage)
        .map((entry) => entry.lines.join("\n"))
        .join("\n");
      const match = RUNTIME_FORBIDDEN.exec(chainText);
      if (match) failures.push(`${file} runtime stage ${stage.name} depends on ${match[0]}`);
    });
  }
  const mixMatch = RUNTIME_FORBIDDEN.exec(mixExs);
  if (mixMatch) failures.push(`control/mix.exs declares ${mixMatch[0]}`);
  const goMatch = RUNTIME_FORBIDDEN.exec(goMod);
  if (goMatch) failures.push(`daemon/go.mod declares ${goMatch[0]}`);
  return failures;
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
  failures.push(...verifyParsedReleaseFormalGate(release));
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
  check(
    at(release, "env", "SOLO_IMAGE") === "ghcr.io/wxxb789/symmetry-solo",
    "release.yml does not publish the symmetry-solo image to GHCR",
  );
  check(at(release, "jobs", "containers", "permissions", "packages") === "write", "release.yml containers need packages: write");
  check(at(release, "jobs", "publish", "permissions", "contents") === "write", "release.yml publish needs contents: write");

  const needsOf = (job: string): string[] => strings(at(release, "jobs", job, "needs"));
  const preflightRuns = stepRuns(at(release, "jobs", "preflight"));
  check(
    preflightRuns.includes("control/mix.exs") && preflightRuns.includes("GITHUB_REF_NAME"),
    "release.yml preflight must check the tag against the control/mix.exs version",
  );
  check(
    preflightRuns.includes("actions/workflows/ci.yml/runs?head_sha=${GITHUB_SHA}"),
    "release.yml preflight must require a successful ci run on the tagged commit",
  );
  check(
    at(release, "jobs", "preflight", "permissions", "actions") === "read",
    "release.yml preflight needs actions: read to query ci runs",
  );
  for (const job of ["containers", "publish"]) {
    check(needsOf(job).includes("preflight"), `release.yml ${job} must wait for the preflight gate`);
  }
  check(at(release, "jobs", "preflight", "if") === undefined, "release.yml preflight job must not be skippable");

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
  check(
    imageBuilds.length === 3,
    `release.yml must build the control, daemon and solo images, found ${imageBuilds.length}`,
  );
  const builtDockerfiles = imageBuilds.map(({ step }) => text(at(step, "with", "file")));
  for (const { jobID, step } of imageBuilds) {
    const withBlock = at(step, "with");
    const withEntries = isRecord(withBlock) ? Object.entries(withBlock) : [];
    const ciGet = (key: string): unknown => withEntries.find(([k]) => k.toLowerCase() === key)?.[1];
    const rawPush = ciGet("push");
    const pushDisabled = rawPush === false || text(rawPush).trim().toLowerCase() === "false";
    const rawLoad = ciGet("load");
    const loadEnabled = rawLoad === true || text(rawLoad).trim().toLowerCase() === "true";
    const hasExplicitOutputs = withEntries.some(
      ([k, v]) => k.toLowerCase() === "outputs" && v !== undefined && v !== null && String(v).trim() !== "",
    );
    check(
      jobID === "containers" && pushDisabled && loadEnabled && !hasExplicitOutputs,
      `release.yml ${jobID}/${text(step.name) || "image"} must build locally in containers (load: true, push: false, no explicit outputs) before layer scanning`,
    );
  }
  for (const { jobID, step } of releaseSteps) {
    if (jobID !== "containers" && /\bdocker\s+(?:image\s+)?push\b/.test(text(step.run))) {
      check(false, `release.yml ${jobID} must not run docker push outside the scanned containers job`);
    }
  }
  const containerSteps = jobSteps(at(release, "jobs", "containers"));
  const expectedScanCmd =
    'bun run .harness/scan-image.ts --images "${CONTROL_IMAGE}:${VERSION}" "${DAEMON_IMAGE}:${VERSION}" "${SOLO_IMAGE}:${VERSION}"';
  const scanStepIndex = containerSteps.findIndex((step) => text(step.run).trim() === expectedScanCmd);
  const pushSteps = containerSteps
    .map((step, index) => ({ step, index }))
    .filter(({ step }) => /\bdocker\s+(?:image\s+)?push\b/.test(text(step.run)));
  check(
    scanStepIndex >= 0,
    `release.yml containers job must have a direct single-command scan step: ${expectedScanCmd}`,
  );
  if (scanStepIndex >= 0) {
    const scanStep = containerSteps[scanStepIndex];
    check(at(scanStep, "if") === undefined, "release.yml layer scan step must run unconditionally (no if:)");
    check(at(scanStep, "continue-on-error") === undefined, "release.yml layer scan step must not set continue-on-error");
    const scanEnv = at(scanStep, "env");
    const scanEnvKeys = isRecord(scanEnv) ? Object.keys(scanEnv).sort() : [];
    check(
      scanEnvKeys.length === 1 &&
        scanEnvKeys[0] === "VERSION" &&
        text(at(scanStep, "env", "VERSION")).trim() === "${{ steps.version.outputs.version }}",
      `release.yml layer scan step env must bind only VERSION to steps.version.outputs.version, found ${JSON.stringify(scanEnvKeys)}`,
    );
  }
  check(pushSteps.length === 1, `release.yml containers job must have one verified image push step, found ${pushSteps.length}`);
  const pushStepIndex = pushSteps[0]?.index ?? -1;
  check(
    pushStepIndex > scanStepIndex,
    "release.yml containers job must push release images only after scanning their layers",
  );
  if (pushStepIndex >= 0) {
    const pushStep = containerSteps[pushStepIndex];
    const pushGate = text(at(pushStep, "if"));
    check(
      pushGate.trim() === "github.event_name == 'push' && github.ref_type == 'tag'",
      `release.yml image push step must run only from a tag push, found if: ${pushGate}`,
    );
    check(
      !/\b(?:always|failure|cancelled|success)\s*\(/i.test(pushGate),
      `release.yml image push step must not override implicit success() via status function in if: ${pushGate}`,
    );
    const pushEnv = at(pushStep, "env");
    const pushEnvKeys = isRecord(pushEnv) ? Object.keys(pushEnv).sort() : [];
    check(
      pushEnvKeys.length === 2 &&
        pushEnvKeys[0] === "LATEST" &&
        pushEnvKeys[1] === "VERSION" &&
        text(at(pushStep, "env", "VERSION")).trim() === "${{ steps.version.outputs.version }}" &&
        text(at(pushStep, "env", "LATEST")).trim() === "${{ steps.version.outputs.latest }}",
      `release.yml image push step env must bind only LATEST and VERSION to steps.version.outputs, found ${JSON.stringify(pushEnvKeys)}`,
    );
    const pushRun = text(pushStep?.run);
    for (const imageVar of ["CONTROL_IMAGE", "DAEMON_IMAGE", "SOLO_IMAGE"]) {
      check(pushRun.includes(imageVar), `release.yml image push step must reference ${imageVar}`);
    }
    check(
      pushRun.includes('docker push "${image}:${VERSION}"'),
      "release.yml image push step must push the scanned ${image}:${VERSION} tag",
    );
  }
  for (const dockerfile of ["docker/control.Dockerfile", "docker/daemon.Dockerfile", "docker/solo.Dockerfile"]) {
    check(builtDockerfiles.includes(dockerfile), `release.yml does not build ${dockerfile}`);
  }
  const imageTagOutputs: Record<string, string> = {
    "docker/control.Dockerfile": "control_tags",
    "docker/daemon.Dockerfile": "daemon_tags",
    "docker/solo.Dockerfile": "solo_tags",
  };
  for (const [dockerfile, output] of Object.entries(imageTagOutputs)) {
    const build = imageBuilds.find(({ step }) => text(at(step, "with", "file")) === dockerfile);
    check(build !== undefined, `release.yml does not build ${dockerfile}`);
    const tags = text(at(build?.step, "with", "tags"));
    check(
      tags.includes(`\${{ steps.version.outputs.${output} }}`),
      `release.yml ${dockerfile} build must tag from steps.version.outputs.${output}, found ${JSON.stringify(tags)}`,
    );
    for (const other of Object.values(imageTagOutputs)) {
      if (other === output) continue;
      check(
        !tags.includes(`steps.version.outputs.${other}`),
        `release.yml ${dockerfile} build must not read ${other} from another image`,
      );
    }
  }
  const containersRuns = stepRuns(at(release, "jobs", "containers"));
  for (const imageVar of ["CONTROL_IMAGE", "DAEMON_IMAGE", "SOLO_IMAGE"]) {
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

  const envLine = /^\s*#?\s*(?:export\s+)?([A-Z][A-Z0-9_]*)\s*=\s*(.*)$/;
  const parseEnvExample = (relativePath: string): Map<string, { value: string; commented: boolean }> => {
    const entries = new Map<string, { value: string; commented: boolean }>();
    for (const line of read(relativePath).split(/\r?\n/)) {
      const match = envLine.exec(line);
      if (!match) continue;
      const name = match[1];
      if (name === undefined) continue;
      entries.set(name, { value: (match[2] ?? "").replace(/^["']|["']$/g, ""), commented: /^\s*#/.test(line) });
    }
    return entries;
  };
  const documented = parseEnvExample(".env.production.example");

  const compose = parse("compose.production.yaml");
  const bundledCompose = parse("compose.bundled.yaml");
  const byoProxyCompose = parse("compose.byo-proxy.yaml");
  const soloCompose = parse("compose.solo.yaml");
  const composeVars = new Set<string>();
  const soloVars = new Set<string>();
  const collectInterpolations = (node: unknown, into: Set<string>): void => {
    if (typeof node === "string") {
      for (const match of node.matchAll(/(?<!\$)\$\{([A-Za-z_][A-Za-z0-9_]*)/g)) {
        const name = match[1];
        if (name !== undefined) into.add(name);
      }
    } else if (Array.isArray(node)) {
      node.forEach((entry) => collectInterpolations(entry, into));
    } else if (isRecord(node)) {
      Object.values(node).forEach((entry) => collectInterpolations(entry, into));
    }
  };
  collectInterpolations(compose, composeVars);
  collectInterpolations(bundledCompose, composeVars);
  collectInterpolations(byoProxyCompose, composeVars);
  collectInterpolations(soloCompose, soloVars);

  // The Traefik edge serves the Content-Security-Policy, so its inline-script hash must be the
  // frontend bundle's hash. Assert it here so the release audit fails on any silent drift.
  const edgePolicy = parse("docker/traefik/dynamic/policy.yaml");
  const edgeCsp = text(at(edgePolicy, "http", "middlewares", "symmetry-headers", "headers", "contentSecurityPolicy"));
  check(edgeCsp !== "", "docker/traefik/dynamic/policy.yaml must set the Content-Security-Policy header");
  try {
    assertCspPinsFrontend(read("frontend/index.html"), edgeCsp);
  } catch (error) {
    check(false, error instanceof Error ? error.message : String(error));
  }
  for (const mode of TLS_MODES) {
    check(
      isRecord(at(compose, "configs", `static-${mode}`)),
      `compose.production.yaml is missing static-${mode} config`,
    );
    check(isRecord(at(compose, "configs", mode)), `compose.production.yaml is missing ${mode} TLS store config`);
  }
  check(
    text(at(compose, "services", "edge", "image")) === TRAEFIK_IMAGE,
    `compose.production.yaml must run the pinned ${TRAEFIK_IMAGE} edge image`,
  );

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
    "PGSSLMODE",
    "SYMMETRY_DB_AUTH_PROVIDER",
  ];
  for (const name of required) {
    const entry = documented.get(name);
    check(entry !== undefined && !entry.commented && entry.value.trim() !== "", `.env.production.example must set ${name}`);
  }
  check(
    TLS_MODES.some((mode) => mode === documented.get("SYMMETRY_TLS_MODE")?.value),
    `.env.production.example SYMMETRY_TLS_MODE must be one of ${TLS_MODES.join(", ")}`,
  );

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

  const soloDocumented = parseEnvExample(".env.solo.example");
  for (const name of soloVars) {
    check(soloDocumented.has(name), `.env.solo.example is missing compose variable ${name}`);
  }
  for (const name of soloDocumented.keys()) {
    check(soloVars.has(name), `.env.solo.example documents ${name}, which compose.solo.yaml does not read`);
  }
  const soloEnvironment = at(soloCompose, "services", "control", "environment");
  const soloForwards = forwardsIn(soloEnvironment);
  const databaseOwned = /^(?:DATABASE_URL|PG(?:HOST|PORT|DATABASE|USER|PASSWORD|SSLMODE|SSLROOTCERT)|SYMMETRY_DB_.*|AWS_[A-Z0-9_]+)$/;
  for (const name of runtimeVars) {
    if (Object.hasOwn(imageManaged, name) || name.startsWith("POSTGRES_")) continue;
    if (databaseOwned.test(name)) {
      check(
        !isRecord(soloEnvironment) || !Object.hasOwn(soloEnvironment, name),
        `compose.solo.yaml must not forward ${name}; the solo supervisor owns the bundled database`,
      );
      continue;
    }
    if (name === "SYMMETRY_DEV_AUTH_BYPASS") {
      check(!soloForwards(name), "compose.solo.yaml must not forward the development-only SYMMETRY_DEV_AUTH_BYPASS");
      continue;
    }
    if (Object.hasOwn(testOnly, name)) {
      check(!soloForwards(name), `compose.solo.yaml must not forward the test-only variable ${name}`);
      continue;
    }
    check(soloForwards(name), `compose.solo.yaml control service does not forward ${name}`);
  }
  for (const name of [
    "SYMMETRY_SOLO_IMAGE",
    "PHX_HOST",
    "SECRET_KEY_BASE",
    "SYMMETRY_PUBLIC_ORIGIN",
    "ENTRA_TENANT_ID",
    "ENTRA_CLIENT_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY",
  ]) {
    const entry = soloDocumented.get(name);
    check(entry !== undefined && !entry.commented && entry.value.trim() !== "", `.env.solo.example must set ${name}`);
  }
  for (const [name, entry] of soloDocumented) {
    check(!hostPath.test(entry.value), `.env.solo.example ${name} contains a host-specific path`);
  }
  check(
    soloDocumented.get("ENTRA_TENANT_ID")?.value === "00000000-0000-0000-0000-000000000000" &&
      soloDocumented.get("ENTRA_CLIENT_ID")?.value === "00000000-0000-0000-0000-000000000000",
    ".env.solo.example Entra IDs must be placeholders",
  );
  check(
    (soloDocumented.get("SECRET_KEY_BASE")?.value ?? "").includes("change-me"),
    ".env.solo.example SECRET_KEY_BASE must be a placeholder",
  );
  const soloCloakKey = soloDocumented.get("SYMMETRY_CLOAK_PRIMARY_KEY")?.value ?? "";
  check(
    Buffer.from(soloCloakKey, "base64").length === 32 && /^A{43}=$/.test(soloCloakKey),
    ".env.solo.example SYMMETRY_CLOAK_PRIMARY_KEY must be the zero-key placeholder",
  );

  const soloDockerfile = read("docker/solo.Dockerfile");
  check(/ARG PG_MAJOR=18\b/.test(soloDockerfile), "docker/solo.Dockerfile must pin PostgreSQL major version 18");
  check(
    /ARG PGDG_RING_SHA256=[0-9a-f]{64}\b/.test(soloDockerfile) && /sha256sum -c/.test(soloDockerfile),
    "docker/solo.Dockerfile must verify the PGDG repository GPG key against a pinned SHA-256 digest",
  );
  check(
    /postgresql-\$\{PG_MAJOR\}/.test(soloDockerfile) && /postgresql-client-\$\{PG_MAJOR\}/.test(soloDockerfile),
    "docker/solo.Dockerfile must install the PostgreSQL 18 server and client packages",
  );
  check(/VOLUME \["\/var\/lib\/symmetry"\]/.test(soloDockerfile), "docker/solo.Dockerfile must declare the single /var/lib/symmetry volume");
  check(/^USER 65532:65532$/m.test(soloDockerfile), "docker/solo.Dockerfile must run as 65532:65532");
  check(
    /HEALTHCHECK[\s\S]*CMD \["\/usr\/local\/bin\/symmetry-solo", "healthcheck"\]/.test(soloDockerfile),
    "docker/solo.Dockerfile must declare the symmetry-solo healthcheck",
  );
  check(/STOPSIGNAL SIGTERM/.test(soloDockerfile), "docker/solo.Dockerfile must stop on SIGTERM");

  for (const file of [
    "docker/control.Dockerfile",
    "docker/daemon.Dockerfile",
    "docker/solo.Dockerfile",
    "compose.yaml",
    "compose.production.yaml",
    "compose.bundled.yaml",
    "compose.byo-proxy.yaml",
    "compose.solo.yaml",
    "e2e/compose.e2e.yaml",
  ]) {
    check(!/postgres(?:ql)?[-:]1[567]\b/i.test(read(file)), `${file} must not downgrade PostgreSQL below 18`);
  }
  for (const file of [
    "README.md",
    "README_zh-cn.md",
    "docs/runbooks/deployment.md",
    ".env.production.example",
    ".env.solo.example",
    "compose.solo.yaml",
    "compose.bundled.yaml",
    "compose.production.yaml",
    "compose.byo-proxy.yaml",
    "docker/solo.Dockerfile",
  ]) {
    check(!/pglite/i.test(read(file)), `${file} must not reference PGlite; symmetry-solo runs real PostgreSQL 18`);
  }

  const dockerfiles: Record<string, string> = {};
  for (const name of readdirSync(resolve(repoRoot, "docker")).sort()) {
    if (!/\.Dockerfile$/i.test(name)) continue;
    dockerfiles[`docker/${name}`] = read(`docker/${name}`);
  }
  failures.push(...auditRuntimeToolchain({ dockerfiles, mixExs: read("control/mix.exs"), goMod: read("daemon/go.mod") }));

  return {
    failures,
    summary: `release assets: OK (${composeVars.size} production compose vars, ${soloVars.size} solo compose vars, ${runtimeVars.size} runtime vars, ${targets.size} targets, ${Object.keys(dockerfiles).length} runtime Dockerfiles clean)`,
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
