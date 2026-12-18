import { captureArtifact, type RerunEvent } from "@solidjs/diagnostics";
import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, expect, it } from "vitest";
import { page } from "vitest/browser";
import "../styles/app.css";
import { WorkroomChannel, type ChannelHost } from "../lib/workroom-channel.ts";
import { createWorkroomView } from "../lib/workroom-store.ts";
import type { JoinSnapshot, RoomEvent } from "../lib/wire-schemas.ts";
import { streamChunks } from "./fixture-data.ts";
import type { WorkroomSource } from "./source.ts";
import { Timeline } from "./timeline.tsx";

const LIVE = { run_id: "0193ad12-0000-7000-8000-0000000000c1", turn_id: "t-live" };
const WORKROOM = "0193ad10-0000-7000-8000-0000000000aa";
const host: ChannelHost = {
  join: () => undefined,
  pullSnapshot: () => undefined,
};

function shortEvent(seq: number): RoomEvent {
  const base = {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: `0193ad11-0000-7000-8000-${String(seq).padStart(12, "0")}`,
    kind: "message",
    payload: { body: `Turn ${String(seq)}: writer lock verified.` },
    occurred_at: "2026-12-09T10:00:00Z",
  } as const;
  return seq % 2 === 0
    ? { ...base, author_kind: "user", author_user_id: "0193ad10-0000-7000-8000-000000000001" }
    : { ...base, author_kind: "agent", author_agent_profile: "codex" };
}

function nextFrame(): Promise<void> {
  const { promise, resolve } = Promise.withResolvers<undefined>();
  requestAnimationFrame(() => resolve(undefined));
  return promise;
}

afterEach(() => {
  document.body.innerHTML = "";
});

/** Mounted rows that intersect the viewport. */
const viewportRows = (): HTMLElement[] =>
  [...document.querySelectorAll<HTMLElement>("[data-row-key]")].filter((row) => {
    const rect = row.getBoundingClientRect();
    return rect.bottom > 0 && rect.top < window.innerHeight;
  });

it("streams 200 token_delta frames with 0 reruns on mounted non-tail rows and <= 1 per flush on the tail", async () => {
  await page.viewport(1200, 4000);
  let source: WorkroomSource | undefined;
  render(() => {
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    const created: WorkroomSource = {
      workroomId: WORKROOM,
      channel,
      view,
      state: () => "live",
      send: () => "",
      history: () => Promise.resolve(null),
    };
    source = created;
    return (
      <div style={{ height: "4000px", display: "flex", "flex-direction": "column" }}>
        <Timeline source={created} scrollKey="gate3" lens="focused" />
      </div>
    );
  });
  if (source === undefined) throw new Error("source not created");
  const { channel, view } = source;
  channel.connect();
  const snapshot: JoinSnapshot = {
    mode: "snapshot",
    room_seq: 300,
    state_version: 1,
    redaction_version: 0,
    recent_events: Array.from({ length: 300 }, (_, i) => shortEvent(i + 1)),
    finalized_turns: [],
    active_turns: [LIVE],
    driver: { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 1, execution_mode: "interactive", mode_generation: 1 },
    plan: [],
    contract_revision: null,
    worktree_claim: null,
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    diff: null,
    artifacts: [],
    latest_switch: null,
  };
  channel.applyJoinReply(snapshot);
  channel.receiveTokenDelta({ ...LIVE, chunk_seq: 1, text: "Starting." });
  view.sync();
  view.flushStreams();
  for (let i = 0; i < 6; i += 1) await nextFrame();

  const mounted = viewportRows();
  const tailKey = `stream:${LIVE.run_id}:${LIVE.turn_id}`;
  expect(mounted.length).toBeGreaterThanOrEqual(25);
  expect(mounted.at(-1)?.dataset["rowKey"]).toBe(tailKey);

  // Positive control: redact mounted row #5 and prove attribution sees its row memo re-run.
  const fifth = mounted[4]?.dataset["rowKey"] ?? "";
  const control = await captureArtifact(
    async () => {
      const targetSeq = channel.entries.find((entry) => entry.key === fifth)?.seq ?? 5;
      channel.receiveFrame({
        schema_version: "symmetry.v2.room_event",
        workroom_id: WORKROOM,
        seq: 301,
        id: "0193ad11-0000-7000-8000-000000000301",
        kind: "redaction_applied",
        author_kind: "system",
        occurred_at: "2026-12-09T10:00:00Z",
        payload: { target_event_id: fifth, target_seq: targetSeq, redaction_version: 1 },
      });
      view.sync();
      flush();
      await nextFrame();
    },
    { scenario: "gate3-positive-control", attribution: { log: false, historyLimit: 100_000 } },
  );
  const controlReruns = control.artifact.attribution?.reruns ?? [];
  expect(controlReruns.filter((r) => r.nodeName === `row:${fifth}`).length).toBeGreaterThanOrEqual(1);

  // 200 streamed frames, one flush each.
  const nonTailMounted = viewportRows()
    .map((row) => row.dataset["rowKey"] ?? "")
    .filter((key) => key !== tailKey);
  const chunks = streamChunks(LIVE.run_id, LIVE.turn_id, 201).slice(1);
  // Independent DOM-level check: no mutation inside any mounted non-tail row.
  const mutations: MutationRecord[] = [];
  const observer = new MutationObserver((records) => mutations.push(...records));
  for (const row of viewportRows()) {
    if (row.dataset["rowKey"] !== tailKey) observer.observe(row, { subtree: true, childList: true, characterData: true, attributes: true });
  }
  const streamed = await captureArtifact(
    async () => {
      for (const chunk of chunks) {
        channel.receiveTokenDelta(chunk);
        view.sync();
        view.flushStreams();
        flush();
      }
      await nextFrame();
    },
    { scenario: "gate3-stream-200", attribution: { log: false, historyLimit: 100_000 } },
  );
  mutations.push(...observer.takeRecords());
  observer.disconnect();
  const reruns: RerunEvent[] = streamed.artifact.attribution?.reruns ?? [];
  const rowReruns = reruns.filter((r) => r.nodeName.startsWith("row:") && nonTailMounted.includes(r.nodeName.slice(4)));
  const tailReruns = reruns.filter((r) => r.nodeName === `row-stream:${tailKey}`);
  const summary = {
    mountedVisibleRows: mounted.length,
    positiveControlRowReruns: controlReruns.filter((r) => r.nodeName === `row:${fifth}`).length,
    nonTailMountedRows: nonTailMounted.length,
    nonTailRowReruns: rowReruns.length,
    nonTailRowDomMutations: mutations.length,
    tailStreamMemoReruns: tailReruns.length,
    flushes: chunks.length,
    totalRerunsAllScopes: reruns.length,
    tailMountedAtEnd: document.querySelector(`[data-row-key="${tailKey}"]`) !== null,
    tailDomTextLength: document.querySelector(`[data-row-key="${tailKey}"]`)?.textContent.length ?? 0,
    rerunScopes: [...new Set(reruns.map((r) => r.nodeName))].slice(0, 12),
    diagnostics: streamed.artifact.diagnostics.map((d) => d.code),
  };
  console.log(`GATE3 ${JSON.stringify(summary)}`);
  expect(rowReruns).toHaveLength(0);
  expect(mutations).toHaveLength(0);
  expect(tailReruns.length).toBeLessThanOrEqual(chunks.length);
  expect(tailReruns.length).toBeGreaterThan(0);
  expect(channel.streamingBuffers.get(`${LIVE.run_id}:${LIVE.turn_id}`)?.text.length).toBeGreaterThan(9000);
});
