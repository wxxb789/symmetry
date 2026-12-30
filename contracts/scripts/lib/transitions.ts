/// <reference path="../../../.harness/lib/bun.d.ts" />
import type { ProtocolManifest } from "./manifest.ts";

const HEADERS = ["Transition ID", "Surface", "Operation", "Durable key", "Replay", "From → to; guard and effect"] as const;
const SURFACES = ["daemon", "control", "local", "operator", "sql-only", "retired", "planned"] as const;
type Surface = (typeof SURFACES)[number];
interface Transition {
  surface: Surface;
  operation: string;
  key: string;
  replay: string;
}

const isSurface = (value: string): value is Surface => SURFACES.some((surface) => surface === value);

function parseTransitions(markdown: string): Record<string, Transition> {
  const transitions = new Map<string, Transition>();
  // Use the GFM parser for cells and escaped pipes. Only tables with the transition header count.
  const item = (text: string): string => `${JSON.stringify(text)},`;
  Bun.markdown.render(markdown, {
    th: item,
    td: item,
    tr: (cells) => `[${cells.slice(0, -1)}],`,
    table: (rows) => {
      const [header, ...body] = JSON.parse(`[${rows.slice(0, -1)}]`) as string[][];
      if (header?.[0] !== HEADERS[0]) return "";
      if (header.length !== HEADERS.length || !HEADERS.every((name, index) => header[index] === name)) {
        throw new Error("protocol.md: invalid transition table header");
      }
      for (const row of body) {
        const [id, surface, operation, key, replay, effect] = row;
        if (id === undefined || !/^[a-z][a-z0-9-]*$/.test(id) || transitions.has(id) ||
            surface === undefined || !isSurface(surface) || !operation || !key || !replay || !effect ||
            (surface === "daemon") === (operation === "—")) {
          throw new Error(`protocol.md: invalid or duplicate transition row: ${JSON.stringify(row)}`);
        }
        transitions.set(id, { surface, operation, key, replay });
      }
      return "";
    },
  });
  if (transitions.size === 0) throw new Error("protocol.md: no transition rows");
  return Object.fromEntries(transitions);
}

export function protocolTransitions(markdown: string, manifest: Pick<ProtocolManifest, "http" | "channels">): Record<string, Transition> {
  const transitions = parseTransitions(markdown);
  const matched = new Set<string>();
  const problems: string[] = [];

  function reconcile(operation: string, id: string | undefined, key: string | undefined): void {
    if (!id || !key) {
      problems.push(`${operation}: missing ${!id ? "x-transition" : "x-idempotency-key"}`);
      return;
    }
    const row = Object.hasOwn(transitions, id) ? transitions[id] : undefined;
    if (row?.surface !== "daemon" || row.operation !== operation) {
      problems.push(`${operation}: x-transition ${id} does not name its shipped daemon row`);
      return;
    }
    if (row.key !== key || key === "—") {
      problems.push(`${operation}: x-idempotency-key ${key} disagrees with protocol.md (${row.key})`);
      return;
    }
    if (matched.has(id)) problems.push(`${operation}: duplicate mapping of ${id}`);
    matched.add(id);
  }

  const fromDaemon = (producer: string): boolean => producer.split("|").includes("daemon");
  for (const op of manifest.http) {
    if (fromDaemon(op.producer)) {
      reconcile(op.operation_id, op["x-transition"], op["x-idempotency-key"]);
    } else if (op["x-transition"] !== undefined || op["x-idempotency-key"] !== undefined) {
      problems.push(`${op.operation_id}: only daemon HTTP operations belong in daemon transition coverage`);
    }
  }
  for (const channel of manifest.channels) {
    const events = new Set(channel.inbound.filter(({ event }) =>
      fromDaemon(channel.inbound_producers?.[event] ?? channel.producer)).map(({ event }) => event));
    if (channel.join !== null && fromDaemon(channel.producer)) events.add("phx_join");
    const annotations = channel["x-transition"] ?? {};
    const keys = channel["x-idempotency-key"] ?? {};
    for (const event of events) {
      reconcile(`${channel.topic}/${event}`, annotations[event], keys[event]);
    }
    for (const event of new Set([...Object.keys(annotations), ...Object.keys(keys)])) {
      if (!events.has(event)) problems.push(`${channel.topic}/${event}: annotations have no daemon operation`);
    }
  }
  for (const [id, row] of Object.entries(transitions)) {
    if (row.surface === "daemon" && !matched.has(id)) {
      problems.push(`protocol.md: shipped daemon transition ${id} has no matching route (${row.operation})`);
    }
  }
  if (problems.length > 0) throw new Error(`protocol transition coverage failed:\n${problems.join("\n")}`);
  return transitions;
}
