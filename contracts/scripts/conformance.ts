import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { spawnSync } from "node:child_process";
import { GENERATED_DIR, ROOT_DIR, readJson, type JsonRecord } from "./lib/contracts.ts";
import { envWithout, shellQuote } from "./lib/process.ts";

interface HttpEntry {
  method: string;
  path: string;
}

interface Manifest extends JsonRecord {
  http: HttpEntry[];
  channels: Array<{
    topic: string;
    inbound: Array<{ event: string }>;
    outbound: Array<{ event: string }>;
    replies: Array<{ event: string }>;
    control_events?: Array<{ event: string; value: string }>;
  }>;
}

const CONTROL_DIR = path.join(ROOT_DIR, "control");
const ELIXIR_CHECK = path.join(ROOT_DIR, "contracts", "scripts", "elixir_check.exs");
const CHANNELS = {
  workroom: path.join(ROOT_DIR, "control", "lib", "symmetry_control_web", "workroom_channel.ex"),
  fleet: path.join(ROOT_DIR, "control", "lib", "symmetry_control_web", "fleet_channel.ex"),
  session: path.join(ROOT_DIR, "control", "lib", "symmetry_control_web", "session_channel.ex"),
} as const;

const normalizePath = (value: string): string => {
  let result = value.replace(/\/+/g, "/");
  result = result.replace(/:([a-z_]+)/g, "{$1}");
  result = result.replace(/\/\*([a-z_]+)/g, "/{$1}");
  return result;
};

/**
 * The compiled `SymmetryControlWeb.Router` is the route ground truth: Elixir's own route
 * table cannot drift from a line-by-line transcription of `router.ex` the way a regex can.
 */
export const compiledRoutes = (): HttpEntry[] => {
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "symmetry-routes-"));
  const dump = path.join(scratch, "routes.json");
  try {
    const command = process.env["SYMMETRY_MIX"] ?? "mix";
    const args = ["run", "--no-start", ELIXIR_CHECK];
    const env = envWithout(["GOROOT"], { SYMMETRY_ROUTE_DUMP: dump });
    const result =
      process.platform === "win32"
        ? spawnSync(`${shellQuote(command)} ${args.map(shellQuote).join(" ")}`, { cwd: CONTROL_DIR, env, shell: true, encoding: "utf8" })
        : spawnSync(command, args, { cwd: CONTROL_DIR, env, encoding: "utf8" });
    if (result.error !== undefined) throw new Error(`elixir route dump failed to start: ${result.error.message}`);
    if (result.status !== 0) throw new Error(`elixir route dump failed (${String(result.status)}):\n${result.stderr ?? ""}`);
    const parsed: unknown = JSON.parse(fs.readFileSync(dump, "utf8"));
    if (!Array.isArray(parsed)) throw new Error("elixir route dump is not a JSON array");
    const routes = parsed.flatMap((entry: unknown): HttpEntry[] => {
      if (typeof entry !== "object" || entry === null || Array.isArray(entry)) return [];
      const { method, path: routePath } = entry as Record<string, unknown>;
      return typeof method === "string" && typeof routePath === "string" ? [{ method, path: normalizePath(routePath) }] : [];
    });
    if (routes.length === 0) throw new Error("elixir route dump is empty");
    return routes;
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }
};

const stringsIn = (source: string, pattern: RegExp): string[] =>
  [...source.matchAll(pattern)].map((match) => match[1] ?? "").filter((value) => value.length > 0);

export interface ChannelContract {
  topic: string;
  inbound: string[];
  outbound: string[];
  replies: string[];
  /** Control events the channel handles from its socket topic. */
  controlEvents: string[];
  /** Events the channel pushes to the client, the source of a control event's wire value. */
  pushedEvents: Set<string>;
}

