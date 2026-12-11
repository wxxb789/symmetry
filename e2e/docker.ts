import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";

export interface CommandResult {
  readonly code: number;
  readonly stdout: string;
  readonly stderr: string;
}

export interface CommandOptions {
  readonly cwd?: string;
  readonly env?: NodeJS.ProcessEnv;
  readonly input?: string;
  readonly timeoutMs?: number;
}

const MAX_CAPTURED_CHARS = 2 * 1024 * 1024;

class OutputCapture {
  private readonly chunks: string[] = [];
  private size = 0;

  append(chunk: string): void {
    if (this.size >= MAX_CAPTURED_CHARS) return;
    this.chunks.push(chunk);
    this.size += chunk.length;
  }

  text(): string {
    return this.chunks.join("");
  }
}

/** One spawned child with bounded output capture and an optional deadline. */
export class RunningCommand {
  private readonly child: ChildProcessWithoutNullStreams;
  private readonly stdoutCapture = new OutputCapture();
  private readonly stderrCapture = new OutputCapture();
  private readonly completed: Promise<CommandResult>;
  private killed = false;

  constructor(command: string, args: readonly string[], options: CommandOptions) {
    this.child = spawn(command, [...args], {
      cwd: options.cwd,
      env: options.env,
      stdio: ["pipe", "pipe", "pipe"],
      windowsHide: true,
    });
    this.child.stdout.setEncoding("utf8");
    this.child.stderr.setEncoding("utf8");
    this.child.stdout.on("data", (chunk: string) => this.stdoutCapture.append(chunk));
    this.child.stderr.on("data", (chunk: string) => this.stderrCapture.append(chunk));

    const { promise, resolve } = Promise.withResolvers<CommandResult>();
    this.completed = promise;
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (options.timeoutMs !== undefined) {
      timer = setTimeout(() => {
        this.killed = true;
        this.child.kill("SIGKILL");
      }, options.timeoutMs);
    }
    this.child.on("error", (error) => {
      clearTimeout(timer);
      this.stderrCapture.append(`\nspawn error: ${String(error)}\n`);
      resolve({ code: -1, stdout: this.stdoutCapture.text(), stderr: this.stderrCapture.text() });
    });
    this.child.on("close", (code) => {
      clearTimeout(timer);
      resolve({
        code: code ?? (this.killed ? 137 : -1),
        stdout: this.stdoutCapture.text(),
        stderr: this.stderrCapture.text(),
      });
    });

    if (options.input !== undefined) this.child.stdin.end(options.input);
    else this.child.stdin.end();
  }

  wait(): Promise<CommandResult> {
    return this.completed;
  }

  stop(): void {
    if (this.child.exitCode === null && !this.killed) {
      this.killed = true;
      this.child.kill("SIGKILL");
    }
  }
}

export function startCommand(command: string, args: readonly string[], options: CommandOptions = {}): RunningCommand {
  return new RunningCommand(command, args, options);
}

export function runCommand(command: string, args: readonly string[], options: CommandOptions = {}): Promise<CommandResult> {
  return startCommand(command, args, options).wait();
}

export async function runChecked(command: string, args: readonly string[], options: CommandOptions = {}): Promise<CommandResult> {
  const result = await runCommand(command, args, options);
  if (result.code !== 0) {
    throw new Error(
      `command failed (${String(result.code)}): ${command} ${args.join(" ")}\n` +
        `--- stdout ---\n${result.stdout.trim()}\n--- stderr ---\n${result.stderr.trim()}`,
    );
  }
  return result;
}
