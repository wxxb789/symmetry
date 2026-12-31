import path from "node:path";
import { assertOk } from "./process.ts";
import type { Check, HarnessContext, ProcessResult, RunOptions } from "./types.ts";

export interface CommandStep extends Pick<RunOptions, "env" | "timeoutMs" | "outputFile"> {
  /** Prefix of the failure diagnostic. */
  label: string;
  command: string;
  args: readonly string[];
  /** Relative to the repository root, which is the default. */
  cwd?: string;
}

export interface CommandCheck extends Omit<Check, "run"> {
  /** Run in order; a function derives its step from the context at run time. */
  steps: ReadonlyArray<CommandStep | ((context: HarnessContext) => CommandStep)>;
  /** PASS detail; a function receives the last step's result. */
  detail?: string | ((context: HarnessContext, last: ProcessResult) => string);
}

/**
 * A check that passes when every step exits 0 (ADR 0004). Skip and required
 * policy belong to the runner (`executeChecks`), not to the check.
 */
export function commandCheck({ steps, detail = "", ...check }: CommandCheck): Check {
  return {
    ...check,
    async run(context) {
      let last: ProcessResult | undefined;
      for (const step of steps) {
        const { label, command, args, cwd = ".", ...options } = typeof step === "function" ? step(context) : step;
        last = assertOk(await context.run(command, args, { ...options, cwd: path.join(context.root, cwd) }), label);
      }
      if (!last) throw new Error(`${check.id} declares no command steps`);
      return { status: "PASS", detail: typeof detail === "function" ? detail(context, last) : detail };
    },
  };
}
