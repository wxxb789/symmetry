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
  formatNonAcceptanceWarning,
  formatRehearsalVerdictBanner,
  isApiOnlyFallbackOptedIn,
  runControlImageBuildWithGuard,
  stripPortalStageForApiOnlyFallback,
  writeRehearsalReceiptAtomic,
  type ControlImageBuildReceipt,
  type DockerCommandResult,
  type RehearsalImageIds,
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
