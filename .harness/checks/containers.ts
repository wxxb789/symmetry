import path from "node:path";
import { assertOk, MissingToolError } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

async function dockerProblem(context: HarnessContext): Promise<string | null> {
  try {
    const result = await context.run("docker", ["info", "--format", "{{.ServerVersion}}"], { timeoutMs: 30000 });
    if (result.timedOut) return "docker daemon did not answer docker info";
    if (result.code !== 0) return "docker daemon unavailable";
    return null;
  } catch (error) {
    if (error instanceof MissingToolError) return "docker CLI not found";
    throw error;
  }
}

const controlImage = (context: HarnessContext): string => context.env.SYMMETRY_CONTROL_IMAGE ?? "symmetry-control:ci";
const daemonImage = (context: HarnessContext): string => context.env.SYMMETRY_DAEMON_IMAGE ?? "symmetryd:ci";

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
    id: "containers.release-smoke",
    title: "full-stack release smoke against PostgreSQL 18",
    group: "containers",
    async run(context) {
      const problem = await dockerProblem(context);
      if (problem) return { status: "SKIP", detail: problem };
      const script = path.join(context.root, ".harness", "checks", "smoke-release.sh");
      try {
        assertOk(
          await context.run("bash", [script], {
            cwd: context.root,
            env: {
              SYMMETRY_CONTROL_IMAGE: controlImage(context),
              SYMMETRY_DAEMON_IMAGE: daemonImage(context),
              SYMMETRY_SMOKE_SKIP_BUILD: "1",
            },
            timeoutMs: 1500000,
          }),
          "release smoke",
        );
      } catch (error) {
        if (error instanceof MissingToolError) return { status: "SKIP", detail: "bash not installed" };
        throw error;
      }
      return { status: "PASS" };
    },
  },
];

export default checks;
