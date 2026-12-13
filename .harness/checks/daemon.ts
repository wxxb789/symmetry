import path from "node:path";
import { assertOk } from "../lib/process.ts";
import type { Check, HarnessContext } from "../lib/types.ts";

const daemonRoot = (context: HarnessContext): string => path.join(context.root, "daemon");

// A mise-managed toolchain exports GOROOT for its own Go install while `go` resolves from PATH;
// an empty GOROOT makes the compiler use the resolved binary's stdlib instead of that stale tree.
const goEnv: NodeJS.ProcessEnv = { GOROOT: "" };

const checks: Check[] = [
  {
    id: "daemon.vet",
    title: "go vet ./...",
    group: "daemon",
    async run(context) {
      assertOk(await context.run("go", ["vet", "./..."], { cwd: daemonRoot(context), env: goEnv, timeoutMs: 600000 }), "go vet");
      return { status: "PASS" };
    },
  },
  {
    id: "daemon.test",
    title: "go test -race ./...",
    group: "daemon",
    async run(context) {
      assertOk(
        await context.run("go", ["test", "-race", "-count=1", "./..."], { cwd: daemonRoot(context), env: goEnv, timeoutMs: 900000 }),
        "go test",
      );
      return { status: "PASS" };
    },
  },
  {
    id: "daemon.process-tree",
    title: "Windows Job Object process tree witness",
    group: "daemon-windows",
    async run(context) {
      if (context.platform !== "win32") {
        return { status: "BOUNDARY", detail: "the Windows Job Object witness requires Windows" };
      }
      assertOk(
        await context.run("go", ["test", "-race", "-count=1", "./internal/proc"], {
          cwd: daemonRoot(context),
          env: goEnv,
          timeoutMs: 600000,
        }),
        "go test ./internal/proc",
      );
      return { status: "PASS" };
    },
  },
];

export default checks;
