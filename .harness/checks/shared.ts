// Steps and environment used by more than one check group; each CI job runs them itself.
import type { CommandStep } from "../lib/command-check.ts";

export const MIX_DEPS: CommandStep = {
  label: "mix deps.get", command: "mix", args: ["deps.get"], cwd: "control", timeoutMs: 600000,
};

/**
 * A mise-managed toolchain exports GOROOT for its own Go install while `go` resolves from PATH;
 * an empty GOROOT makes the compiler use the resolved binary's stdlib instead of that stale tree.
 */
export const GO_ENV: NodeJS.ProcessEnv = { GOROOT: "" };
