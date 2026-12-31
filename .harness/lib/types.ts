export const STATUSES = ["PASS", "FAIL", "SKIP", "BOUNDARY"] as const;
export type Status = (typeof STATUSES)[number];

export interface CheckResult {
  status: Status;
  detail?: string;
}

export interface CheckOutcome {
  status: Status;
  detail: string;
}

export interface ProcessResult {
  command: string;
  args: string[];
  code: number | null;
  signal: NodeJS.Signals | null;
  stdout: string;
  stderr: string;
  timedOut: boolean;
  durationMs: number;
}

export interface RunOptions {
  cwd?: string;
  env?: NodeJS.ProcessEnv;
  timeoutMs?: number;
  maxOutputBytes?: number;
  /** Redirect stdout to an artifact; also capture its bounded tail when the process fails. */
  outputFile?: string;
  platform?: NodeJS.Platform;
  /** Also copy the child's output to this process's stdout/stderr while it runs. */
  echo?: boolean;
  /** Written to the child's stdin; without it stdin is closed. */
  input?: string;
  /** Aborting kills the process tree; the result then has a null exit code. */
  signal?: AbortSignal;
}

export interface HarnessContext {
  root: string;
  env: NodeJS.ProcessEnv;
  platform: NodeJS.Platform;
  groups: Record<string, readonly string[]>;
  node: string;
  run(command: string, args?: readonly string[], options?: RunOptions): Promise<ProcessResult>;
}

export interface Check {
  id: string;
  title: string;
  group: string;
  /** A non-PASS does not fail the gate; `"local"` is optional only when `CI` is not set. */
  optional?: boolean | "local";
  /** Probed by the runner before `run`; an unusable prerequisite is a SKIP. */
  requires?: "docker";
  run(context: HarnessContext): CheckResult | Promise<CheckResult>;
}

export interface CheckRecord extends CheckOutcome {
  id: string;
  title: string;
  ms: number;
}

export interface Verdict {
  results: CheckRecord[];
  ok: boolean;
  partial: string[];
}
