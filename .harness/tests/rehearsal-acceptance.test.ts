import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { test } from "bun:test";
import {
  REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV,
  REHEARSAL_IMAGE_VARIANT_LABEL,
  REHEARSAL_NON_ACCEPTANCE_EXIT_CODE,
  assessRehearsalAcceptance,
  buildRehearsalRunReceipt,
  cleanupRehearsalDockerResources,
  executeRehearsalLifecycle,
  formatNonAcceptanceWarning,
  formatRehearsalVerdictBanner,
  isApiOnlyFallbackOptedIn,
  runControlImageBuildWithGuard,
  stripPortalStageForApiOnlyFallback,
  writeRehearsalReceiptAtomic,
  type ControlImageBuildReceipt,
  type DockerCommandResult,
  type RehearsalImageIds,
  type RehearsalRunCommits,
} from "../../e2e/cutover-rehearsal-acceptance.ts";

const SAMPLE_DOCKERFILE = [
  "# syntax=docker/dockerfile:1",
  "ARG ELIXIR_IMAGE=elixir:1.20.4-otp-29-slim",
  "ARG RUNTIME_IMAGE=debian:trixie-slim",
  "",
  "FROM node:24-bookworm-slim AS frontend",
  "RUN echo portal",
  "",
  "FROM ${ELIXIR_IMAGE} AS build",
  "WORKDIR /app",
  "COPY --from=frontend /workspace/control/priv/static/portal/ ./priv/static/portal/",
  "RUN mix release",
  "",
  "FROM ${RUNTIME_IMAGE} AS runtime",
  "COPY --from=build /app/_build/prod/rel/symmetry_control /app",
].join("\n") + "\n";

const SAMPLE_IDS: RehearsalImageIds = {
  legacyControl: "sha256:1111",
  legacyDaemon: "sha256:2222",
  bridgeControl: "sha256:3333",
  bridgeDaemon: "sha256:4444",
  candidateControl: "sha256:5555",
  combinedCandidateControl: "sha256:6666",
};

function makeControlReceipts(overrides: Partial<Record<string, "canonical" | "api-only-fallback">> = {}): Record<string, ControlImageBuildReceipt> {
  return {
    legacyControl: { tag: "symmetry-control:rehearsal-legacy", imageId: "sha256:1111", commit: "aaaa", variant: overrides.legacyControl ?? "canonical" },
    bridgeControl: { tag: "symmetry-control:rehearsal-bridge", imageId: "sha256:3333", commit: "bbbb", variant: overrides.bridgeControl ?? "canonical" },
    candidateControl: { tag: "symmetry-control:rehearsal-444", imageId: "sha256:5555", commit: "cccc", variant: overrides.candidateControl ?? "canonical" },
    combinedCandidateControl: { tag: "symmetry-control:rehearsal-444-with-bridge", imageId: "sha256:6666", commit: "dddd", variant: overrides.combinedCandidateControl ?? "canonical" },
  };
}

test("rehearsal API-only fallback opt-in table-driven matrix enforces explicit env opt-in", () => {
  const cases: Array<[Record<string, string | undefined>, boolean]> = [
    [{}, false],
    [{ [REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV]: "" }, false],
    [{ [REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV]: "0" }, false],
    [{ [REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV]: "true" }, false],
    [{ [REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV]: "yes" }, false],
    [{ [REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV]: "1" }, true],
  ];
  for (const [env, expected] of cases) {
    assert.equal(isApiOnlyFallbackOptedIn(env), expected);
  }
});