export const parseChannel = (source: string): ChannelContract => {
  const topic = /def join\("([^"]+):"/.exec(source)?.[1] ?? "";
  const inbound = new Set<string>([
    ...stringsIn(source, /defp dispatch\("([^"]+)"/g),
    ...stringsIn(source, /def handle_in\("([^"]+)"/g),
  ]);
  const intercepted = [...source.matchAll(/intercept\(\[([\s\S]*?)\]\)/g)]
    .flatMap((match) => stringsIn(match[1] ?? "", /"([^"]+)"/g));
  const pushed = stringsIn(source, /push\([^,]+,\s*"([^"]+)"/g);
  const handled = stringsIn(source, /def handle_out\("([^"]+)"/g);
  const outbound = new Set<string>([...intercepted, ...pushed, ...handled]);
  if (source.includes("SymmetryControlWeb.Presence")) outbound.add("presence_diff");
  const replies = new Set<string>();
  if (/def join\(/.test(source) && !/\{:ok,\s*socket\}/.test(source)) replies.add("join_reply");
  if (/\{:reply,\s*:ok|\{:reply,\s*\{:ok/.test(source)) replies.add("ok");
  if (/\{:reply,\s*(?:error|WireErrors[.]channel_error)\(|\{:error,\s*(?:%\{|rejection|envelope)/.test(source)) {
    replies.add("error");
  }
  const controlEvents = new Set(stringsIn(source, /%[A-Za-z0-9_.]*Broadcast\{event: "([^"]+)"/g));
  return {
    topic,
    inbound: [...inbound].sort(),
    outbound: [...outbound].sort(),
    replies: [...replies].sort(),
    controlEvents: [...controlEvents].sort(),
    pushedEvents: new Set(pushed),
  };
};

const sameSet = (expected: readonly string[], actual: readonly string[]): { missing: string[]; extra: string[] } => {
  const expectedSet = new Set(expected);
  const actualSet = new Set(actual);
  return {
    missing: [...expectedSet].filter((entry) => !actualSet.has(entry)).sort(),
    extra: [...actualSet].filter((entry) => !expectedSet.has(entry)).sort(),
  };
};

export interface ConformanceResult {
  routes: number;
  channels: number;
  problems: string[];
}

export const runConformance = (manifest: Manifest): ConformanceResult => {
  const problems: string[] = [];
  const routerRoutes = compiledRoutes().map((entry) => `${entry.method} ${entry.path}`).sort();
  const manifestRoutes = manifest.http.map((entry) => `${entry.method} ${entry.path}`).sort();
  const routeDiff = sameSet(routerRoutes, manifestRoutes);
  for (const route of routeDiff.missing) problems.push(`router route missing from protocol-manifest.json: ${route}`);
  for (const route of routeDiff.extra) problems.push(`protocol-manifest.json has an undocumented route: ${route}`);

  const expectedChannels: Record<string, ChannelContract> = {
    workroom: parseChannel(fs.readFileSync(CHANNELS.workroom, "utf8")),
    fleet: parseChannel(fs.readFileSync(CHANNELS.fleet, "utf8")),
    session: parseChannel(fs.readFileSync(CHANNELS.session, "utf8")),
  };
  for (const [name, expected] of Object.entries(expectedChannels)) {
    const declared = manifest.channels.find((channel) => channel.topic === `${expected.topic}:*`);
    if (declared === undefined) {
      problems.push(`channel ${name} (${expected.topic}:*) is missing from protocol-manifest.json`);
      continue;
    }
    for (const direction of ["inbound", "replies"] as const) {
      const actual = (declared[direction] ?? []).map((entry) => entry.event);
      const diff = sameSet(expected[direction], actual);
      for (const event of diff.missing) problems.push(`${name}.${direction}: ${event} missing from protocol-manifest.json`);
      for (const event of diff.extra) problems.push(`${name}.${direction}: ${event} has no implementation`);
    }

    const controls = declared.control_events ?? [];
    const controlValues = new Set(controls.map((entry) => entry.value));
    // A control event closes the socket; it is not an outbound business frame with a schema.
    const outboundDiff = sameSet(
      expected.outbound.filter((event) => !controlValues.has(event)),
      (declared.outbound ?? []).map((entry) => entry.event),
    );
    for (const event of outboundDiff.missing) problems.push(`${name}.outbound: ${event} missing from protocol-manifest.json`);
    for (const event of outboundDiff.extra) problems.push(`${name}.outbound: ${event} has no implementation`);

    const controlDiff = sameSet(expected.controlEvents, controls.map((entry) => entry.event));
    for (const event of controlDiff.missing) problems.push(`${name}.control_events: ${event} missing from protocol-manifest.json`);
    for (const event of controlDiff.extra) problems.push(`${name}.control_events: ${event} has no implementation`);
    for (const control of controls) {
      if (control.value.length === 0) {
        problems.push(`${name}.control_events: ${control.event} declares an empty wire value`);
        continue;
      }
      if (control.value !== control.event && !expected.pushedEvents.has(control.value)) {
        problems.push(`${name}.control_events: ${control.event} value ${control.value} is never pushed to the client`);
      }
    }
  }

  if (routerRoutes.includes("POST /api/v2/runs/{run_id}/events")) {
    problems.push("dead route POST /api/v2/runs/{run_id}/events is still in router.ex");
  }
  if (manifest.http.some((entry) => entry.method === "POST" && entry.path === "/api/v2/runs/{run_id}/events")) {
    problems.push("dead route POST /api/v2/runs/{run_id}/events is still in protocol-manifest.json");
  }

  return { routes: routerRoutes.length, channels: Object.keys(expectedChannels).length, problems };
};

const main = (): void => {
  const manifest = readJson<Manifest>(path.join(GENERATED_DIR, "protocol-manifest.json"));
  const result = runConformance(manifest);
  if (result.problems.length > 0) {
    console.error("protocol conformance failed:");
    for (const problem of result.problems) console.error(`  ${problem}`);
    process.exit(1);
  }
  console.log(`protocol conformance ok: ${String(result.routes)} HTTP routes, ${String(result.channels)} channels`);
};

if (import.meta.main) main();
