import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { dockerProblem } from "../lib/docker.ts";
import { inspectImageTar } from "../lib/image-scan.ts";
import { assertOk, MissingToolError } from "../lib/process.ts";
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

const checks: Check[] = [
  {
    id: "containers.control-image",
    title: "build docker/control.Dockerfile",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      assertOk(
        await context.run("docker", ["build", "--file", "docker/control.Dockerfile", "--tag", controlImage(context), "."], {
          cwd: context.root,
          timeoutMs: 1200000,
        }),
        "control image",
      );
      return { status: "PASS", detail: controlImage(context) };
    },
  },
  ...soloChecks,
  ...postgresTlsChecks,
  ...traefikChecks,
  {
    id: "containers.daemon-image",
    title: "build docker/daemon.Dockerfile",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      assertOk(
        await context.run("docker", ["build", "--file", "docker/daemon.Dockerfile", "--tag", daemonImage(context), "."], {
          cwd: context.root,
          timeoutMs: 1200000,
        }),
        "daemon image",
      );
      return { status: "PASS", detail: daemonImage(context) };
    },
  },
  {
    id: "containers.images-toolchain-free",
    title: "built control, daemon and solo images contain no java binary and no Quint package",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      const images: Array<[string, string]> = [
        ["control", controlImage(context)],
        ["daemon", daemonImage(context)],
        ["solo", context.env.SYMMETRY_SOLO_IMAGE ?? "symmetry-solo:ci"],
      ];
      const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-image-scan-"));
      try {
        for (const [name, image] of images) {
          const inspect = await context.run("docker", ["image", "inspect", image], {
            cwd: context.root,
            timeoutMs: 60000,
          });
          if (inspect.code !== 0) {
            throw new Error(`${name} image ${image} is missing; build it before inspecting`);
          }
          const created = assertOk(
            await context.run("docker", ["create", "--entrypoint", "/", image], { cwd: context.root, timeoutMs: 60000 }),
            `create ${name} container`,
          );
          const container = created.stdout.trim().split(/\r?\n/).at(-1)?.trim() ?? "";
          if (container === "") throw new Error(`docker create ${image} returned no container id`);
          try {
            const tarPath = path.join(scratch, `${name}.tar`);
            assertOk(
              await context.run("docker", ["export", "-o", tarPath, container], {
                cwd: context.root,
                timeoutMs: 300000,
              }),
              `export ${name} image`,
            );
            const violations = inspectImageTar(readFileSync(tarPath));
            rmSync(tarPath, { force: true });
            if (violations.length > 0) {
              throw new Error(
                `${name} image ${image} contains forbidden runtime toolchain: ` +
                  violations.map((violation) => `${violation.kind} ${violation.path} (${violation.reason})`).join("; "),
              );
            }
          } finally {
            await context.run("docker", ["rm", "--force", container], { cwd: context.root, timeoutMs: 60000 }).catch(
              () => undefined,
            );
          }
        }
      } finally {
        rmSync(scratch, { recursive: true, force: true });
      }
      return {
        status: "PASS",
        detail: `${images.map(([name]) => name).join(", ")} images: no java binary, no @informalsystems/quint package`,
      };
    },
  },
  {
    id: "containers.release-smoke",
    title: "full-stack release smoke against PostgreSQL 18",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      const detail = await runSmokeRelease(context, {
        controlImage: controlImage(context),
        daemonImage: daemonImage(context),
        skipBuild: true,
      });
      return { status: "PASS", detail };
    },
  },
  {
    id: "containers.e2e-deps",
    title: "install the zero-human E2E toolchain",
    group: "containers",
    async run(context) {
      try {
        assertOk(await context.run("bun", ["install", "--frozen-lockfile"], { cwd: e2eDir(context), timeoutMs: 600000 }), "e2e deps");
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "bun not installed" };
        throw error;
      }
      return { status: "PASS" };
    },
  },
  {
    id: "containers.e2e-typecheck",
    title: "strict TypeScript typecheck of the E2E harness",
    group: "containers",
    async run(context) {
      try {
        assertOk(await context.run("bun", ["run", "typecheck"], { cwd: e2eDir(context), timeoutMs: 300000 }), "e2e typecheck");
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "bun not installed" };
        throw error;
      }
      return { status: "PASS" };
    },
  },
  {
    id: "containers.e2e-browser",
    title: "install the Playwright Chromium used by the E2E journeys",
    group: "containers",
    async run(context) {
      try {
        assertOk(
          await context.run("bun", ["x", "playwright", "install", "--with-deps", "chromium"], {
            cwd: e2eDir(context),
            timeoutMs: 900000,
          }),
          "playwright chromium",
        );
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "bun not installed" };
        throw error;
      }
      return { status: "PASS" };
    },
  },
  {
    id: "containers.e2e-full-stack",
    title: "zero-human full-stack E2E journeys J1-J6",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      try {
        assertOk(
          await context.run("bun", ["run", "e2e"], {
            cwd: context.root,
            env: e2eEnv(context),
            timeoutMs: 1800000,
          }),
          "zero-human E2E",
        );
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "bun not installed" };
        throw error;
      }
      return { status: "PASS" };
    },
  },
];

export default checks;
