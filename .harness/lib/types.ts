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
  /** Redirect a producer's primary output to an artifact instead of capturing diagnostic text. */
  outputFile?: string;
  platform?: NodeJS.Platform;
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
  optional?: boolean;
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
