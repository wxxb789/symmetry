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
  pipe_through?: string[];
}

interface ManifestHttpEntry extends HttpEntry {
  id?: string;
  request_schema?: string | null;
  body_cap_bytes?: number;
  decompressed_body_cap_bytes?: number;
  protocol_version_required?: boolean;
  credential?: string;
  parameters?: Array<{ in: string; name: string; required?: boolean; schema?: string | null }>;
  responses?: Array<{ status: number; schema?: string }>;
}

interface Manifest extends JsonRecord {
  http: ManifestHttpEntry[];
  channels: Array<{
    topic: string;
    producer?: string;
    inbound_producers?: Record<string, string>;
    inbound_credentials?: Record<string, string>;
    inbound: Array<{ event: string }>;
    inbound_replies?: Record<string, string>;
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
      const { method, path: routePath, pipe_through: pipeThrough } = entry as Record<string, unknown>;
      if (typeof method !== "string" || typeof routePath !== "string") return [];
      const pipes = Array.isArray(pipeThrough) ? pipeThrough.filter((p): p is string => typeof p === "string") : undefined;
      return [{ method, path: normalizePath(routePath), ...(pipes ? { pipe_through: pipes } : {}) }];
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
  const perEventReplies = source.includes("reply_ok(") || source.includes("assert_inbound_reply");
  if (!perEventReplies && /\{:reply,\s*:ok|\{:reply,\s*\{:ok/.test(source)) replies.add("ok");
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
  const compiled = compiledRoutes();
  const routerRoutes = compiled.map((entry) => `${entry.method} ${entry.path}`).sort();
  const routerByKey = new Map(compiled.map((entry) => [`${entry.method} ${entry.path}`, entry]));
  const manifestRoutes = manifest.http.map((entry) => `${entry.method} ${entry.path}`).sort();
  const routeDiff = sameSet(routerRoutes, manifestRoutes);
  for (const route of routeDiff.missing) problems.push(`router route missing from protocol-manifest.json: ${route}`);
  for (const route of routeDiff.extra) problems.push(`protocol-manifest.json has an undocumented route: ${route}`);

  // Verify per-operation contract metadata against compiled router pipelines and
  // runtime invariants so body caps, status codes, protocol-version rules, and
  // credential classes cannot silently drift again.
  const ingressSource = fs.readFileSync(path.join(ROOT_DIR, "control", "lib", "symmetry_control_web", "ingress.ex"), "utf8");
  if (!ingressSource.includes("Protocol.operation_for") || !ingressSource.includes("body_cap_bytes")) {
    problems.push("Ingress must derive per-route body caps from protocol-manifest.json (Protocol.operation_for / body_cap_bytes)");
  }
  for (const entry of manifest.http) {
    const key = `${entry.method} ${entry.path}`;
    const responses = entry.responses ?? [];
    if (responses.length === 0) {
      problems.push(`${key}: declares no HTTP response statuses in protocol-manifest.json`);
    }
    for (const resp of responses) {
      if (!Number.isInteger(resp.status) || resp.status < 100 || resp.status > 599) {
        problems.push(`${key}: invalid declared HTTP status ${String(resp.status)}`);
      }
    }
    if (entry.body_cap_bytes !== undefined) {
      const minCap = typeof entry.request_schema === "string" && entry.request_schema.length > 0 ? 1 : 0;
      if (!Number.isInteger(entry.body_cap_bytes) || entry.body_cap_bytes < minCap) {
        problems.push(`${key}: invalid body_cap_bytes ${String(entry.body_cap_bytes)}`);
      }
    }
    if (
      entry.decompressed_body_cap_bytes !== undefined &&
      entry.body_cap_bytes !== undefined &&
      entry.decompressed_body_cap_bytes < entry.body_cap_bytes
    ) {
      problems.push(`${key}: decompressed_body_cap_bytes < body_cap_bytes`);
    }
    const route = routerByKey.get(key);
    const pipes = route?.pipe_through ?? [];
    const isApiRoute = entry.path.startsWith("/api/v2/") && !entry.path.startsWith("/api/v2/webhooks/");
    const hasProtocolPlug = pipes.some((p) => p === "api" || p === "api_public" || p === "api_auth" || p === "api_mcp");
    if (isApiRoute && hasProtocolPlug && entry.protocol_version_required !== true) {
      problems.push(`${key}: API route through ${pipes.join(",")} must declare protocol_version_required: true`);
    }
    const authPipes = new Set([
      "user_session",
      "user_session_privileged",
      "instance_token_privileged",
      "run_credential",
      "mcp_credential",
    ]);
    const routeAuthPipe = pipes.find((p) => authPipes.has(p));
    if (routeAuthPipe === undefined && pipes.includes("api") && !entry.path.startsWith("/api/v2/webhooks/")) {
      if (entry.credential !== "none" && entry.credential !== "browser_or_none") {
        problems.push(`${key}: unauthenticated pipeline [${pipes.join(",")}] conflicts with credential ${String(entry.credential)}`);
      }
    } else if (routeAuthPipe === "instance_token_privileged" && entry.credential !== "instance_token_privileged" && entry.credential !== "instance_token") {
      problems.push(`${key}: pipeline ${routeAuthPipe} conflicts with credential ${String(entry.credential)}`);
    } else if (routeAuthPipe === "run_credential" && entry.credential !== "run_or_instance_token") {
      problems.push(`${key}: pipeline ${routeAuthPipe} conflicts with credential ${String(entry.credential)}`);
    } else if (routeAuthPipe === "mcp_credential" && entry.credential !== "mcp_token") {
      problems.push(`${key}: pipeline ${routeAuthPipe} conflicts with credential ${String(entry.credential)}`);
    } else if ((routeAuthPipe === "user_session" || routeAuthPipe === "user_session_privileged") && !String(entry.credential).startsWith("user_session")) {
      problems.push(`${key}: pipeline ${routeAuthPipe} conflicts with credential ${String(entry.credential)}`);
    }
    for (const p of entry.parameters ?? []) {
      if (p.name.length === 0) problems.push(`${key}: empty parameter name`);
    }
  }

  // Ensure Go daemon HTTP client never skips response schema validation on typed endpoints.
  const goControlDir = path.join(ROOT_DIR, "daemon", "internal", "control");
  for (const goFile of ["client.go", "automation.go", "worktree.go"]) {
    const src = fs.readFileSync(path.join(goControlDir, goFile), "utf8");
    const matches = [...src.matchAll(/doJSON\([^,]+,\s*[^,]+,\s*[^,]+,\s*[^,]+,\s*""\s*,/g)];
    if (matches.length > 0) {
      problems.push(`daemon/internal/control/${goFile}: ${String(matches.length)} doJSON call(s) pass empty response schemaName`);
    }
  }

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
    if (name === "workroom") {
      const inboundProducers = declared.inbound_producers ?? {};
      for (const ev of declared.inbound ?? []) {
        if (inboundProducers[ev.event] === undefined) {
          problems.push(`workroom.inbound_producers: missing producer declaration for ${ev.event}`);
        }
      }
      const inboundCredentials = declared.inbound_credentials ?? {};
      const inboundReplies = declared.inbound_replies ?? {};
      const inboundEvents = new Set((declared.inbound ?? []).map((entry) => entry.event));
      for (const event of inboundEvents) {
        if (typeof inboundReplies[event] !== "string" || inboundReplies[event] === "") {
          problems.push(`workroom.inbound_replies: ${event} must bind exactly one reply model`);
        }
      }
      for (const event of Object.keys(inboundReplies)) {
        if (!inboundEvents.has(event)) {
          problems.push(`workroom.inbound_replies: ${event} has no inbound event`);
        }
      }
      for (const retired of ["run:turn_started", "run:diff_update", "take_driver", "pause_takeover", "switch_agent", "redact_event", "room:get_switch"]) {
        if (inboundEvents.has(retired)) problems.push(`workroom.inbound: retired event ${retired} is still declared`);
        if (inboundProducers[retired] !== undefined) problems.push(`workroom.inbound_producers: retired event ${retired} is still declared`);
        if (inboundCredentials[retired] !== undefined) problems.push(`workroom.inbound_credentials: retired event ${retired} is still declared`);
      }
      if ((declared.outbound ?? []).some((entry) => entry.event === "room:diff_updated")) {
        problems.push("workroom.outbound: retired event room:diff_updated is still declared");
      }
    }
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