test("rehearsal acceptance assessment and verdict banner matrix never label fallback runs as candidate PASS", () => {
  const matrix: Array<{
    name: string;
    dirty?: boolean;
    fallbackOptIn: boolean;
    overrides: Partial<Record<string, "canonical" | "api-only-fallback">>;
    expectAcceptance: boolean;
    expectFallbackCount: number;
  }> = [
    {
      name: "all canonical images without opt-in => candidate PASS",
      fallbackOptIn: false,
      overrides: {},
      expectAcceptance: true,
      expectFallbackCount: 0,
    },
    {
      name: "dirty worktree build even with canonical label => NON-ACCEPTANCE",
      dirty: true,
      fallbackOptIn: false,
      overrides: {},
      expectAcceptance: false,
      expectFallbackCount: 0,
    },
    {
      name: "opt-in enabled even when all images built canonically => NON-ACCEPTANCE",
      fallbackOptIn: true,
      overrides: {},
      expectAcceptance: false,
      expectFallbackCount: 0,
    },
    {
      name: "one api-only-fallback image with opt-in => NON-ACCEPTANCE listing fallback image",
      fallbackOptIn: true,
      overrides: { bridgeControl: "api-only-fallback" },
      expectAcceptance: false,
      expectFallbackCount: 1,
    },
    {
      name: "cached api-only-fallback image without opt-in => NON-ACCEPTANCE",
      fallbackOptIn: false,
      overrides: { legacyControl: "api-only-fallback" },
      expectAcceptance: false,
      expectFallbackCount: 1,
    },
  ];

  for (const entry of matrix) {
    const controlImages = makeControlReceipts(entry.overrides);
    if (entry.overrides.bridgeControl === "api-only-fallback") {
      controlImages.bridgeControl = { ...controlImages.bridgeControl!, tag: "symmetry-control:PASS" };
    }
    const assessment = assessRehearsalAcceptance({
      dirty: entry.dirty === true,
      fallbackOptIn: entry.fallbackOptIn,
      controlImages,
    });
    assert.equal(assessment.acceptance, entry.expectAcceptance, entry.name);
    assert.equal(assessment.fallbackImages.length, entry.expectFallbackCount, entry.name);
    const banner = formatRehearsalVerdictBanner({
      assessment,
      elapsedMs: 1234,
      legacyCommit: "73070bd7",
      bridgeCommit: "e175b848",
      candidateCommit: "4c1f521f",
      imageIds: SAMPLE_IDS,
      details: "test",
    });
    const receipt = buildRehearsalRunReceipt({
      assessment,
      completed: true,
      elapsedMs: 1234,
      legacyCommit: "73070bd7",
      bridgeCommit: "e175b848",
      candidateCommit: "4c1f521f",
      controlImages,
      imageIds: SAMPLE_IDS,
    });
    assert.equal(receipt.acceptance, entry.expectAcceptance, entry.name);
    assert.equal(receipt.completed, true, entry.name);
    assert.equal(receipt.api_only_fallback_opt_in, entry.fallbackOptIn, entry.name);
    assert.equal(receipt.dirty, entry.dirty === true, entry.name);
    assert.equal(REHEARSAL_NON_ACCEPTANCE_EXIT_CODE > 0, true);

    // An incomplete/failed rehearsal MUST NEVER emit acceptance: true or verdict: "PASS".
    const failedReceipt = buildRehearsalRunReceipt({
      assessment,
      completed: false,
      elapsedMs: 500,
      legacyCommit: "73070bd7",
      bridgeCommit: "e175b848",
      candidateCommit: "4c1f521f",
      controlImages,
      imageIds: SAMPLE_IDS,
    });
    assert.equal(failedReceipt.completed, false, entry.name);
    assert.equal(failedReceipt.acceptance, false, entry.name);
    assert.equal(failedReceipt.verdict, "FAILED", entry.name);
    if (entry.expectAcceptance) {
      assert.match(banner, /^PASS in 1234ms — canonical_control_images=all /);
      assert.equal(receipt.verdict, "PASS");
    } else {
      const warning = formatNonAcceptanceWarning(assessment);
      const fullNonAcceptanceLog = `${warning}\n${banner}`;
      assert.match(banner, /^NON-ACCEPTANCE \([^)]+\) in 1234ms — NOT CANDIDATE ACCEPTANCE;/);
      assert.doesNotMatch(fullNonAcceptanceLog, /\bPASS\b/);
      assert.equal(receipt.verdict, "NON-ACCEPTANCE");
    }
  }

  // Atomic receipt writer creates durable JSON without leaving tmp artifacts behind.
  const dir = mkdtempSync(path.join(tmpdir(), "rehearsal-receipt-atomic-"));
  try {
    const outPath = path.join(dir, "receipt.json");
    const controlImages = makeControlReceipts();
    const assessment = assessRehearsalAcceptance({ dirty: false, fallbackOptIn: false, controlImages });
    writeRehearsalReceiptAtomic(
      outPath,
      buildRehearsalRunReceipt({
        assessment,
        completed: true,
        elapsedMs: 100,
        legacyCommit: "73070bd7",
        bridgeCommit: "e175b848",
        candidateCommit: "4c1f521f",
        controlImages,
        imageIds: SAMPLE_IDS,
      }),
    );
    const parsed = JSON.parse(readFileSync(outPath, "utf8")) as { verdict: string; completed: boolean; acceptance: boolean };
    assert.equal(parsed.verdict, "PASS");
    assert.equal(parsed.completed, true);
    assert.equal(parsed.acceptance, true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("Docker cleanup needs a successful structured listing after any failed removal", async () => {
  const empty = { code: 0, stdout: "\r\n", stderr: "" };
  const plugin = { code: 1, stdout: "", stderr: "Error response from daemon: authorization denied by plugin: policy not found" };
  const listed = (stdout: string): DockerCommandResult => ({ ...empty, stdout });
  const cases = [
    { id: "empty lists", containers: empty, networks: empty },
    { id: "prefixes are not names", containers: listed('{"Names":"pg-2"}\r\n\r\n'), networks: listed('{"Name":"net-2"}\n') },
    { id: "R8-P1-1: authorization plugin error is not proof of absence", containers: empty, networks: plugin, failure: "network rm net" },
    { id: "container list exits nonzero with otherwise valid JSON", containers: { ...listed('{"Names":"db"}'), code: 1 }, networks: empty, failure: "rm pg" },
    { id: "malformed container NDJSON", containers: listed('{"Names":"pg-2"}\nnot JSON'), networks: empty, failure: "rm pg" },
    { id: "malformed network NDJSON", containers: empty, networks: listed('{"Name":"net-2"}\nnot JSON'), failure: "network rm net" },
    { id: "container row missing Names", containers: listed('{"ID":"00"}'), networks: empty, failure: "rm pg" },
    { id: "network row with wrong Name type", containers: empty, networks: listed('{"Name":42}'), failure: "network rm net" },
    { id: "container still present under exact normalized alias", containers: listed('{"Names":"db-2, /pg , db-3"}'), networks: empty, failure: "rm pg" },
    { id: "network still present under exact name", containers: empty, networks: listed('{"Name":"net-2"}\n{"Name":"net"}'), failure: "network rm net" },
    { id: "both present", containers: listed('{"Names":"pg"}'), networks: listed('{"Name":"net"}'), failure: "rm pg (exit 1): permission denied; network rm net" },
  ];
  for (const entry of cases) {
    const runDocker = async (_cmd: string, args: readonly string[]): Promise<DockerCommandResult> => {
      switch (args.join(" ")) {
        case "rm -f pg":
        case "network rm net":
          return { code: 1, stdout: "", stderr: "permission denied" };
        case "container ls -a --format json":
          return entry.containers;
        case "network ls --format json":
          return entry.networks;
        case "network inspect net":
          return plugin;
        case "container inspect pg":
          return { code: 1, stdout: "", stderr: "Error response from daemon: No such container: pg" };
        default:
          assert.fail(`unexpected Docker command: ${args.join(" ")}`);
      }
    };
    const cleanup = cleanupRehearsalDockerResources({ containers: ["pg"], networkName: "net", runDocker });
    if (entry.failure) {
      const expected = `rehearsal topology cleanup failed: ${entry.failure}`;
      await assert.rejects(cleanup, (error: Error) => error.message.startsWith(expected), entry.id);
    } else {
      await cleanup;
    }
  }
});

test("buildControlImageForRehearsal fails closed by default and requires explicit opt-in for api-only fallback", async () => {
  const dir = mkdtempSync(path.join(tmpdir(), "rehearsal-guard-"));
  try {
    const srcDir = path.join(dir, "src");
    mkdirSync(path.join(srcDir, "docker"), { recursive: true });
    writeFileSync(path.join(srcDir, "docker", "control.Dockerfile"), SAMPLE_DOCKERFILE);

    const calls: string[][] = [];
    const logs: string[] = [];
    const failingPortalDocker = async (_cmd: string, args: readonly string[]): Promise<DockerCommandResult> => {
      calls.push([...args]);
      const dfIndex = args.indexOf("-f");
      const dfPath = dfIndex >= 0 ? (args[dfIndex + 1] ?? "") : "";
      if (dfPath === "docker/control.Dockerfile") {
        return { code: 1, stdout: "", stderr: "portal package registry unreachable" };
      }
      return { code: 0, stdout: "built fallback", stderr: "" };
    };

    // 1. Default (no opt-in) MUST fail closed and never invoke a fallback build.
    await assert.rejects(
      () =>
        runControlImageBuildWithGuard({
          srcDir,
          tag: "symmetry-control:test",
          commitLabel: "abc123",
          tempRoot: dir,
          allowApiOnlyFallback: false,
          runDocker: failingPortalDocker,
          logStep: (msg) => logs.push(msg),
        }),
      new RegExp(`fails closed by default.*${REHEARSAL_ALLOW_API_ONLY_FALLBACK_ENV}=1`, "s"),
    );
    assert.equal(calls.length, 1);
    assert.ok(calls[0]?.includes(`${REHEARSAL_IMAGE_VARIANT_LABEL}=canonical`));

    // 2. Explicit opt-in retries with stripped Dockerfile and stamps api-only-fallback label.
    calls.length = 0;
    const variant = await runControlImageBuildWithGuard({
      srcDir,
      tag: "symmetry-control:test",
      commitLabel: "abc123",
      tempRoot: dir,
      allowApiOnlyFallback: true,
      runDocker: failingPortalDocker,
      logStep: (msg) => logs.push(msg),
    });
    assert.equal(variant, "api-only-fallback");
    assert.equal(calls.length, 2);
    assert.ok(calls[1]?.includes(`${REHEARSAL_IMAGE_VARIANT_LABEL}=api-only-fallback`));
    assert.ok(logs.some((msg) => msg.includes("NON-ACCEPTANCE api-only-fallback")));
    const fallbackDfIdx = calls[1]?.indexOf("-f") ?? -1;
    const fallbackDfPath = fallbackDfIdx >= 0 ? calls[1]?.[fallbackDfIdx + 1] ?? "" : "";
    const fallbackDfContent = readFileSync(fallbackDfPath, "utf8");
    assert.ok(!fallbackDfContent.includes("FROM node:"));
    assert.ok(fallbackDfContent.includes("RUN mkdir -p ./priv/static/portal"));

    // 3. Canonical success returns "canonical" in one call even if opt-in is false.
    calls.length = 0;
    const canonicalVariant = await runControlImageBuildWithGuard({
      srcDir,
      tag: "symmetry-control:test",
      commitLabel: "abc123",
      tempRoot: dir,
      allowApiOnlyFallback: false,
      runDocker: async (_cmd, args) => {
        calls.push([...args]);
        return { code: 0, stdout: "built canonical", stderr: "" };
      },
      logStep: (msg) => logs.push(msg),
    });
    assert.equal(canonicalVariant, "canonical");
    assert.equal(calls.length, 1);
    assert.ok(calls[0]?.includes(`${REHEARSAL_IMAGE_VARIANT_LABEL}=canonical`));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("stripPortalStageForApiOnlyFallback preserves ELIXIR/RUNTIME ARGs and drops frontend stage", () => {
  const stripped = stripPortalStageForApiOnlyFallback(SAMPLE_DOCKERFILE, "test");
  assert.ok(!stripped.includes("AS frontend"));
  assert.ok(stripped.includes("ARG ELIXIR_IMAGE=elixir:1.20.4-otp-29-slim"));
  assert.ok(stripped.includes("ARG RUNTIME_IMAGE=debian:trixie-slim"));
  assert.ok(stripped.includes("RUN mkdir -p ./priv/static/portal"));
});

test("early FAILED rehearsal receipts carry resolved 40-char SHAs on dirty-checkout and scratch-allocation failures, and cleanup failure never leaves a PASS receipt", async () => {
  const dir = mkdtempSync(path.join(tmpdir(), "rehearsal-early-fail-"));
  const sha40 = /^[0-9a-f]{40}$/;
  try {
    // 1. Real subprocess scratch-allocation failure (bad TMPDIR) using hermetic short refs
    //    present in a shallow (`git clone --depth 1`) checkout, proving early FAILED receipt
    //    carries all three resolved 40-char SHAs before scratch allocation runs.
    const headSha = Bun.spawnSync(["git", "rev-parse", "HEAD"], { stdout: "pipe", stderr: "pipe" }).stdout.toString().trim();
    assert.match(headSha, sha40, `expected 40-char HEAD SHA, got ${headSha}`);
    const shortHead = headSha.slice(0, 12);
    const receiptScratch = path.join(dir, "scratch-fail-receipt.json");
    const badTmp = path.join(dir, "does-not-exist", "nested");
    const proc = Bun.spawnSync(["bun", "run", "e2e/cutover-rehearsal.ts"], {
      env: {
        ...process.env,
        TMP: badTmp,
        TEMP: badTmp,
        TMPDIR: badTmp,
        CUTOVER_ALLOW_DIRTY: "1",
        CUTOVER_LEGACY_COMMIT: shortHead,
        CUTOVER_CANDIDATE_COMMIT: shortHead,
        CUTOVER_REHEARSAL_RECEIPT_OUT: receiptScratch,
      },
      stdout: "pipe",
      stderr: "pipe",
    });
    assert.notEqual(proc.exitCode, 0, "rehearsal must fail when scratch allocation fails");
    const receipt = JSON.parse(readFileSync(receiptScratch, "utf8")) as {
      completed: boolean;
      acceptance: boolean;
      verdict: string;
      failure_reason?: string;
      commits: { legacy: string; bridge: string; candidate: string };
    };
    assert.equal(receipt.completed, false);
    assert.equal(receipt.acceptance, false);
    assert.equal(receipt.verdict, "FAILED");
    assert.doesNotMatch(
      receipt.failure_reason ?? "",
      /requires a clean committed HEAD/,
      "subprocess must fail on scratch allocation, not dirty worktree",
    );
    assert.match(receipt.commits.legacy, sha40, `legacy commit must be 40-char SHA, got ${receipt.commits.legacy}`);
    assert.match(receipt.commits.bridge, sha40, `bridge commit must be 40-char SHA, got ${receipt.commits.bridge}`);
    assert.match(receipt.commits.candidate, sha40, `candidate commit must be 40-char SHA, got ${receipt.commits.candidate}`);
    assert.equal(receipt.commits.legacy, headSha);
    assert.equal(receipt.commits.bridge, headSha);
    assert.equal(receipt.commits.candidate, headSha);

    const resolved: RehearsalRunCommits = {
      legacyCommit: "73070bd719347703137057ce97b3bd011031ea1d",
      bridgeCommit: "76a067ccf412dc4371c7e70722f5094b5e5faa49",
      candidateCommit: "4c1f521f826182fd1c37d63316d984157e4d7db2",
    };

    // 2. Dirty-checkout policy failure after commit resolution writes FAILED receipt with all 3 resolved SHAs
    //    and never allocates scratch.
    const receiptDirty = path.join(dir, "dirty-fail-receipt.json");
    let allocatedOnDirty = false;
    await assert.rejects(
      () =>
        executeRehearsalLifecycle({
          receiptOut: receiptDirty,
          started: Date.now(),
          fallbackDirty: false,
          fallbackOptIn: false,
          initialCommits: { legacyCommit: "73070bd7", bridgeCommit: "", candidateCommit: "4c1f521f" },
          clearStaleReceipt: (p) => rmSync(p, { force: true }),
          resolveCommits: async () => resolved,
          enforceCleanWorktree: async () => {
            throw new Error("cutover rehearsal requires a clean committed HEAD");
          },
          allocateScratch: () => {
            allocatedOnDirty = true;
            return path.join(dir, "never");
          },
          runBody: async () => {
            throw new Error("unreachable");
          },
          cleanupTopology: async () => undefined,
          cleanupScratch: () => undefined,
          logStep: () => undefined,
        }),
      /requires a clean committed HEAD/,
    );
    assert.equal(allocatedOnDirty, false);
    const dirtyJson = JSON.parse(readFileSync(receiptDirty, "utf8")) as {
      completed: boolean;
      acceptance: boolean;
      verdict: string;
      commits: { legacy: string; bridge: string; candidate: string };
    };
    assert.equal(dirtyJson.completed, false);
    assert.equal(dirtyJson.acceptance, false);
    assert.equal(dirtyJson.verdict, "FAILED");
    assert.deepEqual(dirtyJson.commits, {
      legacy: resolved.legacyCommit,
      bridge: resolved.bridgeCommit,
      candidate: resolved.candidateCommit,
    });

    // 3. Cleanup failure (rmSync throws) after rehearsal body completes must reject and write a FAILED
    //    receipt — never leaving a durable PASS receipt or printing a PASS banner for a nonzero run.
    const receiptCleanup = path.join(dir, "cleanup-fail-receipt.json");
    const cleanupLogs: string[] = [];
    const controlImages = makeControlReceipts();
    const acceptance = assessRehearsalAcceptance({ dirty: false, fallbackOptIn: false, controlImages });
    let scratchCleanupCalls = 0;
    await assert.rejects(
      () =>
        executeRehearsalLifecycle({
          receiptOut: receiptCleanup,
          started: Date.now(),
          fallbackDirty: false,
          fallbackOptIn: false,
          initialCommits: { legacyCommit: "73070bd7", bridgeCommit: "", candidateCommit: "4c1f521f" },
          clearStaleReceipt: (p) => rmSync(p, { force: true }),
          resolveCommits: async () => resolved,
          enforceCleanWorktree: async () => undefined,
          allocateScratch: () => path.join(dir, "scratch"),
          runBody: async (_tempRoot, commits, onArtifactsReady) => {
            onArtifactsReady({ assessment: acceptance, commits, controlImages, imageIds: SAMPLE_IDS });
            return { assessment: acceptance, commits, controlImages, imageIds: SAMPLE_IDS, details: "ok" };
          },
          cleanupTopology: async () => undefined,
          cleanupScratch: () => {
            scratchCleanupCalls += 1;
            throw new Error("EBUSY: scratch dir locked");
          },
          logStep: (msg) => cleanupLogs.push(msg),
        }),
      /EBUSY: scratch dir locked/,
    );
    assert.ok(scratchCleanupCalls >= 1);
    assert.equal(scratchCleanupCalls, 1, "cleanupScratch should not be retried after throwing");
    assert.ok(!cleanupLogs.some((line) => /\bPASS\b/.test(line)), "cleanup failure must never print PASS banner");
    const cleanupJson = JSON.parse(readFileSync(receiptCleanup, "utf8")) as {
      completed: boolean;
      acceptance: boolean;
      verdict: string;
      failure_reason?: string;
      commits: { legacy: string; bridge: string; candidate: string };
    };
    assert.equal(cleanupJson.completed, false);
    assert.equal(cleanupJson.acceptance, false);
    assert.equal(cleanupJson.verdict, "FAILED");
    assert.match(cleanupJson.failure_reason ?? "", /EBUSY: scratch dir locked/);
    assert.deepEqual(cleanupJson.commits, {
      legacy: resolved.legacyCommit,
      bridge: resolved.bridgeCommit,
      candidate: resolved.candidateCommit,
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
