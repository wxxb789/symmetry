import assert from "node:assert/strict";
import { test } from "bun:test";
import type { ChannelOperation, HttpOperation } from "./lib/manifest.ts";
import { protocolTransitions } from "./lib/transitions.ts";

const HEADER = "| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |";
const ROWS = [
  "| claim-run | daemon | claimRun | claim_id | exact | pending → claimed |",
  "| ack-command | daemon | workroom:*/ack | command_id | exact | sent → acked |",
  "| expire-lease | control | — | — | none | claimed → lost |",
];
const table = (rows: readonly string[] = ROWS, header = HEADER): string => [header, "|---|---|---|---|---|---|", ...rows].join("\n");

const operation = { operation_id: "claimRun", producer: "daemon", "x-transition": "claim-run", "x-idempotency-key": "claim_id" };
const channel = {
  topic: "workroom:*",
  producer: "browser|daemon",
  join: null,
  inbound: [{ event: "ack", schema: null }, { event: "post", schema: null }],
  inbound_producers: { ack: "daemon", post: "browser" },
  "x-transition": { ack: "ack-command" },
  "x-idempotency-key": { ack: "command_id" },
};
const manifest = () => structuredClone({ http: [operation] as unknown as HttpOperation[], channels: [channel] as unknown as ChannelOperation[] });

test("every daemon HTTP operation and channel event reconciles with its shipped row", () => {
  assert.deepEqual(Object.keys(protocolTransitions(table(), manifest())), ["claim-run", "ack-command", "expire-lease"]);
});

test("a daemon route and its protocol.md row that disagree are rejected", () => {
  type Manifest = ReturnType<typeof manifest>;
  const cases: Array<[string, (value: Manifest) => void, RegExp]> = [
    ["no x-transition", (m) => delete m.http[0]!["x-transition"], /claimRun: missing x-transition/],
    ["no x-idempotency-key", (m) => delete m.http[0]!["x-idempotency-key"], /claimRun: missing x-idempotency-key/],
    ["unannotated channel event", (m) => delete m.channels[0]!["x-transition"], /workroom:\*\/ack: missing x-transition/],
    ["row of another operation", (m) => (m.http[0]!["x-transition"] = "ack-command"), /does not name its shipped daemon row/],
    ["non-daemon row", (m) => (m.http[0]!["x-transition"] = "expire-lease"), /does not name its shipped daemon row/],
    ["wrong durable key", (m) => (m.http[0]!["x-idempotency-key"] = "run_id"), /disagrees with protocol\.md \(claim_id\)/],
    ["absent durable key", (m) => (m.http[0]!["x-idempotency-key"] = "—"), /disagrees with protocol\.md/],
    ["row without a route", (m) => (m.http = []), /daemon transition claim-run has no matching route/],
    ["two routes on one row", (m) => m.http.push(structuredClone(m.http[0]!)), /duplicate mapping of claim-run/],
    ["annotated browser operation", (m) => (m.http[0]!.producer = "browser"), /only daemon HTTP operations/],
    ["annotated browser event", (m) => (m.channels[0]!["x-transition"] = { ack: "ack-command", post: "ack-command" }), /post: annotations have no daemon operation/],
  ];
  for (const [name, mutate, problem] of cases) {
    const mutated = manifest();
    mutate(mutated);
    assert.throws(() => protocolTransitions(table(), mutated), problem, name);
  }
});

test("the transition table is a closed format", () => {
  const row = (cells: string): string[] => [...ROWS, `| ${cells} |`];
  const cases: Array<[string, string, RegExp]> = [
    ["header", table(ROWS, HEADER.replace("Replay", "Retry")), /invalid transition table header/],
    ["unknown surface", table(row("x | browser | — | — | none | a")), /invalid or duplicate transition row/],
    ["removed surface", table(row("x | retired | — | — | none | a")), /invalid or duplicate transition row/],
    ["malformed id", table(row("Claim_Run | control | — | — | none | a")), /invalid or duplicate transition row/],
    ["duplicate id", table(row("claim-run | control | — | — | none | a")), /invalid or duplicate transition row/],
    ["daemon row without operation", table(row("x | daemon | — | k | exact | a")), /invalid or duplicate transition row/],
    ["non-daemon row with operation", table(row("x | control | claimRun | — | none | a")), /invalid or duplicate transition row/],
    ["no rows", "no table here", /no transition rows/],
  ];
  for (const [name, markdown, problem] of cases) assert.throws(() => protocolTransitions(markdown, manifest()), problem, name);
});
