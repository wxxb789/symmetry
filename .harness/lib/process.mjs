import { spawn, spawnSync } from "node:child_process";
import { accessSync, constants as fsConstants, realpathSync, statSync } from "node:fs";
import path from "node:path";
import process from "node:process";

const DEFAULT_PATHEXT = ".COM;.EXE;.BAT;.CMD";
const BATCH_METACHARACTERS = /[\u0000\r\n&|<>^%"!()]/;
const SIGNALS = ["SIGINT", "SIGTERM"];

export class MissingToolError extends Error {
  constructor(command) {
    super(`command not found: ${command}`);
    this.name = "MissingToolError";
    this.command = command;
  }
}

export class TimeoutError extends Error {
  constructor(result, timeoutMs) {
    super(`timed out after ${timeoutMs}ms: ${result.command} ${result.args.join(" ")}`);
    this.name = "TimeoutError";
    this.result = result;
  }
}

export class ProcessFailure extends Error {
  constructor(result, label = "") {
    const commandLine = [result.command, ...result.args].join(" ");
    const output = tail(result.stderr.trim() || result.stdout.trim(), 4000);
    super(
      `${label ? `${label}: ` : ""}${commandLine} exited ${result.code}${result.signal ? ` (signal ${result.signal})` : ""}${
        output ? `\n${output}` : ""
      }`,
    );
    this.name = "ProcessFailure";
    this.result = result;
  }
}

export function tail(value, limit = 4000) {
  const text = String(value ?? "");
  return text.length <= limit ? text : text.slice(text.length - limit);
}

export function normalizeNewlines(value) {
  return String(value ?? "").replace(/\r\n/g, "\n");
}

export function mergeEnv(base, overlay = {}) {
  const merged = { ...base };
  for (const [key, value] of Object.entries(overlay)) {
    if (value === undefined) {
      for (const existing of Object.keys(merged)) {
        if (existing.toLowerCase() === key.toLowerCase()) delete merged[existing];
      }
      continue;
    }
    for (const existing of Object.keys(merged)) {
      if (existing !== key && existing.toLowerCase() === key.toLowerCase()) delete merged[existing];
    }
    merged[key] = value;
  }
  return merged;
}

export function splitPathList(value, platform = process.platform) {
  const delimiter = platform === "win32" ? ";" : ":";
  return String(value ?? "")
    .split(delimiter)
    .map((entry) => entry.trim())
    .map((entry) => entry.replace(/^"(.*)"$/, "$1"))
    .filter((entry) => entry.length > 0);
}

export function pathExtensions(env, platform = process.platform) {
  if (platform !== "win32") return [];
  const raw = envValue(env, "PATHEXT", platform) ?? DEFAULT_PATHEXT;
  const extensions = [];
  for (const entry of splitPathList(raw, platform)) {
    const extension = entry.startsWith(".") ? entry : `.${entry}`;
    if (!extensions.includes(extension)) extensions.push(extension);
  }
  return extensions.length > 0 ? extensions : splitPathList(DEFAULT_PATHEXT, platform);
}

export function commandCandidates(command, { platform = process.platform, pathext = [] } = {}) {
  if (platform !== "win32") return [command];
  const extensions = pathext.length > 0 ? pathext : splitPathList(DEFAULT_PATHEXT, platform);
  const extension = path.win32.extname(command).toLowerCase();
  if (extension && extensions.some((entry) => entry.toLowerCase() === extension)) return [command];
  return extensions.map((entry) => command + entry);
}

export function assertBatchArgs(command, args) {
  for (const argument of args) {
    if (BATCH_METACHARACTERS.test(argument)) {
      throw new Error(`${command}: refusing to pass shell metacharacter in argument ${JSON.stringify(argument)}`);
    }
  }
}

export function resolveExecutable(command, { env = process.env, platform = process.platform, cwd = process.cwd() } = {}) {
  if (typeof command !== "string" || command.length === 0) throw new MissingToolError(String(command));
  const pathext = pathExtensions(env, platform);
  const hasSeparator = platform === "win32" ? /[\\/]/.test(command) : command.includes("/");
  const resolveIn = (directory) => {
    for (const candidate of commandCandidates(command, { platform, pathext })) {
      const full = directory ? path.resolve(directory, candidate) : path.resolve(candidate);
      if (isExecutableFile(full, platform)) {
        if (platform !== "win32") return full;
        try {
          return realpathSync.native(full);
        } catch {
          return full;
        }
      }
    }
    return null;
  };
  if (hasSeparator || path.isAbsolute(command)) {
    const resolved = resolveIn(cwd);
    if (resolved) return resolved;
    throw new MissingToolError(command);
  }
  const searchPath = envValue(env, "PATH", platform) ?? "";
  for (const directory of splitPathList(searchPath, platform)) {
    const resolved = resolveIn(directory);
    if (resolved) return resolved;
  }
  throw new MissingToolError(command);
}

function envValue(env, key, platform) {
  if (Object.hasOwn(env, key)) return env[key];
  const target = key.toLowerCase();
  let value;
  for (const [name, entry] of Object.entries(env)) {
    if (name.toLowerCase() === target) value = entry;
  }
  if (value !== undefined) return value;
  if (platform === "win32" && key === "PATH") return env.Path ?? env.path;
  return undefined;
}

function isExecutableFile(file, platform) {
  try {
    if (!statSync(file).isFile()) return false;
    if (platform !== "win32") accessSync(file, fsConstants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export function quoteCmdArgument(value) {
  if (value.length > 0 && /^[A-Za-z0-9_@+.:/\\-]+$/.test(value)) return value;
  return `"${value.replaceAll('"', '""')}"`;
}

export function comspecFromEnv(env, platform = process.platform) {
  return envValue(env, "ComSpec", platform) || "cmd.exe";
}

function killTree(child, platform, env, signal = "SIGKILL") {
  if (platform === "win32") {
    let taskkill = "taskkill";
    try {
      taskkill = resolveExecutable("taskkill", { env, platform }) ?? taskkill;
    } catch {
      // Fall through to the bare command name.
    }
    try {
      spawnSync(taskkill, ["/PID", String(child.pid), "/T", "/F"], {
        env,
        stdio: "ignore",
        windowsHide: true,
      });
    } catch {
      // Fall back to terminating the direct child below.
    }
  } else {
    try {
      process.kill(-child.pid, signal);
    } catch {
      // The process group may already be gone.
    }
  }
  try {
    child.kill(signal);
  } catch {
    // The process may have exited between the timeout and the kill.
  }
}

export function runProcess(command, args = [], options = {}) {
  return new Promise((resolve, reject) => {
    const platform = options.platform ?? process.platform;
    const env = mergeEnv(process.env, options.env ?? {});
    const cwd = options.cwd ?? process.cwd();
    const timeoutMs = options.timeoutMs ?? 600000;
    const maxOutputBytes = options.maxOutputBytes ?? 1048576;
    let executable;
    try {
      executable = resolveExecutable(command, { env, platform, cwd });
    } catch (error) {
      reject(error);
      return;
    }

    let file = executable;
    let spawnArgs = [...args];
    let verbatim = false;
    if (platform === "win32" && /\.(?:cmd|bat)$/i.test(executable)) {
      try {
        assertBatchArgs(command, args);
      } catch (error) {
        reject(error);
        return;
      }
      const comspec = comspecFromEnv(env, platform);
      try {
        file = resolveExecutable(comspec, { env, platform, cwd });
      } catch (error) {
        reject(error);
        return;
      }
      const line = [executable, ...args].map(quoteCmdArgument).join(" ");
      spawnArgs = ["/d", "/s", "/c", `"${line}"`];
      verbatim = true;
    }

    const startedAt = Date.now();
    const child = spawn(file, spawnArgs, {
      cwd,
      env,
      stdio: ["ignore", "pipe", "pipe"],
      windowsHide: true,
      windowsVerbatimArguments: verbatim,
      detached: platform !== "win32",
    });

    let stdout = "";
    let stderr = "";
    let timedOut = false;
    let settled = false;
    let timer;
    const signalListeners = new Map();
    const cleanupSignalForwarding = () => {
      for (const [signal, listener] of signalListeners) process.removeListener(signal, listener);
      signalListeners.clear();
    };
    for (const signal of SIGNALS) {
      const listener = () => {
        killTree(child, platform, env, signal);
        cleanupSignalForwarding();
        try {
          process.kill(process.pid, signal);
        } catch {
          process.exitCode = signal === "SIGINT" ? 130 : 143;
        }
      };
      signalListeners.set(signal, listener);
      process.once(signal, listener);
    }
    const append = (current, chunk) => {
      const next = current + chunk;
      return next.length <= maxOutputBytes ? next : next.slice(next.length - maxOutputBytes);
    };
    const finish = (code, signal, error) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      cleanupSignalForwarding();
      const result = {
        command,
        args: [...args],
        code: timedOut ? null : code,
        signal: signal ?? null,
        stdout: normalizeNewlines(stdout),
        stderr: normalizeNewlines(stderr),
        timedOut,
        durationMs: Date.now() - startedAt,
      };
      if (error) reject(error instanceof Error ? error : new Error(String(error)));
      else if (timedOut) reject(new TimeoutError(result, timeoutMs));
      else resolve(result);
    };

    child.stdout.setEncoding("utf8");
    child.stderr.setEncoding("utf8");
    child.stdout.on("data", (chunk) => {
      stdout = append(stdout, chunk);
    });
    child.stderr.on("data", (chunk) => {
      stderr = append(stderr, chunk);
    });
    child.once("error", (error) => finish(null, null, error));
    child.once("close", (code, signal) => finish(code, signal));

    timer = setTimeout(() => {
      timedOut = true;
      killTree(child, platform, env);
      setTimeout(() => {
        child.stdout?.destroy();
        child.stderr?.destroy();
        finish(null, "SIGKILL");
      }, 1500).unref();
    }, timeoutMs);
    timer.unref?.();
  });
}

export function assertOk(result, label = "") {
  if (result.timedOut) throw new TimeoutError(result, result.durationMs);
  if (result.code !== 0) throw new ProcessFailure(result, label);
  return result;
}

export function makeContext(root, { env, platform = process.platform, groups } = {}) {
  const baseEnv = mergeEnv(process.env, env ?? {});
  const context = {
    root,
    env: baseEnv,
    platform,
    groups,
    node: process.execPath,
    run(command, args = [], options = {}) {
      return runProcess(command, args, {
        cwd: root,
        platform,
        ...options,
        env: mergeEnv(baseEnv, options.env ?? {}),
      });
    },
  };
  return context;
}
