// Process execution shared by the gate, contracts scripts, the E2E harness and the root scripts.
// The references keep it typecheckable under each importer's tsconfig.
/// <reference lib="es2024.promise" />
/// <reference path="./bun.d.ts" />
import { accessSync, closeSync, constants as fsConstants, mkdtempSync, openSync, readdirSync, readFileSync, readSync, realpathSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import type { HarnessContext, ProcessResult, RunOptions } from "./types.ts";

const DEFAULT_PATHEXT = ".COM;.EXE;.BAT;.CMD";
const BATCH_METACHARACTERS = /[\u0000\r\n&|<>^%"!()]/;
const SIGNALS = ["SIGINT", "SIGTERM"] as const;

export class MissingToolError extends Error {
  readonly command: string;
  constructor(command: string) {
    super(`command not found: ${command}`);
    this.name = "MissingToolError";
    this.command = command;
  }
}

export class TimeoutError extends Error {
  readonly result: ProcessResult;
  constructor(result: ProcessResult, timeoutMs: number) {
    super(`timed out after ${timeoutMs}ms: ${result.command} ${result.args.join(" ")}`);
    this.name = "TimeoutError";
    this.result = result;
  }
}

export class ProcessFailure extends Error {
  readonly result: ProcessResult;
  constructor(result: ProcessResult, label = "") {
    const cmd = [result.command, ...result.args].join(" ");
    const out = [tail(result.stdout.trim(), 4000), tail(result.stderr.trim(), 4000)].filter(Boolean).join("\n");
    super(`${label ? `${label}: ` : ""}${cmd} exited ${result.code}${result.signal ? ` (signal ${result.signal})` : ""}${out ? `\n${out}` : ""}`);
    this.name = "ProcessFailure";
    this.result = result;
  }
}

export function tail(value: unknown, limit = 4000): string {
  const s = String(value ?? "");
  return s.length <= limit ? s : s.slice(s.length - limit);
}

export function normalizeNewlines(value: unknown): string {
  return String(value ?? "").replace(/\r\n/g, "\n");
}

function envValue(env: NodeJS.ProcessEnv, key: string, platform: NodeJS.Platform): string | undefined {
  if (Object.hasOwn(env, key)) return env[key];
  const target = key.toLowerCase();
  let found: string | undefined;
  for (const [name, entry] of Object.entries(env)) {
    if (name.toLowerCase() === target) found = entry;
  }
  return found ?? (platform === "win32" && key === "PATH" ? (env.Path ?? env.path) : undefined);
}

export function mergeEnv(base: NodeJS.ProcessEnv, overlay: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv {
  const merged: NodeJS.ProcessEnv = { ...base };
  for (const [key, value] of Object.entries(overlay)) {
    for (const existing of Object.keys(merged)) {
      if (existing.toLowerCase() === key.toLowerCase() && (value === undefined || existing !== key)) delete merged[existing];
    }
    if (value !== undefined) merged[key] = value;
  }
  return merged;
}

export function splitPathList(value: unknown, platform: NodeJS.Platform = process.platform): string[] {
  return String(value ?? "").split(platform === "win32" ? ";" : ":").map((e) => e.trim().replace(/^"(.*)"$/, "$1")).filter(Boolean);
}

export function pathExtensions(env: NodeJS.ProcessEnv, platform: NodeJS.Platform = process.platform): string[] {
  if (platform !== "win32") return [];
  const raw = envValue(env, "PATHEXT", platform) ?? DEFAULT_PATHEXT;
  const exts = [...new Set(splitPathList(raw, platform).map((e) => (e.startsWith(".") ? e : `.${e}`)))];
  return exts.length > 0 ? exts : splitPathList(DEFAULT_PATHEXT, platform);
}

export function commandCandidates(
  command: string,
  { platform = process.platform, pathext = [] }: { platform?: NodeJS.Platform; pathext?: readonly string[] } = {},
): string[] {
  if (platform !== "win32") return [command];
  const exts = pathext.length > 0 ? pathext : splitPathList(DEFAULT_PATHEXT, platform);
  const ext = path.win32.extname(command).toLowerCase();
  return ext && exts.some((e) => e.toLowerCase() === ext) ? [command] : exts.map((e) => command + e);
}

export function assertBatchArgs(command: string, args: readonly string[], executable?: string): void {
  if (executable !== undefined && BATCH_METACHARACTERS.test(executable)) {
    throw new Error(`${command}: refusing to pass shell metacharacter in executable path ${JSON.stringify(executable)}`);
  }
  for (const arg of args) {
    if (BATCH_METACHARACTERS.test(arg)) {
      throw new Error(`${command}: refusing to pass shell metacharacter in argument ${JSON.stringify(arg)}`);
    }
  }
}

export function quoteCmdArgument(value: string): string {
  if (value.length === 0 || /[\s,;=]/.test(value)) return `"${value.replaceAll('"', '""')}"`;
  return value.length > 0 && /^[A-Za-z0-9_@+.:/\\-]+$/.test(value) ? value : `"${value.replaceAll('"', '""')}"`;
}

export function comspecFromEnv(env: NodeJS.ProcessEnv, platform: NodeJS.Platform = process.platform): string {
  return envValue(env, "ComSpec", platform) || "cmd.exe";
}

function isExecutableFile(file: string, platform: NodeJS.Platform): boolean {
  try {
    if (!statSync(file).isFile()) return false;
    if (platform !== "win32") accessSync(file, fsConstants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export function resolveExecutable(
  command: string,
  { env = process.env, platform = process.platform, cwd = process.cwd() }: { env?: NodeJS.ProcessEnv; platform?: NodeJS.Platform; cwd?: string } = {},
): string {
  if (typeof command !== "string" || command.length === 0) throw new MissingToolError(String(command));
  const cleanPath = splitPathList(envValue(env, "PATH", platform) ?? "", platform).join(platform === "win32" ? ";" : ":");
  const hasSep = platform === "win32" ? /[\\/]/.test(command) : command.includes("/");
  const canonical = (file: string): string => {
    if (platform !== "win32") return file;
    try { return realpathSync.native(file); } catch { return file; }
  };
  if (platform === process.platform && !(platform === "win32" && envValue(env, "PATHEXT", platform) !== undefined)) {
    const hit = Bun.which(command, hasSep || path.isAbsolute(command) ? { cwd } : { PATH: cleanPath });
    if (hit && isExecutableFile(hit, platform)) return canonical(hit);
  }
  const pathext = pathExtensions(env, platform);
  const dirs = hasSep || path.isAbsolute(command) ? [cwd] : splitPathList(cleanPath, platform);
  for (const dir of dirs) {
    for (const candidate of commandCandidates(command, { platform, pathext })) {
      const full = dir ? path.resolve(dir, candidate) : path.resolve(candidate);
      if (isExecutableFile(full, platform)) return canonical(full);
    }
  }
  throw new MissingToolError(command);
}

/** Process groups of every descendant of `root` (Linux `/proc` walk; empty where it is absent). */
function descendantGroups(root: number): number[] {
  const children = new Map<number, Array<{ pid: number; group: number }>>();
  let entries: string[];
  try { entries = readdirSync("/proc"); } catch { return []; }
  for (const entry of entries) {
    if (!/^\d+$/.test(entry)) continue;
    try {
      // `pid (comm) state ppid pgrp ...`; comm may itself contain spaces and parentheses.
      const stat = readFileSync(`/proc/${entry}/stat`, "utf8");
      const fields = stat.slice(stat.lastIndexOf(")") + 2).split(" ");
      const parent = Number(fields[1]);
      children.set(parent, [...(children.get(parent) ?? []), { pid: Number(entry), group: Number(fields[2]) }]);
    } catch { /* exited while listing */ }
  }
  const found = [...(children.get(root) ?? [])];
  for (let index = 0; index < found.length; index += 1) found.push(...(children.get(found[index]?.pid ?? 0) ?? []));
  return found.map((child) => child.group);
}

function killTree(pid: number, platform: NodeJS.Platform, env: NodeJS.ProcessEnv, signal: NodeJS.Signals = "SIGKILL"): void {
  if (platform === "win32") {
    try {
      Bun.spawnSync([Bun.which("taskkill") ?? "taskkill", "/PID", String(pid), "/T", "/F"], {
        env, stdin: "ignore", stdout: "ignore", stderr: "ignore", windowsHide: true,
      });
    } catch { /* fall back below */ }
    try { process.kill(pid, signal); } catch { /* already exited */ }
    return;
  }
  // The child leads its own group; one that itself ran commands through this module left them in
  // further groups. Each group is signalled once, so no process sees a second SIGINT. Listed before
  // the first kill: a dead parent's children are reparented and no longer traceable.
  for (const group of new Set([pid, ...descendantGroups(pid)])) {
    try { process.kill(-group, signal); } catch { /* group already gone */ }
  }
}

/** Copies what the child appended to its output files since the previous call. */
function echoer(sources: ReadonlyArray<readonly [file: string, sink: NodeJS.WriteStream]>): () => void {
  const offsets = sources.map(() => 0);
  const chunk = new Uint8Array(65536);
  return () => {
    for (const [index, [file, sink]] of sources.entries()) {
      let descriptor: number;
      try { descriptor = openSync(file, "r"); } catch { continue; }
      try {
        for (let read; (read = readSync(descriptor, chunk, 0, chunk.length, offsets[index] ?? 0)) > 0;) {
          sink.write(chunk.slice(0, read));
          offsets[index] = (offsets[index] ?? 0) + read;
        }
      } finally {
        closeSync(descriptor);
      }
    }
  };
}

async function readTailBounded(filePath: string, maxBytes: number): Promise<string> {
  const file = Bun.file(filePath);
  if (file.size === 0) return "";
  return normalizeNewlines(await file.slice(Math.max(0, file.size - maxBytes), file.size).text());
}

export async function runProcess(command: string, args: readonly string[] = [], options: RunOptions = {}): Promise<ProcessResult> {
  const platform = options.platform ?? process.platform;
  const env = mergeEnv(process.env, options.env ?? {});
  const cwd = options.cwd ?? process.cwd();
  const timeoutMs = options.timeoutMs ?? 600000;
  const maxOutputBytes = options.maxOutputBytes ?? 1048576;
  const executable = resolveExecutable(command, { env, platform, cwd });

  let argv: string[] = [executable, ...args];
  let verbatim = false;
  if (platform === "win32" && /\.(?:cmd|bat)$/i.test(executable)) {
    assertBatchArgs(command, args, executable);
    const comspec = resolveExecutable(comspecFromEnv(env, platform), { env, platform, cwd });
    argv = [comspec, "/d", "/s", "/c", `"${[executable, ...args].map(quoteCmdArgument).join(" ")}"`];
    verbatim = true;
  }

  const startedAt = Date.now();
  let timedOut = false;
  let aborted = false;
  let onAbort: (() => void) | undefined;
  let stdioDir: string | undefined;
  let timer: NodeJS.Timeout | undefined;
  let echoTimer: NodeJS.Timeout | undefined;
  const listeners = new Map<(typeof SIGNALS)[number], () => void>();
  const cleanupSignals = (): void => {
    for (const [sig, fn] of listeners) process.removeListener(sig, fn);
    listeners.clear();
  };

  try {
    stdioDir = mkdtempSync(path.join(tmpdir(), "symmetry-proc-"));
    const stdoutPath = options.outputFile ?? path.join(stdioDir, "stdout.log");
    const stderrPath = path.join(stdioDir, "stderr.log");
    let stdin: "ignore" | Bun.FileBlob = "ignore";
    if (options.input !== undefined) {
      const stdinPath = path.join(stdioDir, "stdin");
      writeFileSync(stdinPath, options.input);
      stdin = Bun.file(stdinPath);
    }
    const child = Bun.spawn(argv, {
      cwd, env, stdin, stdout: Bun.file(stdoutPath), stderr: Bun.file(stderrPath),
      windowsHide: true, windowsVerbatimArguments: verbatim, detached: platform !== "win32",
    });

    let echo: (() => void) | undefined;
    if (options.echo) {
      echo = echoer([[stdoutPath, process.stdout], [stderrPath, process.stderr]]);
      echoTimer = setInterval(echo, 100);
    }

    for (const sig of SIGNALS) {
      const fn = (): void => {
        killTree(child.pid, platform, env, sig);
        cleanupSignals();
        // Another listener (a concurrent run, or the application's own teardown) owns the exit.
        if (process.listenerCount(sig) > 0) return;
        try { process.kill(process.pid, sig); } catch { process.exitCode = sig === "SIGINT" ? 130 : 143; }
      };
      listeners.set(sig, fn);
      process.once(sig, fn);
    }

    const deadline = Promise.withResolvers<number | null>();
    const terminate = (): void => {
      killTree(child.pid, platform, env);
      setTimeout(() => deadline.resolve(null), 1500).unref();
    };
    timer = setTimeout(() => {
      timedOut = true;
      terminate();
    }, timeoutMs);
    timer.unref();
    onAbort = (): void => {
      aborted = true;
      terminate();
    };
    if (options.signal?.aborted) onAbort();
    else options.signal?.addEventListener("abort", onAbort, { once: true });

    const code = await Promise.race([child.exited, deadline.promise]);
    clearTimeout(timer);
    cleanupSignals();
    clearInterval(echoTimer);
    echo?.();
    const [stdout, stderr] = await Promise.all([
      options.outputFile === undefined || code !== 0 ? readTailBounded(stdoutPath, maxOutputBytes) : "",
      readTailBounded(stderrPath, maxOutputBytes),
    ]);
    const result: ProcessResult = {
      command, args: [...args], code: timedOut || aborted ? null : code,
      signal: child.signalCode ?? (timedOut || aborted ? "SIGKILL" : null),
      stdout, stderr, timedOut, durationMs: Date.now() - startedAt,
    };
    if (timedOut) throw new TimeoutError(result, timeoutMs);
    return result;
  } finally {
    clearTimeout(timer);
    clearInterval(echoTimer);
    cleanupSignals();
    if (onAbort) options.signal?.removeEventListener("abort", onAbort);
    if (stdioDir !== undefined) {
      try { rmSync(stdioDir, { recursive: true, force: true }); } catch { /* best-effort */ }
    }
  }
}

export function assertOk(result: ProcessResult, label = ""): ProcessResult {
  if (result.timedOut) throw new TimeoutError(result, result.durationMs);
  if (result.code !== 0) throw new ProcessFailure(result, label);
  return result;
}

export function makeContext(
  root: string,
  { env, platform = process.platform, groups = {} }: { env?: NodeJS.ProcessEnv; platform?: NodeJS.Platform; groups?: Record<string, readonly string[]> } = {},
): HarnessContext {
  const baseEnv = mergeEnv(process.env, env ?? {});
  let node = process.execPath;
  try { node = resolveExecutable("node", { env: baseEnv, platform }); } catch { /* fall back to bun */ }
  return {
    root, env: baseEnv, platform, groups, node,
    run(command, args = [], options = {}) {
      return runProcess(command, args, { cwd: root, platform, ...options, env: mergeEnv(baseEnv, options.env ?? {}) });
    },
  };
}
