import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { commandCheck, type CommandStep } from "../lib/command-check.ts";
import { inspectSavedImageTarFile } from "../lib/image-scan.ts";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";
import postgresTlsChecks from "./postgres-tls.ts";
import { runSmokeRelease } from "./smoke-release.ts";
import soloChecks from "./solo-image.ts";
import traefikChecks from "./traefik-gateway.ts";

const controlImage = (context: HarnessContext): string => context.env.SYMMETRY_CONTROL_IMAGE ?? "symmetry-control:ci";
const daemonImage = (context: HarnessContext): string => context.env.SYMMETRY_DAEMON_IMAGE ?? "symmetryd:ci";
const e2eDir = (context: HarnessContext): string => path.join(context.root, "e2e");

function e2eEnv(context: HarnessContext): NodeJS.ProcessEnv {
  return {
    SYMMETRY_CONTROL_IMAGE: controlImage(context),
    SYMMETRY_DAEMON_IMAGE: daemonImage(context),
    E2E_ARTIFACT_DIR: path.join(e2eDir(context), "artifacts"),
    // The image checks above just built these exact images from this checkout; the journeys
    // must not rebuild them, and E2E fails fast if either image is missing.
    E2E_SKIP_BUILD: "1",
  };
}

function imageBuild(id: string, dockerfile: string, image: (context: HarnessContext) => string): Check {
  return commandCheck({
    id,
    title: `build ${dockerfile}`,
    group: "containers",
    requires: "docker",
    steps: [(context) => ({
      label: `${path.basename(dockerfile, ".Dockerfile")} image`,
      command: "docker",
      args: ["build", "--file", dockerfile, "--tag", image(context), "."],
      timeoutMs: 1200000,
    })],
    detail: image,
  });
}

const bunInE2e = (label: string, args: readonly string[], timeoutMs: number): CommandStep => ({
  label, command: "bun", args, cwd: "e2e", timeoutMs,
});

const checks: Check[] = [
  imageBuild("containers.control-image", "docker/control.Dockerfile", controlImage),
  ...soloChecks,
  ...postgresTlsChecks,
  ...traefikChecks,
  imageBuild("containers.daemon-image", "docker/daemon.Dockerfile", daemonImage),
  {
    id: "containers.images-toolchain-free",
    title: "built control, daemon and solo images contain no java binary and no Quint package",
    group: "containers",
    requires: "docker",
    async run(context) {
      const images: Array<[string, string]> = [
        ["control", controlImage(context)],
        ["daemon", daemonImage(context)],
        ["solo", context.env.SYMMETRY_SOLO_IMAGE ?? "symmetry-solo:ci"],
      ];
      const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-image-scan-"));
      try {
        for (const [name, image] of images) {
          const tarPath = path.join(scratch, `${name}.tar`);
          assertOk(
            await context.run("docker", ["save", "-o", tarPath, image], {
              cwd: context.root,
              timeoutMs: 300000,
            }),
            `save ${name} image`,
          );
          const violations = inspectSavedImageTarFile(tarPath);
          rmSync(tarPath, { force: true });
          if (violations.length > 0) {
            throw new Error(
              `${name} image ${image} contains forbidden runtime toolchain: ` +
                violations.map((violation) => `${violation.kind} ${violation.path} (${violation.reason})`).join("; "),
            );
          }
        }
      } finally {
        rmSync(scratch, { recursive: true, force: true });
      }
      return {
        status: "PASS",
        detail: `${images.map(([name]) => name).join(", ")} image layers: no java binary, no @informalsystems/quint package`,
      };
    },
  },
  {
    id: "containers.release-smoke",
    title: "full-stack release smoke against PostgreSQL 18",
    group: "containers",
    requires: "docker",
    async run(context) {
      const detail = await runSmokeRelease(context, {
        controlImage: controlImage(context),
        daemonImage: daemonImage(context),
        skipBuild: true,
      });
      return { status: "PASS", detail };
    },
  },
  commandCheck({
    id: "containers.e2e-deps",
    title: "install the zero-human E2E toolchain",
    group: "containers",
    steps: [bunInE2e("e2e deps", ["install", "--frozen-lockfile"], 600000)],
  }),
  commandCheck({
    id: "containers.e2e-typecheck",
    title: "strict TypeScript typecheck of the E2E harness",
    group: "containers",
    steps: [bunInE2e("e2e typecheck", ["run", "typecheck"], 300000)],
  }),
  commandCheck({
    id: "containers.e2e-browser",
    title: "install the Playwright Chromium used by the E2E journeys",
    group: "containers",
    steps: [bunInE2e("playwright chromium", ["x", "playwright", "install", "--with-deps", "chromium"], 900000)],
  }),
  commandCheck({
    id: "containers.e2e-full-stack",
    title: "zero-human full-stack E2E journeys J1-J6",
    group: "containers",
    requires: "docker",
    steps: [(context) => ({ label: "zero-human E2E", command: "bun", args: ["run", "e2e"], env: e2eEnv(context), timeoutMs: 1800000 })],
  }),
];

export default checks;
