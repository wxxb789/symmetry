import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import { GENERATED_DIR, ROOT_DIR, readJson, type JsonRecord } from "./lib/contracts.ts";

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
    control_events?: Array<{ event: string }>;
  }>;
}

const ROUTER = path.join(ROOT_DIR, "control", "lib", "symmetry_control_web", "router.ex");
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

export const parseRouter = (source: string): HttpEntry[] => {
  const normalized = source.replace(/,\s*\n\s*/g, ", ");
  const lines = normalized.split("\n");
  const stack: Array<{ prefix: string; pipes: string[] }> = [];
  let prefix = "";
  let pipes: string[] = [];
  const routes: HttpEntry[] = [];
  for (const line of lines) {
    const statement = line.trim();
    const scope = /^scope\s+"([^"]*)"/.exec(statement);
    if (scope !== null) {
      stack.push({ prefix, pipes });
      prefix = normalizePath(prefix + (scope[1] ?? ""));
      pipes = [];
      continue;
    }
    const pipe = /^pipe_through\s+\[(.*?)\]/.exec(statement) ?? /^pipe_through\s+(:?[a-z_]+)/.exec(statement);
    if (pipe !== null) {
      pipes = [...pipe[1] ?? "", ...(pipe[2] ?? "")].join(" ").match(/:([a-z_]+)/g)?.map((entry) => entry.slice(1)) ?? [];
      continue;
    }
    if (statement === "end") {
      const previous = stack.pop();
      if (previous !== undefined) {
        prefix = previous.prefix;
        pipes = previous.pipes;
      }
      continue;
    }
    const route = /^(get|post|put|patch|delete)\s+"([^"]+)"/.exec(statement);
    if (route !== null) {
      routes.push({ method: (route[1] ?? "").toUpperCase(), path: normalizePath(prefix + (route[2] ?? "")) });
    }
  }
  return routes;
};

const stringsIn = (source: string, pattern: RegExp): string[] =>
  [...source.matchAll(pattern)].map((match) => match[1] ?? "").filter((value) => value.length > 0);

export interface ChannelContract {
  topic: string;
  inbound: string[];
  outbound: string[];
  replies: string[];
  controlEvents: string[];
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
  if (/\{:reply,\s*error\(|\{:error,\s*%\{/.test(source)) replies.add("error");
  const controlEvents = source.includes('"disconnect"') ? ["disconnect"] : [];
  return {
    topic,
    inbound: [...inbound].sort(),
    outbound: [...outbound].sort(),
    replies: [...replies].sort(),
    controlEvents,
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
  const router = parseRouter(fs.readFileSync(ROUTER, "utf8"));
  const manifestRoutes = manifest.http.map((entry) => `${entry.method} ${entry.path}`).sort();
  const routerRoutes = router.map((entry) => `${entry.method} ${entry.path}`).sort();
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
    for (const direction of ["inbound", "outbound", "replies"] as const) {
      const actual = (declared[direction] ?? []).map((entry) => entry.event);
      const diff = sameSet(expected[direction], actual);
      for (const event of diff.missing) problems.push(`${name}.${direction}: ${event} missing from protocol-manifest.json`);
      for (const event of diff.extra) problems.push(`${name}.${direction}: ${event} has no implementation`);
    }
    const actualControl = (declared.control_events ?? []).map((entry) => entry.event);
    const controlDiff = sameSet(expected.controlEvents, actualControl);
    for (const event of controlDiff.missing) problems.push(`${name}.control_events: ${event} missing from protocol-manifest.json`);
    for (const event of controlDiff.extra) problems.push(`${name}.control_events: ${event} has no implementation`);
  }

  if (router.some((entry) => entry.path === "/api/v2/runs/{run_id}/events")) {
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
